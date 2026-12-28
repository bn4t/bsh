// Package shell ties bsh's interpreter, line editor and history store
// together into an interactive shell.
package shell

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bn4t/bsh/internal/term"

	"github.com/bn4t/bsh/internal/editor"
	"github.com/bn4t/bsh/internal/history"
	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/interp"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// Version is bsh's version string.
const Version = "0.2.0"

// Options configures a Shell.
type Options struct {
	Interactive bool
	Login       bool
	NoRC        bool
	RCFile      string   // overrides ConfigDir()/bshrc
	Name        string   // $0
	Args        []string // positional parameters
	HistoryPath string   // "" means history.DefaultPath(); "-" disables history
	Main        bool     // the shell is what this process is for; see interp.MainShell
	Flags       []string // options for set, like -e or -o pipefail
	Shopts      []string // options for shopt, like -sextglob or -uextglob
	NoProfile   bool     // don't read the profile for a login shell
	NoEditing   bool     // don't edit lines, even on a terminal
}

// Shell is a running bsh instance.
type Shell struct {
	opts   Options
	runner *interp.Runner
	parser *syntax.Parser
	hist   *history.Store

	started           bool // the startup files were read
	jobControl        bool
	termIntegration   bool                 // write OSC 133/7/2 sequences for the terminal
	paths             pathCache            // which words name files, for highlighting
	compSpecs         map[string]*compSpec // set with the complete builtin
	activeSpec        *compSpec            // the spec of the completion running, for compopt
	compTried         map[string]bool      // commands whose completion script was looked for
	compHelpersLoaded bool                 // bash-completion's helpers are defined

	histExpander *histExpander // remembers searches and substitutions

	// fcRan is the command fc ran, which history records instead of the
	// line which ran fc.
	fcRan string

	lastStatus   int
	lastDuration time.Duration
	cmdNumber    int
	killedBy     syscall.Signal // the signal which ended the script, if any
	warnedJobs   bool           // "There are stopped jobs." was shown for this exit attempt

	atPrompt atomic.Pointer[func()] // what Ctrl-C does while a line is read without the editor

	cmdCache *commandCache
	files    dirCache // for completing file names

	jobsCtx    context.Context
	cancelJobs context.CancelFunc
}

// New creates a shell.
func New(opts Options) (*Shell, error) {
	sh := &Shell{
		opts:     opts,
		cmdCache: &commandCache{},
	}
	sh.parser = sh.newParser()
	sh.jobsCtx, sh.cancelJobs = context.WithCancel(context.Background())

	env := os.Environ()
	env = setEnv(env, "BSH_VERSION", Version)
	shlvl, _ := strconv.Atoi(os.Getenv("SHLVL"))
	env = setEnv(env, "SHLVL", strconv.Itoa(max(shlvl, 0)+1))
	if opts.Interactive || opts.Login {
		if exe, err := os.Executable(); err == nil {
			env = setEnv(env, "SHELL", exe)
		}
	}

	if !opts.Interactive {
		// That's how files which both kinds of shells read tell them apart.
		env = slices.DeleteFunc(env, func(kv string) bool {
			return strings.HasPrefix(kv, "PS1=") || strings.HasPrefix(kv, "PS2=")
		})
	}

	params := append(slices.Clone(opts.Flags), "--")
	params = append(params, opts.Args...)
	runnerOpts := []interp.RunnerOption{
		interp.Env(expand.ListEnviron(env...)),
		interp.StdIO(os.Stdin, os.Stdout, os.Stderr),
		interp.Interactive(opts.Interactive),
		interp.ErrorPrefixes(true),
		interp.Params(params...),
		interp.Builtin("history", sh.historyHandler),
		interp.Builtin("fc", sh.fcHandler),
		interp.Builtin("compgen", sh.compgenHandler),
		interp.Builtin("complete", sh.completeHandler),
		interp.Builtin("compopt", sh.completeHandler),
		interp.BackgroundContext(sh.jobsCtx),
		interp.MainShell(opts.Main),
	}
	for _, flag := range opts.Shopts {
		runnerOpts = append(runnerOpts, interp.BashOpts(flag[:2], flag[2:]))
	}
	if opts.Interactive {
		runnerOpts = append(runnerOpts, interp.NotFoundHint(sh.notFoundHint))
		sh.termIntegration = term.IsTerminal(os.Stdout.Fd()) && os.Getenv("TERM") != "dumb" &&
			os.Getenv("BSH_TERM_INTEGRATION") != "0"
	}
	if opts.Interactive && term.IsTerminal(int(os.Stdin.Fd())) {
		// Like bash, an interactive shell on a terminal has job control.
		runnerOpts = append(runnerOpts, interp.JobControl(os.Stdin))
		sh.jobControl = true
	}
	r, err := interp.New(runnerOpts...)
	if err != nil && sh.jobControl {
		fmt.Fprintf(os.Stderr, "bsh: no job control in this shell: %v\n", err)
		sh.jobControl = false
		r, err = interp.New(runnerOpts[:len(runnerOpts)-1]...)
	}
	if err != nil {
		return nil, err
	}
	sh.runner = r

	if opts.Interactive && opts.HistoryPath != "-" {
		path := opts.HistoryPath
		if path == "" {
			path = history.DefaultPath()
		}
		h, err := history.Open(path)
		if path == os.DevNull {
			h = history.InMemory("") // it's how one asks for that
		} else if err != nil {
			fmt.Fprintf(os.Stderr, "bsh: history won't be saved: %v\n", err)
			h = history.InMemory(path)
		} else {
			if h.ImportErr != nil {
				fmt.Fprintf(os.Stderr, "bsh: could not import the previous history: %v\n", h.ImportErr)
			}
			h.Preload()
		}
		sh.hist = h
	}
	return sh, nil
}

// Close releases resources held by the shell.
func (sh *Shell) Close() {
	if sh.opts.Interactive || !sh.opts.Main {
		sh.cancelJobs()
	} else {
		// The programs a script left in the background outlive it.
		sh.runner.Finish()
	}
	if sh.hist != nil {
		sh.hist.Close()
	}
}

func setEnv(env []string, key, val string) []string {
	prefix := key + "="
	for i, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			env[i] = prefix + val
			return env
		}
	}
	return append(env, prefix+val)
}

// exitStatus converts an interpreter error into an exit status.
func exitStatus(err error) int {
	if err == nil {
		return 0
	}
	if st, ok := asExitStatus(err); ok {
		return st
	}
	if errors.Is(err, context.Canceled) {
		return 130
	}
	return 1
}

// newParser returns a parser for the commands which the shell runs.
func (sh *Shell) newParser() *syntax.Parser {
	return syntax.NewParser(syntax.Variant(syntax.LangBash), syntax.ArithmTexts(true),
		syntax.Aliases(func(name string) (string, bool) { return sh.runner.Alias(name) }))
}

// reportSyntaxError prints an error from parsing a program. label names its
// source.
func (sh *Shell) reportSyntaxError(err error, label string) {
	var pe syntax.ParseError
	if !errors.As(err, &pe) {
		fmt.Fprintf(os.Stderr, "bsh: %v\n", err)
		return
	}
	// Located like bash's syntax errors.
	switch line := pe.Pos.Line(); {
	case label == "" && sh.opts.Interactive:
		fmt.Fprintf(os.Stderr, "%s: %s\n", sh.name(), pe.Text)
	case label == "":
		fmt.Fprintf(os.Stderr, "%s: line %d: %s\n", sh.name(), line, pe.Text)
	case label == "-c" || label == "PROMPT_COMMAND":
		fmt.Fprintf(os.Stderr, "%s: %s: line %d: %s\n", sh.name(), label, line, pe.Text)
	default:
		fmt.Fprintf(os.Stderr, "%s: line %d: %s\n", label, line, pe.Text)
	}
}

func (sh *Shell) name() string {
	if sh.opts.Name != "" {
		return sh.opts.Name
	}
	return "bsh"
}

// reportError prints an interpreter error that isn't just an exit status.
func reportError(err error) {
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	if _, ok := asExitStatus(err); !ok {
		fmt.Fprintf(os.Stderr, "bsh: %v\n", err)
	}
}

// runScript runs a whole program, like a script or a -c string.
func (sh *Shell) runScript(ctx context.Context, r io.Reader, label string) int {
	switch label {
	case "-c":
		sh.runner.SetInvocationFlags("c")
	case "":
		sh.runner.SetInvocationFlags("s") // standard input
	}
	if !sh.started {
		sh.started = true
		if sh.startup(ctx) {
			return sh.lastStatus
		}
	}
	if label != "" && label != "-c" {
		sh.runner.SetMainFile(label) // a script file, for BASH_SOURCE
	}
	// The program is named after the shell, which makes it $0.
	err := sh.runner.RunScript(ctx, sh.scriptReader(r), sh.name(), func(err error) { sh.reportSyntaxError(err, label) })
	var sig fatalSignal
	if errors.As(context.Cause(ctx), &sig) {
		// Like bash, the EXIT trap still runs, which the cancelled
		// context prevented.
		sh.runExitTrap()
		sh.killedBy = syscall.Signal(sig)
		return 128 + int(sig)
	}
	reportError(err)
	return exitStatus(err)
}

// runInteractive runs src statement by statement, the way an interactive
// shell does: Ctrl-C, Ctrl-Z or an expansion error abandons the rest of the
// line but not the shell, and EXIT traps only fire when the shell exits.
// It reports whether the shell should exit.
func (sh *Shell) runInteractive(ctx context.Context, src, label string) (int, bool) {
	status := sh.lastStatus
	// Not with sh.parser, as a command such as fc may run others in turn.
	for stmts, err := range sh.newParser().Lines(strings.NewReader(src), sh.name()) {
		if err != nil {
			sh.reportSyntaxError(err, label)
			sh.runner.SetLastStatus(2)
			return 2, false
		}
		for _, stmt := range stmts {
			err := sh.runner.Run(ctx, stmt)
			status = exitStatus(err)
			if ctx.Err() != nil {
				// The shell itself got Ctrl-C, e.g. in a loop of builtins.
				fmt.Fprintln(os.Stderr) // move past the ^C the terminal echoed
				sh.runner.SetLastStatus(130)
				return 130, false
			}
			reportError(err)
			if sh.runner.Exited() {
				return status, true
			}
			if sh.runner.Abandoned() {
				return status, false
			}
		}
	}
	return status, false
}

// runExitTrap runs the EXIT trap, if any, before the shell exits.
func (sh *Shell) runExitTrap() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Running a whole (empty) file makes the interpreter fire the trap.
	_ = sh.runner.Run(ctx, &syntax.File{Name: sh.name()})
}

// RunString runs a -c command string non-interactively and returns the
// exit status.
func (sh *Shell) RunString(src string) int {
	ctx, stop := signalContext()
	defer stop()
	return sh.runScript(ctx, strings.NewReader(src), "-c")
}

// RunReader runs a script from r non-interactively.
func (sh *Shell) RunReader(r io.Reader, label string) int {
	ctx, stop := signalContext()
	defer stop()
	return sh.runScript(ctx, r, label)
}

// sourceFile runs a startup file if it exists, and reports whether it ran exit.
func (sh *Shell) sourceFile(ctx context.Context, path string) bool {
	if _, err := os.Stat(path); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "bsh: %v\n", err)
		}
		return false
	}
	if !strings.Contains(path, "/") {
		path = "./" + path // not one in $PATH
	}
	status, exited := sh.runInteractive(ctx, "builtin source "+quoteWord(path, 0), "")
	if exited {
		sh.lastStatus = status
	}
	return exited
}

// ConfigDir is where bsh's own configuration lives: $XDG_CONFIG_HOME/bsh,
// else ~/.config/bsh (also on macOS, like most command-line tools).
func ConfigDir() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" || !filepath.IsAbs(base) {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "bsh")
}

// startup sources profile and rc files, and reports whether one ran exit.
func (sh *Shell) startup(ctx context.Context) bool {
	home, _ := os.UserHomeDir()
	login := sh.opts.Login && !sh.opts.NoProfile
	// The system's profile doesn't get to see the default PS1, unlike in bash:
	// given one, it sets the system's own prompt for bash, which would then
	// replace bsh's. That is so on macOS and Debian.
	if login && sh.sourceFile(ctx, "/etc/profile") {
		return true
	}
	if sh.opts.Interactive && !sh.lookupVar("PS1").IsSet() {
		sh.runInteractive(ctx, "PS1='"+defaultPS1+"'", "")
	}
	if login {
		// bsh's own profile, else the ones bash would read.
		for _, p := range []string{
			filepath.Join(ConfigDir(), "profile"),
			filepath.Join(home, ".bash_profile"),
			filepath.Join(home, ".profile"),
		} {
			if _, err := os.Stat(p); err == nil {
				if sh.sourceFile(ctx, p) {
					return true
				}
				break
			}
		}
	}
	if sh.opts.Interactive && !sh.opts.NoRC {
		rc := sh.opts.RCFile
		if rc == "" {
			rc = filepath.Join(ConfigDir(), "bshrc")
		}
		return sh.sourceFile(ctx, rc)
	}
	if env := os.Getenv("BASH_ENV"); env != "" && !sh.opts.Interactive {
		if strings.ContainsAny(env, "$`") {
			env = sh.substitutePrompt(env)
		}
		return sh.sourceFile(ctx, sh.expandTilde(env))
	}
	return false
}

// Interactive runs the read-eval-print loop and returns the exit status.
func (sh *Shell) Interactive() int {
	// The shell itself survives Ctrl-C, Ctrl-\ and SIGTERM, like bash, and
	// is never stopped by Ctrl-Z or by touching the terminal from the
	// background. Programs it starts get the default behavior back: caught
	// signals are reset when a program is executed.
	sigs := make(chan os.Signal, 8)
	signal.Notify(sigs, os.Interrupt, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGTSTP, syscall.SIGTTIN)
	defer signal.Stop(sigs)
	if !sh.jobControl {
		// Without job control, nothing could continue a stopped program.
		signal.Ignore(syscall.SIGTSTP, syscall.SIGTTIN, syscall.SIGTTOU)
	}
	// Like bash: $- is "himBHs", and set +H turns history expansion off.
	sh.runner.SetInvocationFlags("s")
	sh.runner.SetOption("histexpand", true)
	sh.runner.SetOption("monitor", sh.jobControl)

	var mu sync.Mutex
	var cancelCurrent context.CancelFunc
	go func() {
		for s := range sigs {
			if s != os.Interrupt {
				continue
			}
			mu.Lock()
			if cancelCurrent != nil {
				cancelCurrent()
			} else if f := sh.atPrompt.Load(); f != nil {
				(*f)()
			}
			mu.Unlock()
		}
	}()
	runCtx := func(f func(ctx context.Context)) {
		ctx, cancel := context.WithCancel(context.Background())
		mu.Lock()
		cancelCurrent = cancel
		mu.Unlock()
		f(ctx)
		mu.Lock()
		cancelCurrent = nil
		mu.Unlock()
		cancel()
	}

	exited := false
	runCtx(func(ctx context.Context) { exited = sh.startup(ctx) })
	if exited {
		return sh.lastStatus
	}

	nextPrompt := func() editor.Config {
		runCtx(func(ctx context.Context) { sh.runPromptCommand(ctx) })
		sh.runner.ReportJobs(os.Stderr)
		if sh.hist != nil {
			// Commands from other sessions become suggestions too.
			sh.hist.Refresh()
		}
		sh.files.clear()
		return editor.Config{
			Prompt:       sh.prompt() + sh.promptEnd(),
			ContPrompt:   sh.contPrompt(),
			PromptStart:  sh.promptStart(),
			History:      sh.editorHistory(),
			Complete:     sh.complete,
			Highlight:    sh.highlight,
			NeedsMore:    sh.needsMore,
			SuggestMore:  sh.suggestMore,
			EditExternal: sh.editExternal,
		}
	}
	eofs := 0 // in a row
	handle := func(req editor.Request) editor.Response {
		if !req.EOF {
			eofs = 0
		}
		switch {
		case req.EOF:
			if eofs++; req.Typed && eofs <= sh.ignoredEOFs() {
				fmt.Fprintln(os.Stderr, `Use "exit" to leave the shell.`)
				return editor.Response{Next: nextPrompt()}
			}
			if sh.stoppedJobsWarning() {
				return editor.Response{Next: nextPrompt()}
			}
			if req.Typed {
				fmt.Fprintln(os.Stderr, "exit") // like bash
			}
			sh.runExitTrap()
			sh.runner.HangupJobs()
			return editor.Response{Exit: true}
		case req.Interrupted:
			sh.lastStatus = 130
			sh.runner.SetLastStatus(130)
			sh.warnedJobs = false
		case strings.TrimSpace(req.Line) != "":
			expanded, err := sh.expandHistory(req.Line)
			if err != nil {
				fmt.Fprintf(os.Stderr, "bsh: %v\n", err)
				return editor.Response{Next: nextPrompt()}
			}
			line := expanded.line
			if expanded.changed && sh.runner.Shopt("histverify") && !expanded.printOnly {
				// Let the user edit the result before it runs.
				next := nextPrompt()
				next.Initial = line
				return editor.Response{Next: next}
			}
			if expanded.changed {
				fmt.Fprintln(os.Stderr, line) // like bash, show what runs
			}
			if expanded.printOnly {
				sh.record(line, sh.runner.Dir, sh.lastStatus, time.Now(), 0)
				return editor.Response{Next: nextPrompt()}
			}
			exited := false
			runCtx(func(ctx context.Context) { exited = sh.execLine(ctx, line) })
			if exited {
				if sh.stoppedJobsWarning() {
					return editor.Response{Next: nextPrompt()}
				}
				// The interpreter already ran the EXIT trap for the exit builtin.
				sh.runner.HangupJobs()
				return editor.Response{Exit: true}
			}
			sh.warnedJobs = false
		}
		return editor.Response{Next: nextPrompt()}
	}
	if t := os.Getenv("TERM"); !term.IsTerminal(int(os.Stdin.Fd())) || sh.opts.NoEditing || t == "" || t == "dumb" {
		// There is no line editing when bsh -i reads from a pipe or file, like
		// in bash, or on a terminal which can't show it, such as Emacs' shells.
		return sh.plainLoop(nextPrompt(), handle)
	}
	if err := editor.Run(nextPrompt(), handle); err != nil {
		fmt.Fprintf(os.Stderr, "bsh: line editor: %v\n", err)
		return 1
	}
	return sh.lastStatus
}

// ignoredEOFs returns how often Ctrl-D has to be pressed before it exits the
// shell, which IGNOREEOF and set -o ignoreeof set.
func (sh *Shell) ignoredEOFs() int {
	if vr := sh.lookupVar("IGNOREEOF"); vr.IsSet() {
		if n, err := strconv.Atoi(vr.String()); err == nil && n >= 0 {
			return n
		}
	} else if !sh.runner.Option("ignoreeof") {
		return 0
	}
	return 10
}

// stoppedJobsWarning implements bash's guard against exiting with stopped
// jobs: the first attempt only warns, a second one in a row exits.
func (sh *Shell) stoppedJobsWarning() bool {
	if sh.warnedJobs || sh.runner.StoppedJobs() == 0 {
		return false
	}
	sh.warnedJobs = true
	fmt.Fprintln(os.Stderr, "There are stopped jobs.")
	return true
}

// signalMessages are printed when a foreground command dies of a signal,
// like bash does.
var signalMessages = map[syscall.Signal]string{
	syscall.SIGHUP:  "Hangup",
	syscall.SIGQUIT: "Quit",
	syscall.SIGILL:  "Illegal instruction",
	syscall.SIGTRAP: "Trace/BPT trap",
	syscall.SIGABRT: "Abort trap",
	syscall.SIGFPE:  "Floating point exception",
	syscall.SIGKILL: "Killed",
	syscall.SIGBUS:  "Bus error",
	syscall.SIGSEGV: "Segmentation fault",
	syscall.SIGSYS:  "Bad system call",
	syscall.SIGTERM: "Terminated",
	syscall.SIGUSR1: "User defined signal 1",
	syscall.SIGUSR2: "User defined signal 2",
}

// execLine runs one accepted line and records it in history. It reports
// whether the shell should exit.
func (sh *Shell) execLine(ctx context.Context, line string) bool {
	cwd := sh.runner.Dir
	start := time.Now()
	sh.commandStart(line)
	run := line
	if dir, ok := sh.autocd(line); ok {
		fmt.Fprintf(os.Stderr, "cd -- %s\n", dir) // like bash
		run = "cd -- " + quoteWord(dir, 0)
	}
	status, exited := sh.runInteractive(ctx, run, "")
	sh.commandEnd(status)
	sh.lastDuration = time.Since(start)
	sh.lastStatus = status
	sh.cmdNumber++
	if status > 128 {
		if msg := signalMessages[syscall.Signal(status-128)]; msg != "" {
			fmt.Fprintln(os.Stderr, msg)
		}
	}
	if sh.fcRan != "" {
		line, sh.fcRan = sh.fcRan, ""
	}
	sh.record(line, cwd, status, start, sh.lastDuration)
	return exited
}

// record adds a command to history, following HISTCONTROL-style rules:
// lines starting with a space are skipped, and so are immediate repeats.
func (sh *Shell) record(line, cwd string, status int, start time.Time, dur time.Duration) {
	if sh.hist == nil {
		return
	}
	if strings.HasPrefix(line, " ") || strings.TrimSpace(line) == "" {
		return
	}
	trimmed := strings.TrimRight(line, " \t\n")
	if escapes := len(trimmed) - len(strings.TrimRight(trimmed, `\`)); escapes%2 == 1 && len(trimmed) < len(line) {
		trimmed = line[:len(trimmed)+1] // a file name may end with a space
	}
	line = trimmed
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if sh.getVar("BSH_HISTORY_DEDUPE") != "0" {
		if last, ok := sh.hist.Last(ctx); ok && last == line {
			return
		}
	}
	if _, err := sh.hist.Add(ctx, history.Entry{
		Command:   line,
		Cwd:       cwd,
		ExitCode:  status,
		StartedAt: start,
		Duration:  dur,
	}); err != nil {
		fmt.Fprintf(os.Stderr, "bsh: history: %v\n", err)
	}
}

// needsMore reports whether src is an unfinished command (open quote,
// unterminated if/for, trailing pipe, ...).
func (sh *Shell) needsMore(src string) bool {
	if n := len(src) - len(strings.TrimRight(src, `\`)); n%2 == 1 && !endsInComment(src) {
		return true
	}
	if _, err := sh.parser.Parse(strings.NewReader(src), ""); err != nil {
		return syntax.IsIncomplete(err)
	}
	return sh.parser.OpenHeredoc()
}

// endsInComment reports whether the last line of src ends with a comment.
func endsInComment(src string) bool {
	if !strings.Contains(src, "#") {
		return false
	}
	found := false
	p := syntax.NewParser(syntax.Variant(syntax.LangBash), syntax.KeepComments(true))
	// If the rest is unfinished, more input follows either way.
	if file, err := p.Parse(strings.NewReader(src), ""); err == nil {
		syntax.Walk(file, func(node syntax.Node) bool {
			if c, ok := node.(*syntax.Comment); ok && int(c.End().Offset()) == len(src) {
				found = true
			}
			return !found
		})
	}
	return found
}

func (sh *Shell) runPromptCommand(ctx context.Context) {
	var cmds []string
	if vr := sh.lookupVar("PROMPT_COMMAND"); vr.Kind == expand.Indexed {
		cmds = slices.Clone(vr.List)
	} else {
		cmds = []string{vr.String()}
	}
	// Like bash, keep $? from the user's command, for each of them.
	restore := sh.runner.SaveStatus()
	for _, cmd := range cmds {
		if cmd != "" {
			sh.runInteractive(ctx, cmd, "PROMPT_COMMAND")
			restore()
		}
	}
}

// getVar returns the value of a shell variable.
func (sh *Shell) getVar(name string) string { return sh.lookupVar(name).String() }

func (sh *Shell) lookupVar(name string) expand.Variable {
	if vr, ok := sh.runner.Vars[name]; ok {
		return vr
	}
	return sh.runner.Env.Get(name)
}

// home returns the user's home directory, which is what HOME says.
func (sh *Shell) home() string { return sh.getVar("HOME") }

func (sh *Shell) isAlias(name string) bool {
	return slices.Contains(sh.runner.Aliases(), name)
}

// plainLoop is the read-eval-print loop without the line editor, for an
// interactive shell whose input isn't a terminal. Prompts go to stderr.
func (sh *Shell) plainLoop(cfg editor.Config, handle func(editor.Request) editor.Response) int {
	for {
		prompt, cont := cfg.Prompt, cfg.ContPrompt
		if t := os.Getenv("TERM"); t == "" || t == "dumb" {
			prompt, cont = term.Strip(prompt), term.Strip(cont)
		}
		fmt.Fprint(os.Stderr, prompt)
		var interrupted atomic.Bool
		onInterrupt := func() {
			// The terminal already dropped what was typed.
			interrupted.Store(true)
			fmt.Fprint(os.Stderr, "\n"+prompt)
		}
		sh.atPrompt.Store(&onInterrupt)
		var buf strings.Builder
		eof := false
		for {
			line, ok := readLine(os.Stdin)
			if interrupted.Swap(false) {
				buf.Reset()
				sh.lastStatus = 130
				sh.runner.SetLastStatus(130)
			}
			if !ok && line == "" {
				eof = true
				break
			}
			if buf.Len() > 0 {
				buf.WriteByte('\n')
			}
			buf.WriteString(line)
			if !ok || !sh.needsMore(buf.String()) {
				break
			}
			fmt.Fprint(os.Stderr, cont)
		}
		sh.atPrompt.Store(nil)
		if eof && buf.Len() == 0 {
			tty := term.IsTerminal(os.Stdin.Fd())
			resp := handle(editor.Request{EOF: true, Typed: tty})
			if resp.Exit || !tty { // or nothing more to read
				if !tty {
					fmt.Fprintln(os.Stderr, "exit")
				}
				return sh.lastStatus
			}
			cfg = resp.Next
			continue
		}
		resp := handle(editor.Request{Line: buf.String()})
		if resp.Exit {
			return sh.lastStatus
		}
		cfg = resp.Next
	}
}

// readLine reads one line a byte at a time, so that whatever follows it
// stays in the input for the commands it runs, as bash does. ok is false
// at end of input.
func readLine(f *os.File) (string, bool) {
	var b []byte
	var c [1]byte
	for {
		n, err := f.Read(c[:])
		if n == 0 || err != nil {
			return string(b), false
		}
		if c[0] == '\n' {
			return string(b), true
		}
		b = append(b, c[0])
	}
}
