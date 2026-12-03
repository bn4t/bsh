// Package shell ties the mvdan.cc/sh interpreter, the line editor and the
// history store together into bsh.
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
	"sync/atomic"
	"syscall"
	"time"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/interp"
	"mvdan.cc/sh/v3/syntax"

	"github.com/bn4t/bsh/internal/editor"
	"github.com/bn4t/bsh/internal/history"
)

// Version is bsh's version string.
const Version = "0.1.0"

// Options configures a Shell.
type Options struct {
	Interactive bool
	Login       bool
	NoRC        bool
	RCFile      string   // overrides ~/.bshrc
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

	aliasMu sync.Mutex
	aliases map[string]bool // names defined with alias, for highlighting/completion

	lastStatus    int
	exitCalled    atomic.Bool // the exit builtin ran during the current line
	exitRequested bool        // a startup file ran exit
	lastDuration  time.Duration
	cmdNumber     int

	cmdCache *commandCache

	jobsCtx    context.Context
	cancelJobs context.CancelFunc
}

// New creates a shell.
func New(opts Options) (*Shell, error) {
	sh := &Shell{
		opts:     opts,
		parser:   syntax.NewParser(syntax.Variant(syntax.LangBash)),
		aliases:  map[string]bool{},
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

	name := opts.Name
	if name == "" {
		name = "bsh"
	}
	params := append([]string{"--"}, opts.Args...)
	runnerOpts := []interp.RunnerOption{
		interp.Env(expand.ListEnviron(env...)),
		interp.StdIO(os.Stdin, os.Stdout, os.Stderr),
		interp.Interactive(opts.Interactive),
		interp.Params(params...),
		interp.CallHandler(sh.callHandler),
		interp.ExecHandlers(sh.builtinMiddleware),
		interp.BackgroundContext(sh.jobsCtx),
	}
	r, err := interp.New(runnerOpts...)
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
			loc := pe.Pos.String()
			if label != "" {
				loc = label + ":" + loc
			}
			fmt.Fprintf(os.Stderr, "bsh: %s: %s\n", loc, pe.Text)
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

// run runs a parsed program and returns its exit status, and whether the
// shell should exit (the program ran `exit`).
func (sh *Shell) run(ctx context.Context, file *syntax.File) (int, bool) {
	err := sh.runner.Run(ctx, file)
	status := exitStatus(err)
	if err != nil {
		if _, ok := asExitStatus(err); !ok && !errors.Is(err, context.Canceled) {
			fmt.Fprintf(os.Stderr, "bsh: %v\n", err)
		}
	}
	return status, sh.runner.Exited()
}

// runSource parses and runs src as a whole script (used for -c).
func (sh *Shell) runSource(ctx context.Context, src, label string) (int, bool) {
	file, ok := sh.parse(strings.NewReader(src), label)
	if !ok {
		return 2, false
	}
	return sh.run(ctx, file)
}

// runInteractive runs src statement by statement, the way an interactive
// shell does: Ctrl-C or an expansion error abandons the line but not the
// shell, and EXIT traps only fire when the shell really exits. It reports
// whether the exit builtin ran.
func (sh *Shell) runInteractive(ctx context.Context, src, label string) (int, bool) {
	file, ok := sh.parse(strings.NewReader(src), label)
	if !ok {
		return 2, false
	}
	sh.exitCalled.Store(false)
	status := sh.lastStatus
	for _, stmt := range file.Stmts {
		err := sh.runner.Run(ctx, stmt)
		status = exitStatus(err)
		if ctx.Err() != nil {
			fmt.Fprintln(os.Stderr) // move past the ^C the terminal echoed
			return 130, false
		}
		if err != nil {
			if _, ok := asExitStatus(err); !ok {
				fmt.Fprintf(os.Stderr, "bsh: %v\n", err)
			}
		}
		if sh.runner.Exited() {
			return status, sh.exitCalled.Load()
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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	status, _ := sh.runSource(ctx, src, "-c")
	return status
}

// RunReader runs a script from r non-interactively.
func (sh *Shell) RunReader(r io.Reader, label string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	file, ok := sh.parse(r, label)
	if !ok {
		return 2
	}
	status, _ := sh.run(ctx, file)
	return status
}

// sourceFile runs a startup file if it exists.
func (sh *Shell) sourceFile(ctx context.Context, path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "bsh: %v\n", err)
		}
		return
	}
	if _, exited := sh.runInteractive(ctx, string(data), path); exited {
		sh.exitRequested = true
	}
}

// startup sources profile and rc files.
func (sh *Shell) startup(ctx context.Context) {
	home, _ := os.UserHomeDir()
	if sh.opts.Login {
		sh.sourceFile(ctx, "/etc/profile")
		for _, f := range []string{".bsh_profile", ".bash_profile", ".profile"} {
			p := filepath.Join(home, f)
			if _, err := os.Stat(p); err == nil {
				sh.sourceFile(ctx, p)
				break
			}
		}
	}
	if sh.opts.Interactive && !sh.opts.NoRC {
		rc := sh.opts.RCFile
		if rc == "" {
			rc = filepath.Join(home, ".bshrc")
		}
		sh.sourceFile(ctx, rc)
	}
}

// Interactive runs the read-eval-print loop and returns the exit status.
func (sh *Shell) Interactive() int {
	// The shell itself survives Ctrl-C, Ctrl-\ and SIGTERM, like bash.
	// Children still get them: caught signals reset to default on exec.
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, os.Interrupt, syscall.SIGQUIT, syscall.SIGTERM)
	defer signal.Stop(sigs)
	// No job control yet: ignore terminal stop signals so Ctrl-Z can't
	// leave a stopped child the shell would wait on forever. Ignored
	// signals are inherited, so this applies to children too.
	signal.Ignore(syscall.SIGTSTP, syscall.SIGTTIN, syscall.SIGTTOU)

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

	runCtx(func(ctx context.Context) { sh.startup(ctx) })
	if sh.exitRequested {
		return sh.lastStatus
	}

	nextPrompt := func() editor.Config {
		runCtx(func(ctx context.Context) { sh.runPromptCommand(ctx) })
		return editor.Config{
			Prompt:     sh.prompt(),
			ContPrompt: sh.contPrompt(),
			History:    sh.editorHistory(),
			Complete:   sh.complete,
			Highlight:  sh.highlight,
			NeedsMore:  sh.needsMore,
		}
	}
	handle := func(req editor.Request) editor.Response {
		switch {
		case req.EOF:
			sh.runExitTrap()
			return editor.Response{Exit: true}
		case req.Interrupted:
			sh.lastStatus = 130
		case strings.TrimSpace(req.Line) != "":
			exited := false
			runCtx(func(ctx context.Context) { exited = sh.execLine(ctx, req.Line) })
			if exited {
				// The interpreter already ran the EXIT trap for the exit builtin.
				return editor.Response{Exit: true}
			}
		}
		return editor.Response{Next: nextPrompt()}
	}
	if err := editor.Run(nextPrompt(), handle); err != nil {
		fmt.Fprintf(os.Stderr, "bsh: line editor: %v\n", err)
		return 1
	}
	return sh.lastStatus
}

// execLine runs one accepted line and records it in history.
func (sh *Shell) execLine(ctx context.Context, line string) bool {
	cwd := sh.runner.Dir
	start := time.Now()
	status, exited := sh.runInteractive(ctx, line, "")
	sh.lastDuration = time.Since(start)
	sh.lastStatus = status
	sh.cmdNumber++
	if status >= 128 && status != 130 {
		if sig := syscall.Signal(status - 128); sig > 0 && sig < 32 {
			fmt.Fprintf(os.Stderr, "%s\n", strings.ToUpper(sig.String()[:1])+sig.String()[1:])
		}
	}
	sh.record(line, cwd, status, start, sh.lastDuration)
	return exited
}

// record adds a command to history, following HISTCONTROL/HISTIGNORE-style
// rules: lines starting with a space are skipped, and so are immediate repeats.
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

// callHandler observes every simple command; bsh uses it to track aliases.
func (sh *Shell) callHandler(ctx context.Context, args []string) ([]string, error) {
	switch args[0] {
	case "history":
		if _, isFunc := sh.runner.Funcs["history"]; isFunc {
			break // a user-defined history function wins
		}
		// The interpreter claims "history" as an (unsupported) builtin; route
		// it to bsh's own implementation via the exec handler.
		args[0] = historyBuiltinName
	case "exit", "logout":
		sh.exitCalled.Store(true)
	case "alias":
		sh.aliasMu.Lock()
		for _, a := range args[1:] {
			if name, _, ok := strings.Cut(a, "="); ok {
				sh.aliases[name] = true
			}
		}
		sh.aliasMu.Unlock()
	case "unalias":
		sh.aliasMu.Lock()
		for _, a := range args[1:] {
			if a == "-a" {
				sh.aliases = map[string]bool{}
			}
			delete(sh.aliases, a)
		}
		sh.aliasMu.Unlock()
	}
	return args, nil
}

func (sh *Shell) aliasNames() []string {
	sh.aliasMu.Lock()
	defer sh.aliasMu.Unlock()
	out := make([]string, 0, len(sh.aliases))
	for a := range sh.aliases {
		out = append(out, a)
	}
	return out
}

func (sh *Shell) isAlias(name string) bool {
	sh.aliasMu.Lock()
	defer sh.aliasMu.Unlock()
	return sh.aliases[name]
}
