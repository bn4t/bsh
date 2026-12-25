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
	"strings"
	"sync"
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
}

// Shell is a running bsh instance.
type Shell struct {
	opts   Options
	runner *interp.Runner
	parser *syntax.Parser
	hist   *history.Store

	jobControl        bool
	termIntegration   bool                 // write OSC 133/7/2 sequences for the terminal
	paths             pathCache            // which words name files, for highlighting
	compSpecs         map[string]*compSpec // set with the complete builtin
	activeSpec        *compSpec            // the spec of the completion running, for compopt
	compTried         map[string]bool      // commands whose completion script was looked for
	compHelpersLoaded bool                 // bash-completion's helpers are defined

	// fcRan is the command fc ran, which history records instead of the
	// line which ran fc.
	fcRan string

	lastStatus   int
	lastDuration time.Duration
	cmdNumber    int
	warnedJobs   bool // "There are stopped jobs." was shown for this exit attempt

	cmdCache *commandCache

	jobsCtx    context.Context
	cancelJobs context.CancelFunc
}

// New creates a shell.
func New(opts Options) (*Shell, error) {
	sh := &Shell{
		opts:     opts,
		parser:   syntax.NewParser(syntax.Variant(syntax.LangBash), syntax.ArithmTexts(true)),
		cmdCache: &commandCache{},
	}
	sh.jobsCtx, sh.cancelJobs = context.WithCancel(context.Background())

	env := os.Environ()
	env = setEnv(env, "BSH_VERSION", Version)
	if opts.Interactive || opts.Login {
		shlvl := 1
		if v := os.Getenv("SHLVL"); v != "" {
			_, _ = fmt.Sscanf(v, "%d", &shlvl)
			shlvl++
		}
		env = setEnv(env, "SHLVL", fmt.Sprint(shlvl))
		if exe, err := os.Executable(); err == nil {
			env = setEnv(env, "SHELL", exe)
		}
	}

	params := append([]string{"--"}, opts.Args...)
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
		if err != nil {
			fmt.Fprintf(os.Stderr, "bsh: history disabled: %v\n", err)
		} else {
			if h.ImportErr != nil {
				fmt.Fprintf(os.Stderr, "bsh: could not import the previous history: %v\n", h.ImportErr)
			}
			h.Preload()
			sh.hist = h
		}
	}
	return sh, nil
}

// Close releases resources held by the shell.
func (sh *Shell) Close() {
	sh.cancelJobs()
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

// parse parses a whole program. label names the source in error messages;
// the parsed file is always named after the shell, which makes it $0.
func (sh *Shell) parse(r io.Reader, label string) (*syntax.File, bool) {
	file, err := sh.parser.Parse(r, sh.name())
	if err != nil {
		var pe syntax.ParseError
		if errors.As(err, &pe) {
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
		} else {
			fmt.Fprintf(os.Stderr, "bsh: %v\n", err)
		}
		return nil, false
	}
	return file, true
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
	file, ok := sh.parse(r, label)
	if !ok {
		return 2
	}
	switch label {
	case "-c":
		sh.runner.SetInvocationFlags("c")
	case "":
		sh.runner.SetInvocationFlags("s") // standard input
	default:
		sh.runner.SetMainFile(label) // a script file, for BASH_SOURCE
	}
	err := sh.runner.Run(ctx, file)
	var sig fatalSignal
	if errors.As(context.Cause(ctx), &sig) {
		// Like bash, the EXIT trap still runs, which the cancelled
		// context prevented.
		sh.runExitTrap()
		return 128 + int(sig) // like a shell killed by the signal
	}
	reportError(err)
	return exitStatus(err)
}

// runInteractive runs src statement by statement, the way an interactive
// shell does: Ctrl-C, Ctrl-Z or an expansion error abandons the rest of the
// line but not the shell, and EXIT traps only fire when the shell exits.
// It reports whether the shell should exit.
func (sh *Shell) runInteractive(ctx context.Context, src, label string) (int, bool) {
	file, ok := sh.parse(strings.NewReader(src), label)
	if !ok {
		return 2, false
	}
	status := sh.lastStatus
	for _, stmt := range file.Stmts {
		err := sh.runner.Run(ctx, stmt)
		status = exitStatus(err)
		if ctx.Err() != nil {
			// The shell itself got Ctrl-C, e.g. in a loop of builtins.
			fmt.Fprintln(os.Stderr) // move past the ^C the terminal echoed
			return 130, false
		}
		reportError(err)
		if sh.runner.Exited() {
			return status, true
		}
		if sh.runner.Abandoned() {
			break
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

// fatalSignal is the cause of a script's context being cancelled by a
// signal, for its exit status.
type fatalSignal syscall.Signal

func (s fatalSignal) Error() string { return syscall.Signal(s).String() }

// signalContext returns a context cancelled when the shell gets SIGINT or
// SIGTERM, so that programs are stopped and the EXIT trap runs, unless a
// trap set in the script handles the signal.
func signalContext() (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(context.Background())
	// A signal which a trap ignored and then reset ends the script too.
	interp.SetDefaultSignalHandler(func(sig os.Signal) {
		if ss, ok := sig.(syscall.Signal); ok {
			cancel(fatalSignal(ss))
		}
	})
	ch := make(chan os.Signal, 2)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	go func() {
		for sig := range ch {
			if interp.SignalTrapped(sig) {
				continue
			}
			cancel(fatalSignal(sig.(syscall.Signal)))
			return
		}
	}()
	return ctx, func() {
		interp.SetDefaultSignalHandler(nil)
		signal.Stop(ch)
		close(ch)
		cancel(nil)
	}
}

// sourceFile runs a startup file if it exists, and reports whether it ran exit.
func (sh *Shell) sourceFile(ctx context.Context, path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "bsh: %v\n", err)
		}
		return false
	}
	status, exited := sh.runInteractive(ctx, string(data), path)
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
	if sh.opts.Login {
		if sh.sourceFile(ctx, "/etc/profile") {
			return true
		}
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
	handle := func(req editor.Request) editor.Response {
		switch {
		case req.EOF:
			if sh.stoppedJobsWarning() {
				return editor.Response{Next: nextPrompt()}
			}
			sh.runExitTrap()
			sh.runner.HangupJobs()
			return editor.Response{Exit: true}
		case req.Interrupted:
			sh.lastStatus = 130
			sh.warnedJobs = false
		case strings.TrimSpace(req.Line) != "":
			line, changed, err := sh.expandHistory(req.Line)
			if err != nil {
				fmt.Fprintf(os.Stderr, "bsh: %v\n", err)
				sh.lastStatus = 1
				return editor.Response{Next: nextPrompt()}
			}
			if changed {
				fmt.Println(line) // like bash, show what runs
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
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		// bsh -i reading from a pipe or file: no line editing, like bash.
		return sh.plainLoop(nextPrompt(), handle)
	}
	if err := editor.Run(nextPrompt(), handle); err != nil {
		fmt.Fprintf(os.Stderr, "bsh: line editor: %v\n", err)
		return 1
	}
	return sh.lastStatus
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
	line = strings.TrimRight(line, " \t\n")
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
	if strings.HasSuffix(src, "\\") && !strings.HasSuffix(src, "\\\\") {
		return true
	}
	file, err := sh.parser.Parse(strings.NewReader(src), "")
	if err != nil {
		return syntax.IsIncomplete(err)
	}
	return hasOpenHeredoc(file, src)
}

// hasOpenHeredoc reports whether a here-document in file has no terminating
// delimiter line yet. The parser accepts end of input as the terminator, but
// an interactive shell should keep reading lines until the delimiter.
func hasOpenHeredoc(file *syntax.File, src string) bool {
	lines := strings.Split(src, "\n")
	open := false
	syntax.Walk(file, func(node syntax.Node) bool {
		r, ok := node.(*syntax.Redirect)
		if !ok || open || (r.Op != syntax.Hdoc && r.Op != syntax.DashHdoc) || r.Word == nil {
			return !open
		}
		delim := strings.NewReplacer(`"`, "", `'`, "", `\`, "").Replace(src[r.Word.Pos().Offset():r.Word.End().Offset()])
		found := false
		for _, l := range lines[min(int(r.Pos().Line()), len(lines)):] {
			if r.Op == syntax.DashHdoc {
				l = strings.TrimLeft(l, "\t")
			}
			if l == delim {
				found = true
				break
			}
		}
		open = !found
		return !open
	})
	return open
}

func (sh *Shell) runPromptCommand(ctx context.Context) {
	pc := sh.getVar("PROMPT_COMMAND")
	if pc == "" {
		return
	}
	saved := sh.lastStatus
	sh.runInteractive(ctx, pc, "PROMPT_COMMAND")
	sh.lastStatus = saved
	sh.setLastStatus(ctx, sh.runner) // like bash, keep $? from the user's command
}

// getVar returns the value of a shell variable.
func (sh *Shell) getVar(name string) string {
	if vr, ok := sh.runner.Vars[name]; ok {
		return vr.String()
	}
	return sh.runner.Env.Get(name).String()
}

func (sh *Shell) isAlias(name string) bool {
	for _, a := range sh.runner.Aliases() {
		if a == name {
			return true
		}
	}
	return false
}

// plainLoop is the read-eval-print loop without the line editor, for an
// interactive shell whose input isn't a terminal. Prompts go to stderr.
func (sh *Shell) plainLoop(cfg editor.Config, handle func(editor.Request) editor.Response) int {
	for {
		fmt.Fprint(os.Stderr, cfg.Prompt)
		var buf strings.Builder
		eof := false
		for {
			line, ok := readLine(os.Stdin)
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
			fmt.Fprint(os.Stderr, cfg.ContPrompt)
		}
		if eof && buf.Len() == 0 {
			fmt.Fprintln(os.Stderr, "exit")
			if resp := handle(editor.Request{EOF: true}); resp.Exit {
				return sh.lastStatus
			}
			return sh.lastStatus // input is gone; nothing more to read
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
