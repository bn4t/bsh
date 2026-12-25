// Copyright (c) 2017, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

package interp

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"maps"
	"math"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/internal"
	"github.com/bn4t/bsh/internal/sh/pattern"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

const (
	// shellReplyPS3Var, or PS3, is a special variable in Bash used by the select command,
	// while the shell is awaiting for input. the default value is [shellDefaultPS3]
	shellReplyPS3Var = "PS3"
	// shellDefaultPS3, or #?, is PS3's default value
	shellDefaultPS3 = "#? "
	// shellReplyVar, or REPLY, is a special variable in Bash that is used to store the result of
	// the select command or of the read command, when no variable name is specified
	shellReplyVar = "REPLY"
)

// cmdSubstWriter collects the output of a command substitution, which may
// be written concurrently or after it is done, such as by background jobs.
// Once a write fails, such as over the limits in [expand], every runner
// within it stops; see [Runner.stop].
type cmdSubstWriter struct {
	parent *cmdSubstWriter // the enclosing command substitution, if any
	failed atomic.Bool

	mu sync.Mutex
	w  io.Writer // [io.Discard] once the substitution is done
}

func (cw *cmdSubstWriter) Write(p []byte) (int, error) {
	return cw.write(func(w io.Writer) (int, error) { return w.Write(p) })
}

// WriteString avoids copying s, as builtins like echo write strings.
func (cw *cmdSubstWriter) WriteString(s string) (int, error) {
	return cw.write(func(w io.Writer) (int, error) { return io.WriteString(w, s) })
}

func (cw *cmdSubstWriter) write(fn func(io.Writer) (int, error)) (int, error) {
	cw.mu.Lock()
	defer cw.mu.Unlock()
	n, err := fn(cw.w)
	if err != nil {
		cw.failed.Store(true)
	}
	return n, err
}

func (r *Runner) fillExpandConfig(ctx context.Context) {
	r.ectx = ctx
	r.ecfg = &expand.Config{
		Env:  expandEnv{r},
		Warn: func(msg string) { r.errf("%s\n", msg) },
		CmdSubst: func(w io.Writer, cs *syntax.CmdSubst) error {
			r.reportBgStart(0) // runs arbitrary shell code
			if nw, ok := w.(internal.NestingWriter); ok {
				// The expansion's nesting is on the Go stack too,
				// including for the expansion of a $(<file) path.
				nesting := nw.Nesting()
				r.stmtDepth += nesting
				defer func() { r.stmtDepth -= nesting }()
			}
			switch len(cs.Stmts) {
			case 0: // nothing to do
				return nil
			case 1: // $(<file)
				word := catShortcutArg(cs.Stmts[0])
				if word == nil {
					break
				}
				path := r.literal(word)
				f, err := r.open(ctx, path, os.O_RDONLY, 0, true)
				if err != nil {
					return err
				}
				_, err = io.Copy(w, f)
				f.Close()
				return err
			}
			r2 := r.subshell(false)
			r2.jc = nil          // like bash, command substitutions have no job control
			r2.inLoop = r.inLoop // break ends the substitution
			cw := &cmdSubstWriter{parent: r.cmdSubst, w: w}
			r2.stdout, r2.cmdSubst = cw, cw
			r2.stmts(ctx, cs.Stmts)
			r2.exitSubshell()
			cw.mu.Lock()
			cw.w = io.Discard // w may be reused once we return
			cw.mu.Unlock()
			r.lastExpandExit = r2.exit
			if r2.exit.fatalExit {
				return r2.exit.err // surface fatal errors immediately
			}
			return nil
		},
		ProcSubst: func(ps *syntax.ProcSubst) (string, error) {
			if ps.Op == syntax.CmdInTemp { // zsh's =(...)
				return "", fmt.Errorf("unsupported")
			}
			if len(ps.Stmts) == 0 { // nothing to do
				return os.DevNull, nil
			}

			psf, err := r.procSubstHandler(r.handlerCtx(ctx, handlerKindProcSubst, ps.OpPos), ps.Op)
			if err != nil {
				return "", err
			}
			r.procSubsts.add(psf)

			r2 := r.bgSubshell()
			r2.jc = nil // nor do process substitutions
			// Nothing may ever open the process substitution,
			// so it is only waited on while it may still be used.
			openCtx, cancel := context.WithCancel(ctx)
			r.hold(cancelCloser(cancel), nil)
			stdout := r.origStdout
			// TODO: note that `man bash` mentions that `wait` only waits for the last
			// process substitution as long as it is $!; the logic here would mean we wait for all of them.
			bg := r.newBgProc()
			bg.procSubst = true
			r.bgProcs = append(r.bgProcs, bg)
			r.bgJobs.Go(func() {
				defer func() {
					*bg.exit = r2.exit
					close(bg.done)
				}()
				defer r2.releaseHolds(0)
				defer func() {
					r.procSubsts.remove(psf)
					if psf.Cleanup == nil {
						return
					}
					if err := psf.Cleanup(); err != nil {
						r.errf("cleaning up process substitution: %v\n", err)
					}
				}()
				f, err := psf.OpenSubshell(openCtx)
				if err != nil {
					r.errf("cannot open process substitution: %v\n", err)
					return
				}
				defer func() {
					if err := f.Close(); err != nil {
						r.errf("closing process substitution: %v\n", err)
					}
				}()
				switch ps.Op {
				case syntax.CmdIn:
					r2.stdout = f
				case syntax.CmdOut:
					stdin, err := newStdinFile(f)
					if err != nil {
						r.errf("cannot use process substitution as stdin: %v\n", err)
						return
					}
					r2.stdin = stdin
					r2.stdout = stdout
				default:
					// Should only happen if we forgot a case above.
					panic(fmt.Sprintf("unexpected process substitution operator: %q", ps.Op))
				}
				r2.dropUnusedHolds(len(r2.holds))
				r2.stmts(ctx, ps.Stmts)
				r2.exitSubshell()
			})
			return psf.Path, nil
		},
	}
	r.updateExpandOpts()
}

// catShortcutArg checks if a statement is of the form "$(<file)". The redirect
// word is returned if there's a match, and nil otherwise.
func catShortcutArg(stmt *syntax.Stmt) *syntax.Word {
	if stmt.Cmd != nil || stmt.Negated || stmt.Background || stmt.Coprocess || stmt.Disown {
		return nil
	}
	if len(stmt.Redirs) != 1 {
		return nil
	}
	redir := stmt.Redirs[0]
	if redir.Op != syntax.RdrIn {
		return nil
	}
	return redir.Word
}

func (r *Runner) updateExpandOpts() {
	if r.opts[optNoGlob] {
		r.ecfg.ReadDir2 = nil
	} else {
		r.ecfg.ReadDir2 = func(s string) ([]fs.DirEntry, error) {
			return r.readDirHandler(r.handlerCtx(r.ectx, handlerKindReadDir, todoPos), s)
		}
	}
	r.ecfg.GlobStar = r.opts[optGlobStar]
	r.ecfg.DotGlob = r.opts[optDotGlob]
	r.ecfg.NoCaseGlob = r.opts[optNoCaseGlob]
	r.ecfg.NullGlob = r.opts[optNullGlob]
	r.ecfg.NoUnset = r.opts[optNoUnset]
	r.ecfg.ExtGlob = r.opts[optExtGlob]
}

func (r *Runner) expandErr(err error) {
	if err == nil {
		return
	}
	r.errf("%v\n", err)
	_, unsetParam := errors.AsType[expand.UnsetParameterError](err)
	_, fatal := errors.AsType[internal.FatalError](err)
	switch {
	case unsetParam && r.interactive:
		// Like in Bash, an interactive shell abandons the command line.
		r.exit.discard()
	case unsetParam:
		// Like in Bash, ${x?} and nounset exit a non-interactive shell.
		r.exit.code = 1
		r.exit.exiting = true
	case fatal, errors.Is(err, errReadOnly):
		// Others abandon the current commands, including an expansion
		// which assigns to a read-only variable, like ${i=3} or $((i=3)).
		r.exit.discard()
	}
}

// arithm evaluates the expression of an arithmetic command, which is either
// "((" or "let", reporting any error, which is returned too.
func (r *Runner) arithm(cmd string, expr syntax.ArithmExpr) (int, error) {
	n, err := expand.ArithmCommand(r.ecfg, cmd, expr)
	return n, r.arithmErr(err)
}

// arithmErr reports an error of an arithmetic command, if any.
func (r *Runner) arithmErr(err error) error {
	_, expandErr := errors.AsType[internal.ArithmExpandError](err)
	_, fatal := errors.AsType[internal.FatalError](err)
	if expandErr || fatal {
		// Expanding a word like ${x:?msg} fails like in any expansion,
		// as does an error in a subscript like a[1/0].
		r.expandErr(err)
	} else if err != nil {
		// Unlike an expansion, the arithmetic command ((i=3)) and let
		// fail without exiting the shell when evaluating the expression.
		r.errf("%v\n", err)
		r.exit.code = 1
	}
	return err
}

// subscript evaluates the subscript of an indexed array element, like i+1
// in a[i+1]=x. Like in Bash, an error doing so abandons the current commands.
func (r *Runner) subscript(expr syntax.ArithmExpr) (int, error) {
	n, err := expand.Arithm(r.ecfg, expr)
	err = internal.Fatal(err)
	r.expandErr(err)
	return n, err
}

func (r *Runner) fields(words ...*syntax.Word) []string {
	strs, err := expand.Fields(r.ecfg, words...)
	r.expandErr(err)
	return strs
}

func (r *Runner) literal(word *syntax.Word) string {
	str, err := expand.Literal(r.ecfg, word)
	r.expandErr(err)
	return str
}

func (r *Runner) assignWord(word *syntax.Word) string {
	str, err := expand.AssignValue(r.ecfg, word)
	r.expandErr(err)
	return str
}

func (r *Runner) document(word *syntax.Word) string {
	str, err := expand.Document(r.ecfg, word)
	r.expandErr(err)
	return str
}

func (r *Runner) pattern(word *syntax.Word) string {
	str, err := expand.Pattern(r.ecfg, word)
	r.expandErr(err)
	return str
}

// expandEnviron exposes [Runner]'s variables to the expand package.
type expandEnv struct {
	r *Runner
}

var _ expand.WriteEnviron = expandEnv{}

func (e expandEnv) Get(name string) expand.Variable {
	return e.r.lookupVar(name)
}

func (e expandEnv) Set(name string, vr expand.Variable) error {
	return e.r.setVarIn(name, vr, declPlain)
}

var (
	_ internal.ElemSetter = expandEnv{}
	_ internal.IntVars    = expandEnv{}
)

func (e expandEnv) IntVar(name string) (int64, bool) { return e.r.intVar(name) }

func (e expandEnv) SetIntVar(name string, val int64) bool {
	return e.r.setString(name, strconv.FormatInt(val, 10))
}

func (e expandEnv) SetElem(name string, assoc bool, index int, key, val string) bool {
	return e.r.setElem(name, assoc, index, key, val)
}

// Each lists the variables the shell computes, such as RANDOM, before the
// assigned ones, so that ${!BASH*} and the like list them as in bash.
func (e expandEnv) Each(fn func(name string, vr expand.Variable) bool) {
	for _, name := range dynamicVars {
		if e.r.writeEnv.Get(name).Declared() {
			continue // listed with the assigned variables
		}
		if vr := e.r.lookupVar(name); vr.IsSet() && !fn(name, vr) {
			return
		}
	}
	e.r.writeEnv.Each(fn)
}

// dynamicVars are the variables [Runner.lookupVar] computes.
var dynamicVars = []string{
	"BASH", "BASHPID", "BASH_COMMAND", "BASH_LINENO", "BASH_SOURCE", "BASH_SUBSHELL",
	"BASH_VERSINFO", "BASH_VERSION", "DIRSTACK", "EPOCHREALTIME", "EPOCHSECONDS",
	"FUNCNAME", "HOSTNAME", "HOSTTYPE", "MACHTYPE", "OSTYPE", "PIPESTATUS", "PPID",
	"RANDOM", "SECONDS", "SRANDOM",
}

var _ expand.WriteEnviron = (*overlayEnviron)(nil)

var todoPos syntax.Pos // for handlerCtx callers where we don't yet have a position

func (r *Runner) handlerCtx(ctx context.Context, kind handlerKind, pos syntax.Pos) context.Context {
	hc := HandlerContext{
		runner:         r,
		kind:           kind,
		Env:            &overlayEnviron{parent: r.writeEnv},
		Dir:            r.Dir,
		Pos:            pos,
		Stdout:         r.stdout,
		Stderr:         r.stderr,
		LastExitStatus: int(r.lastExit.code),
	}
	if r.stdin != nil { // do not leave hc.Stdin as a typed nil
		hc.Stdin = r.stdin
	}
	return context.WithValue(ctx, handlerCtxKey{}, hc)
}

func (r *Runner) out(s string) {
	_, err := io.WriteString(r.stdout, s)
	r.checkPipe(err)
}

// checkPipe ends the shell, unless it is interactive, once nothing reads its
// output anymore. A program would be killed by SIGPIPE, which the shell can't
// rely on for the elements of a pipeline, as they are all the same process.
func (r *Runner) checkPipe(err error) {
	if err == nil || !errors.Is(err, syscall.EPIPE) || r.interactive && r.subshellLevel == 0 {
		return
	}
	if _, ok := r.traps["PIPE"]; !ok {
		r.brokenPipe = true
	}
}

func (r *Runner) outf(format string, a ...any) {
	fmt.Fprintf(r.stdout, format, a...)
}

// errf prints an error message, starting like bash's; see [Runner.errPrefix].
func (r *Runner) errf(format string, a ...any) {
	if prefix := r.errPrefix(); prefix != "" {
		format = strings.ReplaceAll(prefix, "%", "%%") + format
	}
	fmt.Fprintf(r.stderr, format, a...)
}

// notef prints to stderr what isn't an error, such as a job notice, as is.
func (r *Runner) notef(format string, a ...any) {
	fmt.Fprintf(r.stderr, format, a...)
}

// errPrefix returns what an error message starts with when [ErrorPrefixes]
// is enabled: the shell's name ($0) in an interactive shell, and otherwise
// the file being run, or $0, and the line, like "script.sh: line 3: ".
func (r *Runner) errPrefix() string {
	if !r.errPrefixes {
		return ""
	}
	if r.interactive || r.line == 0 {
		return r.errName() + ": "
	}
	return fmt.Sprintf("%s: line %d: ", r.errName(), r.line)
}

// errName is the name error messages start with: $0 in an interactive
// shell, else the file being run, or $0 for code without one, like -c.
func (r *Runner) errName() string {
	if !r.interactive {
		if src := r.lookupVar("BASH_SOURCE"); len(src.List) > 0 && src.List[0] != "" {
			return src.List[0]
		}
	}
	return r.lookupVar("0").Str
}

// syntaxErr reports a syntax error in the code which eval or source, as
// builtin, is about to run from file. With [ErrorPrefixes], it reads like
// bash's: "lib.sh: line 2: msg" for a file, "script.sh: eval: line 3: msg"
// for eval.
func (r *Runner) syntaxErr(builtin, file string, err error) {
	pe, ok := errors.AsType[syntax.ParseError](err)
	switch {
	case !r.errPrefixes || !ok:
		r.errf("%s: %v\n", builtin, err)
	case file != "":
		r.notef("%s: line %d: %s\n", file, pe.Pos.Line(), pe.Text)
	default:
		r.notef("%s: %s: line %d: %s\n", r.errName(), builtin, pe.Pos.Line(), pe.Text)
	}
}

// posPrefix returns pos to start an error message with, unless
// [Runner.errPrefix] already gives its line.
func (r *Runner) posPrefix(pos syntax.Pos) string {
	if r.errPrefixes {
		return ""
	}
	return pos.String() + ": "
}

// unsupported reports syntax which only other language variants support.
func (r *Runner) unsupported() {
	r.errf("unsupported\n")
	r.exit.code = 1
}

func (r *Runner) stop(ctx context.Context) bool {
	// Some traps trigger on exit, so we do want those to run.
	if r.exit.discarding || !r.handlingTrap && (r.exit.returning || r.exit.exiting) {
		return true
	}
	if r.breakEnclosing > 0 || r.contnEnclosing > 0 {
		return true // skip the rest of the loop's body, however nested
	}
	if r.brokenPipe {
		// Like a program killed by SIGPIPE, such as in `yes | head`.
		r.brokenPipe = false
		r.exit = exitStatus{code: 128 + 13, exiting: true}
		return true
	}
	for cw := r.cmdSubst; cw != nil; cw = cw.parent {
		if cw.failed.Load() {
			return true
		}
	}
	if err := ctx.Err(); err != nil {
		r.exit.fatal(err)
		return true
	}
	if r.opts[optNoExec] {
		return true
	}
	return false
}

// maxStmtDepth is the maximum number of nested statements.
// Each nested call counted by [maxCallDepth] may itself nest many statements,
// such as a recursive function with a deeply nested body.
const maxStmtDepth = 10_000

func (r *Runner) stmt(ctx context.Context, st *syntax.Stmt) {
	if r.inCode {
		// Whatever the statement does must come after what compiled code did.
		r.inCode = false
		r.syncIO()
		defer r.resumeCode()
	}
	if r.stop(ctx) {
		return
	}
	if r.sigs != nil && r.sigs.any.Load() {
		r.runPendingTraps(ctx)
		if r.stop(ctx) {
			return
		}
	}
	if r.stmtDepth >= maxStmtDepth {
		r.exit.fatal(fmt.Errorf("statement nesting is deeper than %d levels", maxStmtDepth))
		return
	}
	r.stmtDepth++
	oldLine := r.line
	r.line = st.Pos().Line()
	defer func() { r.stmtDepth--; r.line = oldLine }()
	r.exit = exitStatus{}
	if st.Disown || st.Coprocess { // zsh's &| or &!, or mksh's |&
		r.unsupported()
	} else if st.Background {
		r.stmtBackground(ctx, st)
	} else {
		r.stmtSync(ctx, st)
	}
	r.lastExit = r.exit
}

// stmtBackground starts a statement as a background job.
func (r *Runner) stmtBackground(ctx context.Context, st *syntax.Stmt) {
	r2 := r.bgSubshell()
	r2.bgJobs = new(sync.WaitGroup)
	st2 := *st
	st2.Background = false
	r2.bgDropHolds = true
	bg := r.newBgProc()
	parent, stopAfter := ctx, func() bool { return false }
	if r.jobsCtx != nil {
		// The job outlives the statement, keeping only its values.
		parent = context.WithoutCancel(ctx)
	}
	bgCtx, cancel := context.WithCancelCause(parent)
	if r.jobsCtx != nil {
		// Like the SIGHUP which Bash sends its jobs when its terminal hangs up.
		stopAfter = context.AfterFunc(r.jobsCtx, func() { cancel(killSignal(1)) })
		r2.jobsCtx = nil // nested jobs follow the job which started them
	}
	bg.stmt, bg.cancel = &st2, cancel
	bg.num = r.nextJobNum()
	if r.jc != nil {
		// The job gets its own process group, in the background.
		g := r.jc.newGroup(false)
		g.cancel = cancel
		bgCtx = withJobGroup(bgCtx, g)
		bg.group = g
	}
	// A plain command call may amount to starting exactly one external
	// program, in which case $! expands to its real PID like in other
	// shells, which fork background statements as child processes.
	// Only the default exec handler reports a started program; custom
	// call or exec handlers may run commands in arbitrary ways.
	if ce, ok := st.Cmd.(*syntax.CallExpr); ok && len(ce.Args) > 0 &&
		r.execHandlerIsDefault && r.callHandler == nil {
		bg.started = make(chan int, 1)
		r2.bgStarted = bg.started
	}
	r.bgProcs = append(r.bgProcs, bg)
	r.bgJobs.Go(func() {
		r2.Run(bgCtx, &st2)
		r2.reportBgStart(0) // in case we didn't get to start a program
		r2.exitSubshell()
		r2.releaseHolds(0)
		if sig, ok := context.Cause(bgCtx).(killSignal); ok {
			r2.exit = exitStatus{code: 128 + uint8(sig)} // like Bash
		}
		*bg.exit = r2.exit
		close(bg.done)
		// The jobs started within this one, including those of its
		// subshells, follow its context; release it once they are done.
		// As each of them waits in turn, this covers all descendants.
		r2.bgJobs.Wait()
		stopAfter()
		cancel(nil)
	})
	if r.jc != nil {
		bgp := &r.bgProcs[len(r.bgProcs)-1]
		if id := r.bgProcID(bgp); !strings.HasPrefix(id, "g") {
			r.notef("[%d] %s\n", bgp.num, id)
		} else {
			r.notef("[%d]\n", bgp.num)
		}
	}
}

// stmtHold is a file opened by a redirection, or a process substitution which
// may still be opened, shared by its statement, by exec, and by background
// subshells. The last user to release it closes it.
type stmtHold struct {
	users  atomic.Int32
	closer io.Closer

	// file is the stdin, stdout, or stderr value which uses the hold,
	// or nil to always keep it, as process substitutions are opened by path.
	file any
}

func (h *stmtHold) acquire() { h.users.Add(1) }

func (h *stmtHold) release() {
	if h.users.Add(-1) == 0 {
		h.closer.Close()
	}
}

// cancelCloser lets a process substitution be held like a file.
type cancelCloser context.CancelFunc

func (c cancelCloser) Close() error { c(); return nil }

// hold records a new hold for the current statement.
func (r *Runner) hold(closer io.Closer, file any) *stmtHold {
	h := &stmtHold{closer: closer, file: file}
	h.acquire()
	r.holds = append(r.holds, h)
	return h
}

// releaseHolds releases the holds recorded since there were n of them,
// as their statement is done.
func (r *Runner) releaseHolds(n int) {
	if n == len(r.holds) {
		return
	}
	for _, h := range r.holds[n:] {
		h.release()
	}
	r.holds = slices.Delete(r.holds, n, len(r.holds))
}

// inheritedHolds returns the holds a subshell inherits, including exec's.
func (r *Runner) inheritedHolds() []*stmtHold {
	if len(r.keptFiles) == 0 {
		return slices.Clip(r.holds)
	}
	return slices.Concat(r.holds, r.keptFiles)
}

// bgSubshell creates a background subshell which holds what it inherits
// until it calls [Runner.releaseHolds] with zero.
func (r *Runner) bgSubshell() *Runner {
	r2 := r.subshell(true)
	// Its own list, as the parent releases its holds while the subshell runs.
	r2.holds = slices.Clone(r2.holds)
	for _, h := range r2.holds {
		h.acquire()
	}
	return r2
}

// dropUnusedHolds releases the holds before index n which a background
// subshell does not use as stdin, stdout, or stderr, so that e.g. a FIFO's
// reader can see EOF, and returns how many are left.
func (r *Runner) dropUnusedHolds(n int) int {
	kept := r.holds[:0]
	for _, h := range r.holds[:n] {
		switch {
		case h.file == nil,
			!reflect.ValueOf(h.file).Comparable(), // comparing it could panic
			h.file == any(r.stdin), h.file == any(r.stdout), h.file == any(r.stderr):
			kept = append(kept, h)
		default:
			h.release()
		}
	}
	r.holds = slices.Delete(r.holds, len(kept), n)
	return len(kept)
}

// execStarted closes [Runner.execHolds] once a program inherits them,
// like a forking shell, so that e.g. a pipe's reader sees EOF in time.
func (r *Runner) execStarted() {
	// A middleware may use the files after calling the next handler.
	if r.execHandlerIsDefault {
		for _, h := range r.execHolds {
			// Unless shared, e.g. with a process substitution.
			// Closing an [os.File] again on release is a no-op.
			if h.users.Load() == 1 {
				h.closer.Close()
			}
		}
	}
	r.execHolds = nil
}

// reportBgStart is called by a background subshell once we first know whether
// its statement amounts to starting exactly one external program, with its
// process ID, or with zero when that is not the case. No-op for any other
// runner, or when called again. See [Runner.bgStarted].
//
// The parent shell blocks on this report when expanding $!, and we must never
// delay it noticeably nor deadlock with it, so a zero report must happen
// before any operation which could block indefinitely or run arbitrary user
// code, as the call sites explain: expanding a command substitution, calling
// a custom handler, or opening a redirection file, given that e.g. a FIFO
// opened for writing blocks until a reader opens the other end.
func (r *Runner) reportBgStart(pid int) {
	if r.bgStarted != nil {
		r.bgStarted <- pid
		r.bgStarted = nil
	}
}

func (r *Runner) stmtSync(ctx context.Context, st *syntax.Stmt) {
	oldIn, oldOut, oldErr, oldFDs := r.stdin, r.stdout, r.stderr, r.fds
	n := len(r.holds)
	defer func() { r.releaseHolds(n) }()
	var files []*stmtHold // excluding process substitutions, for exec
	if len(st.Redirs) > 0 {
		r.reportBgStart(0) // opening a file may block
	}
	redirected := true
	for _, rd := range st.Redirs {
		h, err := r.redir(ctx, rd)
		if err != nil {
			redirected = false
			if !r.exit.fatalExit {
				// A fatal error from a handler is reported by [Runner.Run].
				r.errf("%v\n", err)
			}
			r.exit.code = 1
			break
		}
		if h != nil {
			files = append(files, h)
		}
	}
	if r.bgDropHolds {
		// The job's own redirections may replace what it inherited.
		r.bgDropHolds = false
		n = r.dropUnusedHolds(n)
	}
	oldSole := r.soleInput
	if len(st.Redirs) > 0 && redirected && pipeRedir(st.Redirs) && r.onlyReads(st.Cmd) {
		r.soleInput = newSoleInput(r.stdin)
	}
	if r.exit.ok() && st.Cmd != nil {
		if _, ok := st.Cmd.(*syntax.CallExpr); ok {
			for _, h := range files {
				// Rather than copied by goroutines while the program runs.
				if f, ok := h.closer.(*os.File); ok && h.file == any(f) {
					r.execHolds = append(r.execHolds, h)
				}
			}
		}
		r.cmd(ctx, st.Cmd)
		r.execHolds = nil
		if _, ok := st.Cmd.(*syntax.CallExpr); ok {
			r.pipeStatus = append(r.pipeStatus[:0], int(r.exit.code))
		}
	}
	r.soleInput = oldSole
	if st.Negated {
		if r.exit.ok() {
			r.exit.code = 1
		} else {
			r.exit.clear()
		}
	} else if redirected && compoundCmd(st.Cmd) {
		// Any command within it which failed was already considered.
	} else if r.exit.discarding {
		// Abandoning the current commands skips the ERR trap.
	} else if !r.exit.ok() && !r.noErrExit {
		if cmd, ok := r.trapApplies("ERR", optErrTrace); ok {
			r.runTrap(ctx, cmd, "ERR")
		}
		// If the "errexit" option is set and a command failed, exit the shell. Exceptions:
		//
		//   conditions (if <cond>, while <cond>, etc)
		//   part of && or || lists, or any compound command ending in one;
		//   excluded via "else" above
		//   preceded by !; excluded via "else" above
		if r.opts[optErrExit] {
			r.exit.exiting = true
		}
	}
	if r.keepRedirs {
		// The exec builtin made this statement's redirections apply to the
		// shell itself, so don't undo them, and give it a hold on their files.
		r.keepRedirs = false
		for _, h := range files {
			h.acquire()
		}
		r.keptFiles = append(r.keptFiles, files...)
		r.closeCoprocFDs()
	} else if len(st.Redirs) > 0 {
		r.stdin, r.stdout, r.stderr, r.fds = oldIn, oldOut, oldErr, oldFDs
	}
}

// exitSubshell cleans up once a subshell is done, without exiting its parent.
// compoundCmd reports whether the "errexit" option and the ERR trap only
// apply to the commands within cm, rather than to its own exit status.
func compoundCmd(cm syntax.Command) bool {
	switch cm := cm.(type) {
	case *syntax.BinaryCmd:
		return cm.Op == syntax.AndStmt || cm.Op == syntax.OrStmt
	case *syntax.Block, *syntax.IfClause, *syntax.WhileClause, *syntax.ForClause, *syntax.CaseClause:
		return true
	}
	return false
}

func (r *Runner) exitSubshell() {
	r.exit.exiting = false
	r.exit.discarding = false
	r.exit.returning = false // a return only exits the subshell
	r.closeKeptFiles()
}

// closeKeptFiles closes the files kept open by "exec", as the shell exits.
// A background subshell which inherited one keeps it open until it is done.
func (r *Runner) closeKeptFiles() {
	for _, h := range r.keptFiles {
		h.release()
	}
	r.keptFiles = nil
}

func (r *Runner) cmd(ctx context.Context, cm syntax.Command) {
	if r.stop(ctx) {
		return
	}

	switch cm.(type) {
	case *syntax.CallExpr, *syntax.TestClause, *syntax.ArithmCmd, *syntax.DeclClause, *syntax.LetClause:
		if r.debugTrap(ctx, cm) && r.stop(ctx) {
			return
		}
	}

	// The most common commands have functions of their own,
	// whose stack frames are a lot smaller than that of all others.
	switch cm := cm.(type) {
	case *syntax.Block:
		r.stmts(ctx, cm.Stmts)
	case *syntax.CallExpr:
		r.callExpr(ctx, cm)
	case *syntax.ArithmCmd:
		if cm.Unsigned { // mksh's ((# expr))
			r.unsupported()
			break
		}
		n, _ := r.arithm("((", cm.X)
		r.exit.oneIf(n == 0)
	case *syntax.TestClause:
		if r.bashTest(ctx, cm.X, false) == "" && r.exit.ok() {
			// to preserve exit status code 2 for regex errors, etc
			r.exit.code = 1
		}
	case *syntax.IfClause:
		r.ifClause(ctx, cm)
	case *syntax.DeclClause:
		if !r.quickLocal(ctx, cm) {
			r.otherCmd(ctx, cm)
		}
	default:
		r.otherCmd(ctx, cm)
	}
}

// callExpr runs a simple command, or assignments without one.
func (r *Runner) callExpr(ctx context.Context, cm *syntax.CallExpr) {
	tracingEnabled := r.opts[optXTrace]
	trace := r.tracer()

	// Build new slices, to not modify the caller's AST
	// nor the slices in the alias map.
	args := cm.Args
	for i := 0; i < len(args); {
		if !r.opts[optExpandAliases] {
			break
		}
		als, ok := r.alias[args[i].Lit()]
		if !ok {
			break
		}
		args = slices.Concat(args[:i], als.args, args[i+1:])
		if !als.blank {
			break
		}
		i += len(als.args)
	}
	r.lastExpandExit = exitStatus{}
	fields := r.fields(args...)
	if len(fields) == 0 {
		for _, as := range cm.Assigns {
			name := as.Name.Value
			prev := r.lookupVar(name)
			if !tracingEnabled {
				done, err := r.assignInPlace(name, prev, as)
				if err != nil {
					r.exit.discard()
					break
				}
				if done {
					continue
				}
			}
			name, vr, err := r.assignVal(name, prev, as, "")
			if err == nil {
				err = r.setVar(name, vr)
			}
			if err != nil {
				// Like Bash, an assignment error such as writing to a
				// read-only variable abandons the current commands.
				r.exit.discard()
				break
			}

			if !tracingEnabled {
				continue
			}

			// Strangely enough, it seems like Bash prints original
			// source for arrays, but the expanded value otherwise.
			// We do the same for element assignments like `x[i]=y`,
			// and unlike bash, we print the entire value in `x+=y`.
			if as.Array != nil || as.Index != nil {
				trace.expr(as)
			} else if as.Value != nil {
				trace.stringf("%s=%s", name, quoteBash(vr.String()))
			}
			trace.newLineFlush()
		}
		// If interpreting the last expansion like $(foo) failed,
		// and the expansion and assignments otherwise succeeded,
		// we need to surface that last exit code.
		if r.exit.ok() {
			r.exit = r.lastExpandExit
		}
		return
	}

	origEnv := r.writeEnv
	if len(cm.Assigns) > 0 {
		r.writeEnv = r.prefixAssigns(cm.Assigns)
		r.syms.reset()
	}

	trace.call(fields)
	trace.newLineFlush()

	r.call(ctx, cm.Args[0].Pos(), fields)
	if r.writeEnv != origEnv {
		r.writeEnv = origEnv
		r.syms.reset()
	}
}

func (r *Runner) ifClause(ctx context.Context, cm *syntax.IfClause) {
	// Iterate over the elif and else clauses rather than recursing,
	// as a long chain of them could otherwise overflow the stack.
	for {
		oldNoErrExit := r.noErrExit
		r.noErrExit = true
		r.stmts(ctx, cm.Cond)
		r.noErrExit = oldNoErrExit

		if r.exit.ok() {
			r.stmts(ctx, cm.Then)
			break
		}
		r.exit.clear()
		if cm = cm.Else; cm == nil || r.stop(ctx) {
			break
		}
	}
}

// otherCmd runs the commands which [Runner.cmd] doesn't on its own.
func (r *Runner) otherCmd(ctx context.Context, cm syntax.Command) {
	tracingEnabled := r.opts[optXTrace]
	trace := r.tracer()

	switch cm := cm.(type) {
	case *syntax.Subshell:
		r2 := r.subshell(false)
		r2.stmts(ctx, cm.Stmts)
		r2.exitSubshell()
		r.exit = r2.exit
	case *syntax.BinaryCmd:
		switch cm.Op {
		case syntax.AndStmt, syntax.OrStmt:
			oldNoErrExit := r.noErrExit
			r.noErrExit = true
			r.stmt(ctx, cm.X)
			r.noErrExit = oldNoErrExit
			if r.exit.ok() == (cm.Op == syntax.AndStmt) {
				r.stmt(ctx, cm.Y)
			}
		case syntax.Pipe, syntax.PipeAll:
			pr, pw, err := newPipe()
			if err != nil {
				r.exit.fatal(err) // not being able to create a pipe is rare but critical
				return
			}
			r2 := r.subshell(true)
			r2.inLoop = r.inLoop && pipeElemInLoop(cm.X)
			r2.stdout = pw
			if cm.Op == syntax.PipeAll {
				r2.stderr = pw
			} else {
				r2.stderr = r.stderr
			}
			handed := r.execHolds // when running a pipeline element
			r.execHolds = nil
			if handed != nil && r2.stderr == r.stdout {
				handed = nil // the handed pipe end is used by both elements
			}
			var wg sync.WaitGroup
			wg.Go(func() {
				r2.pipeElem(ctx, cm.X, pw, nil)
				r2.exitSubshell()
			})
			var yStatus []int
			if r.opts[optLastPipe] {
				// Like Bash, the shell holds its stdin while the command runs.
				oldIn := r.stdin
				r.stdin = pr
				r.stmt(ctx, cm.Y)
				r.stdin = oldIn
				pr.Close()
				yStatus = pipeStatusOf(cm.Y, r)
			} else {
				// Like Bash, the last command runs in a subshell too,
				// so `cmd | read x` does not set x in the current shell.
				r3 := r.subshell(false)
				r3.inLoop = r.inLoop && pipeElemInLoop(cm.Y)
				r3.stdin = pr
				if r3.onlyReads(cm.Y) {
					r3.soleInput = newSoleInput(pr)
				}
				r3.pipeElem(ctx, cm.Y, pr, handed)
				r3.exitSubshell()
				r.exit = r3.exit
				yStatus = pipeStatusOf(cm.Y, r3)
				// Its background jobs are not the parent shell's,
				// but keep waiting on any process substitutions it started.
				// Forget those which finished, to not grow without bound.
				r.pipeProcSubsts = slices.DeleteFunc(r.pipeProcSubsts, isDone)
				for _, bg := range r3.bgProcs {
					if bg.procSubst {
						r.pipeProcSubsts = append(r.pipeProcSubsts, bg.done)
					}
				}
				r.pipeProcSubsts = append(r.pipeProcSubsts, r3.pipeProcSubsts...)
			}
			wg.Wait()
			r.pipeStatus = append(pipeStatusOf(cm.X, r2), yStatus...)
			if r.opts[optPipeFail] && !r2.exit.ok() && r.exit.ok() {
				r.exit = r2.exit
			}
			if r2.exit.fatalExit {
				r.exit.fatal(r2.exit.err) // surface fatal errors immediately
			}
		}
	case *syntax.WhileClause:
		if cm.Braces || cm.Short { // zsh's alternate forms
			r.unsupported()
			break
		}
		last := exitStatus{} // of the last command run in the body
		for i := 0; !r.stop(ctx); i++ {
			if r.hotLoop(ctx, cm, i, nil) {
				break
			}
			oldNoErrExit := r.noErrExit
			r.noErrExit = true
			// Like in Bash, the condition is part of the loop.
			broken := r.loopStmtsBroken(ctx, cm.Cond)
			r.noErrExit = oldNoErrExit
			if broken {
				break
			}

			stop := r.exit.ok() == cm.Until
			r.exit.clear()
			if stop {
				if r.exit.ok() && !r.stop(ctx) {
					r.exit = last
				}
				break
			}
			if r.loopStmtsBroken(ctx, cm.Do) {
				break
			}
			last = r.exit
		}
	case *syntax.ForClause:
		if cm.Foreach || cm.Short { // zsh's alternate forms
			r.unsupported()
			break
		}
		switch y := cm.Loop.(type) {
		case *syntax.WordIter:
			if y.Name == nil || y.Lparen.IsValid() { // e.g. zsh's multi-name for loops, or for i (words)
				r.unsupported()
				break
			}
			name := y.Name.Value
			items := r.Params // for i; do ...

			inToken := y.InPos.IsValid()
			if inToken {
				items = r.fields(y.Items...) // for i in ...; do ...
			}

			if cm.Select {
				ps3 := cmp.Or(r.envGet(shellReplyPS3Var), shellDefaultPS3)

				for menu := true; ; {
					if menu {
						// display menu
						for i, word := range items {
							r.notef("%d) %v\n", i+1, word)
						}
						menu = false
					}
					r.notef("%s", ps3)

					line, err := r.readLine(ctx, true, '\n', -1)
					if err != nil {
						r.notef("\n")
						r.exit.code = 1
						break
					}
					if len(line) == 0 {
						menu = true // no reply; show the menu again
						continue
					}

					reply := string(line)
					r.setVarString(shellReplyVar, reply)

					value := ""
					if c, _ := strconv.Atoi(reply); c > 0 && c <= len(items) {
						value = items[c-1]
					}
					if r.setVarString(name, value) != nil {
						r.exit.code = 1
						break
					}

					// execute commands until break or return is encountered
					if r.loopStmtsBroken(ctx, cm.Do) {
						break
					}
				}
				break
			}

			for i, field := range items {
				if r.hotLoop(ctx, cm, i, items[i:]) || !r.setLoopVar(y, field) {
					break
				}
				if r.loopStmtsBroken(ctx, cm.Do) || r.stop(ctx) {
					break
				}
			}
		case *syntax.CStyleLoop:
			if y.Init != nil {
				if _, err := r.arithm("((", y.Init); err != nil {
					break
				}
			}
			for i := 0; ; i++ {
				if r.hotLoop(ctx, cm, i, nil) {
					break
				}
				if y.Cond != nil {
					if n, err := r.arithm("((", y.Cond); n == 0 || err != nil {
						break
					}
				}
				if r.stop(ctx) || r.loopStmtsBroken(ctx, cm.Do) || r.stop(ctx) {
					break
				}
				if y.Post != nil {
					if _, err := r.arithm("((", y.Post); err != nil {
						break
					}
				}
			}
		}
	case *syntax.RepeatClause: // only with zsh
		r.unsupported()
	case *syntax.FuncDecl:
		if cm.Name == nil { // e.g. zsh's anonymous or multi-name functions
			r.unsupported()
			break
		}
		r.setFunc(cm.Name.Value, cm.Body)
		r.defFiles.Store(cm.Body, r.currentFile())
	case *syntax.LetClause:
		if tracingEnabled {
			trace.string("let")
			for _, expr := range cm.Exprs {
				trace.stringf(" %s", r.letArgString(trace.printer, expr))
			}
			trace.newLineFlush()
		}
		var val int
		for _, expr := range cm.Exprs {
			var err error
			if val, err = r.arithm("let", expr); err != nil {
				break // like Bash, stop at the first error
			}
		}
		r.exit.oneIf(val == 0)
	case *syntax.CaseClause:
		if slices.ContainsFunc(cm.Items, func(ci *syntax.CaseItem) bool {
			return ci.Op == syntax.ResumeKorn // mksh's and zsh's ;|
		}) {
			r.unsupported()
			break
		}
		trace.string("case ")
		trace.expr(cm.Word)
		trace.string(" in")
		trace.newLineFlush()
		str := r.literal(cm.Word)
		runNext := false // whether the previous item ended with ";&"
		for _, ci := range cm.Items {
			if !runNext && !slices.ContainsFunc(ci.Patterns, func(word *syntax.Word) bool {
				return r.match(r.pattern(word), str)
			}) {
				continue
			}
			r.stmts(ctx, ci.Stmts)
			switch ci.Op {
			case syntax.Fallthrough: // ";&" runs the next item unconditionally
				runNext = true
			case syntax.Resume: // ";;&" resumes matching
				runNext = false
			default: // ";;" or the last item stop
				return
			}
		}
	case *syntax.DeclClause:
		// Like Bash, the arguments are expanded and assigned outside of
		// the temporary environment, which only provides the values of
		// the variables it holds.
		var temp *overlayEnviron
		if len(cm.Assigns) > 0 {
			temp = r.prefixAssigns(cm.Assigns)
		}
		scope := declPlain
		named := false
		var modes []string
		valType := ""
		declQuery := "" // "-f" or "-p" for query mode
		switch cm.Variant.Value {
		case "declare", "typeset":
			// When used in a function, "declare" acts as "local"
			// unless the "-g" option is used.
			if r.inFunc {
				scope = declLocal
			}
		case "local":
			if !r.inFunc {
				r.errf("local: can only be used in a function\n")
				r.exit.code = 1
				return
			}
			scope = declLocal
		case "export":
			modes = append(modes, "-x")
		case "readonly":
			modes = append(modes, "-r")
		case "nameref":
			valType = "-n"
		}
		flagsDone := false
		for as := range r.flattenAssigns(cm.Args) {
			if r.stop(ctx) {
				return // like Bash, an error abandons the rest
			}
			// Like Bash, flags are only parsed before the first name,
			// and "--" ends them, so that a name may start with a dash.
			if !flagsDone && as.Name.Value == "--" {
				flagsDone = true
				continue
			}
			if fp := (flagParser{remaining: []string{as.Name.Value}, plus: true}); !flagsDone && fp.more() {
				for fp.more() {
					switch flag := fp.flag(); flag {
					case "-x", "-r", "-i", "-l", "-u", "+i", "+l", "+u", "+x":
						modes = append(modes, flag)
					case "-a", "-A", "-n":
						valType = flag
					case "-g":
						scope = declGlobal
					case "-f", "-p", "-F":
						declQuery = flag
					default:
						r.errf("declare: invalid option %q\n", flag)
						r.exit.code = 2
						return
					}
				}
				continue
			}
			named, flagsDone = true, true
			name := as.Name.Value
			if !syntax.ValidName(name) {
				arg := name
				if !as.Naked {
					arg += "=" + r.literal(as.Value)
				}
				r.exit.code = r.invalidIdent(cm.Variant.Value, arg)
				continue
			}
			if declQuery == "-f" || declQuery == "-F" {
				// declare -f name prints a function's definition, and
				// declare -F name its name. Bash silently returns exit
				// 1 for missing functions.
				if body := r.Funcs[name]; body == nil {
					r.exit.code = 1
				} else if declQuery == "-F" {
					r.outf("%s\n", name)
				} else {
					r.printFunc(name, body)
				}
				continue
			}
			vr, inTemp := temp.held(name)
			if !inTemp {
				vr = r.lookupVar(name)
			}
			if declQuery == "-p" {
				// declare -p name: print variable with attributes.
				if !vr.Declared() {
					r.errf("declare: %s: not found\n", name)
					r.exit.code = 1
					continue
				}
				r.printDeclare(name, vr)
				continue
			}
			if inTemp {
				// Like Bash, a temporary variable is discarded with its
				// environment, unless it is exported, made read-only, or
				// declared as a local variable which starts from its value.
				if len(modes) == 0 && scope != declLocal {
					continue
				}
			} else if as.Naked && valType != "-n" {
				// Attributes apply to the variable a nameref refers to.
				name, vr = r.resolveName(name)
			}
			// Like Bash, a new local variable starts without a value,
			// inheriting only the export attribute.
			newLocal := scope == declLocal && !inTemp && !r.writeEnv.localInFunc(name)
			if newLocal {
				vr = expand.Variable{Exported: vr.Exported}
			}
			if as.Naked {
				switch {
				case valType == "-n":
					// A nameref without a target yet; assigning to it
					// sets the target.
					vr.Kind, vr.Str = expand.NameRef, ""
				case valType == "-a" || valType == "-A":
					var err error
					if vr, err = r.convertKind(name, vr, valType); err != nil {
						r.exit.code = 1
						continue
					}
				case newLocal || !vr.Declared():
					// Like Bash, declare a string variable without a value.
					vr.Kind = expand.String
				case inTemp:
					// Keep the temporary value.
				default:
					vr.Kind = expand.KeepValue
				}
			} else {
				var err error
				if name, vr, err = r.assignVal(name, vr, as, valType); err != nil {
					r.exit.code = 1
					continue
				}
			}
			if vr.Kind == expand.NameRef && vr.Str != "" {
				if r.checkNameRefTarget(cm.Variant.Value, name, vr.Str, false) != nil {
					r.exit.code = 1
					continue
				}
			}
			for _, mode := range modes {
				switch mode {
				case "-x":
					vr.Exported = true
				case "-r":
					vr.ReadOnly = true
				case "+x":
					vr.Exported = false
				case "-i", "+i":
					vr.Integer = mode[0] == '-'
				case "-l", "+l":
					vr.Lower = mode[0] == '-'
					vr.Upper = vr.Upper && !vr.Lower
				case "-u", "+u":
					vr.Upper = mode[0] == '-'
					vr.Lower = vr.Lower && !vr.Upper
				}
			}
			if as.Naked && (vr.Kind == expand.KeepValue || vr.List != nil || vr.Map != nil) {
				// The scope being declared in may now share an array
				// with the one it was found in.
				r.writeEnv.disown()
			}
			if err := r.setVarIn(name, vr, scope); err != nil {
				r.varErr(fmt.Errorf("%s: %w", cm.Variant.Value, err))
				r.exit.code = 1
			}
		}
		if !named {
			r.listDecls(cm.Variant.Value == "local", modes, valType, declQuery)
		}
	case *syntax.CoprocClause:
		r.coproc(ctx, cm)
	case *syntax.TimeClause:
		start := time.Now()
		su, ss, cu, cs := cpuTimes()
		if cm.Stmt != nil {
			r.stmt(ctx, cm.Stmt)
		}
		real := time.Since(start)
		su2, ss2, cu2, cs2 := cpuTimes()
		user, sys := su2-su+cu2-cu, ss2-ss+cs2-cs
		format := "\nreal\t%3lR\nuser\t%3lU\nsys\t%3lS"
		if cm.PosixFormat {
			format = "real %2R\nuser %2U\nsys %2S"
		} else if vr := r.lookupVar("TIMEFORMAT"); vr.IsSet() {
			format = vr.String()
		}
		if format == "" {
			break
		}
		// Like bash, the times go to the shell's stderr, not the command's.
		if report, bad := timeReport(format, real, user, sys); bad != "" {
			r.errf("TIMEFORMAT: `%s': invalid format character\n", bad)
		} else {
			r.notef("%s\n", report)
		}
	default:
		// Should only happen if we forgot a case above.
		r.errf("unhandled command node: %T\n", cm)
		r.exit.code = 1
	}
}

// setLoopVar sets the variable of a loop over words for its next iteration,
// reporting whether to go on.
func (r *Runner) setLoopVar(y *syntax.WordIter, field string) bool {
	name := y.Name.Value
	var err error
	if vr := r.lookupVar(name); vr.Kind != expand.NameRef {
		if !r.setString(name, field) {
			err = r.setVar(name, expand.Variable{Set: true, Exported: vr.Exported, Kind: expand.String, Str: field})
		}
	} else {
		// Like Bash, a nameref refers to each word in turn.
		err = r.setNameRef(name, vr, field, false)
	}
	if err != nil {
		r.exit.code = 1
		return false
	}
	if trace := r.tracer(); trace != nil {
		trace.stringf("for %s in", name)
		if y.InPos.IsValid() {
			for _, item := range y.Items {
				trace.string(" ")
				trace.expr(item)
			}
		} else {
			trace.string(` "$@"`)
		}
		trace.newLineFlush()
	}
	return true
}

// printDeclare prints a declare command which recreates a variable,
// like Bash's `declare -p`.
// Values are quoted differently than in Bash,
// and associative array keys are sorted.
func (r *Runner) printDeclare(name string, vr expand.Variable) {
	flags := vr.Flags()
	if flags == "" {
		flags = "-"
	}
	r.outf("declare -%s %s", flags, name)
	if !vr.IsSet() {
		r.out("\n")
		return
	}
	switch vr.Kind {
	case expand.Indexed:
		r.out("=(")
		for i, v := range vr.List {
			if i > 0 {
				r.out(" ")
			}
			idx := i
			if vr.Indexes != nil {
				idx = vr.Indexes[i]
			}
			r.outf("[%d]=%s", idx, declQuote(v))
		}
		r.out(")\n")
	case expand.Associative:
		r.out("=(")
		for _, k := range slices.Sorted(maps.Keys(vr.Map)) {
			r.outf("[%s]=%s ", assocKeyQuote(k), declQuote(vr.Map[k]))
		}
		r.out(")\n")
	default:
		r.outf("=%s\n", declQuote(vr.Str))
	}
}

// printFunc prints a function's definition, for declare -f.
func (r *Runner) printFunc(name string, body *syntax.Stmt) {
	r.outf("%s()\n", name)
	var buf bytes.Buffer
	syntax.NewPrinter().Print(&buf, body)
	r.outf("%s\n", buf.String())
}

// listDecls lists variables like Bash's declaration builtins when given no names.
// The local builtin lists the local variables of the current function.
func (r *Runner) listDecls(local bool, modes []string, valType, declQuery string) {
	switch {
	case declQuery == "-f" || declQuery == "-F":
		for _, name := range slices.Sorted(maps.Keys(r.Funcs)) {
			if declQuery == "-F" {
				r.outf("declare -f %s\n", name)
			} else {
				r.printFunc(name, r.Funcs[name])
			}
		}
		return
	case !local && len(modes) == 0 && valType == "" && declQuery == "":
		// TODO: list variables and functions like Bash's `set` builtin.
		return
	}
	names := make(map[string]string) // normalized to original names
	for name := range r.writeEnv.Each {
		if syntax.ValidName(name) {
			names[r.writeEnv.normalize(name)] = name
		}
	}
	for _, name := range slices.Sorted(maps.Values(names)) {
		if local && !r.writeEnv.localInFunc(name) {
			continue
		}
		vr := r.lookupVar(name)
		if !vr.Declared() {
			continue
		}
		if !local && !declMatches(vr, modes, valType) {
			continue
		}
		r.printDeclare(name, vr)
	}
}

// declMatches reports whether a declaration builtin with no names lists a variable.
// Like Bash, -a and -A require an array type, and the other attributes
// match any variable which has any of them.
func declMatches(vr expand.Variable, modes []string, valType string) bool {
	switch valType {
	case "-a":
		if vr.Kind != expand.Indexed {
			return false
		}
	case "-A":
		if vr.Kind != expand.Associative {
			return false
		}
	case "-n":
		modes = append(slices.Clip(modes), valType)
	}
	if len(modes) == 0 {
		return true
	}
	for _, mode := range modes {
		switch {
		case mode == "-x" && vr.Exported,
			mode == "-r" && vr.ReadOnly,
			mode == "-n" && vr.Kind == expand.NameRef:
			return true
		}
	}
	return false
}

// pipeElem runs a pipeline element holding its end of the pipe,
// which a nested pipeline hands to its last element.
func (r *Runner) pipeElem(ctx context.Context, st *syntax.Stmt, end io.Closer, handed []*stmtHold) {
	n := len(r.holds)
	h := r.hold(end, end)
	switch cm := st.Cmd.(type) {
	case *syntax.CallExpr:
		r.execHolds = append(handed, h)
	case *syntax.BinaryCmd:
		if cm.Op == syntax.Pipe || cm.Op == syntax.PipeAll {
			r.execHolds = append(handed, h)
		}
	}
	r.stmt(ctx, st)
	r.releaseHolds(n)
}

// pipeElemInLoop reports whether a pipeline element keeps the enclosing loop.
// Like in Bash, a simple command does, so that break or continue only end
// its subshell, whereas a compound command like { break; } does not.
func pipeElemInLoop(st *syntax.Stmt) bool {
	switch cm := st.Cmd.(type) {
	case *syntax.CallExpr:
		return true
	case *syntax.BinaryCmd: // the elements of a longer pipeline
		return cm.Op == syntax.Pipe || cm.Op == syntax.PipeAll
	}
	return false
}

// prefixAssigns returns a temporary environment for a command's prefix
// assignments. Like in Bash, a function sees it as its caller's scope,
// and each assignment after the first expands within it.
func (r *Runner) prefixAssigns(assigns []*syntax.Assign) *overlayEnviron {
	parent := r.writeEnv
	temp := &overlayEnviron{parent: parent, kind: scopeTemp, syms: r.syms}
	r.writeEnv = temp
	r.syms.reset()
	for _, as := range assigns {
		// The temporary variable starts from the string value,
		// so that x+=y appends and arrays are replaced.
		name, prev := r.resolveName(as.Name.Value)
		scalar := expand.Variable{Set: prev.IsSet(), Kind: expand.String, Str: prev.String()}
		name, vr, err := r.assignVal(name, scalar, as, "")
		if err == errAbandoned {
			break
		} else if err != nil {
			continue
		}
		vr.Exported = true // always exported
		// Like Bash, report any error and run the command anyway.
		r.varErr(temp.set(name, vr))
	}
	r.writeEnv = parent
	r.syms.reset()
	return temp
}

func (r *Runner) flattenAssigns(args []*syntax.Assign) iter.Seq[*syntax.Assign] {
	return func(yield func(*syntax.Assign) bool) {
		for _, as := range args {
			// Convert "declare $x" into "declare value".
			// Don't use syntax.Parser here, as we only want the basic
			// splitting by '='.
			if as.Name != nil {
				if !yield(as) {
					return
				}
				continue
			}
			for _, field := range r.fields(as.Value) {
				as := &syntax.Assign{}
				name, val, ok := strings.Cut(field, "=")
				as.Name = &syntax.Lit{Value: name}
				if !ok {
					as.Naked = true
				} else {
					as.Value = expandedWord(val)
				}
				if !yield(as) {
					return
				}
			}
		}
	}
}

// letArgString reproduces one expression of a let clause as bash would print it
// when tracing, that is, as the single quoted word that bash's let receives.
func (r *Runner) letArgString(printer *syntax.Printer, expr syntax.ArithmExpr) string {
	if word, ok := expr.(*syntax.Word); ok {
		return quoteBash(r.literal(word))
	}
	// The printer only prints an arithmetic expression as part of a parent node,
	// so print a let clause holding just this expression and drop the keyword.
	// The keyword borrows the expression's position to stay on the same line.
	// TODO: drop this workaround if [syntax.Printer.Print] learns to print
	// an arithmetic expression on its own.
	var sb strings.Builder
	if err := printer.Print(&sb, &syntax.LetClause{
		Let:   expr.Pos(),
		Exprs: []syntax.ArithmExpr{expr},
	}); err != nil { // should never happen
		panic(err)
	}
	return strings.TrimPrefix(sb.String(), "let ")
}

func (r *Runner) match(pat, name string) bool {
	mode := pattern.EntireString | pattern.ExtendedOperators
	if r.opts[optNoCaseMatch] {
		mode |= pattern.NoGlobCase
	}
	matcher, err := internal.ExtendedPatternMatcher(pat, mode)
	if err != nil {
		// A malformed pattern simply does not match, like in bash.
		// Any other error, such as an unsupported extended pattern, is reported.
		if _, ok := errors.AsType[*pattern.SyntaxError](err); !ok {
			r.expandErr(err)
		}
		return false
	}
	return matcher(name)
}

func elapsedString(d time.Duration, posix bool) string {
	if posix {
		return fmt.Sprintf("%.2f", d.Seconds())
	}
	mins := int(d.Minutes())
	sec := math.Mod(d.Seconds(), 60.0)
	return fmt.Sprintf("%dm%.3fs", mins, sec)
}

// timeReport formats the times of a timed command like bash's TIMEFORMAT:
// %R, %U and %S are the real, user and system time in seconds, %P the
// percentage of CPU, and %% a percent sign. A digit after the % sets how
// many decimals to show, up to 3, and l the long form like 1m2.345s.
// Like bash, values are truncated rather than rounded. It returns the
// character after a % which is none of these, if any.
func timeReport(format string, real, user, sys time.Duration) (_, bad string) {
	var sb strings.Builder
	for i := 0; i < len(format); i++ {
		if format[i] != '%' || i+1 == len(format) {
			sb.WriteByte(format[i])
			continue
		}
		i++
		switch format[i] {
		case '%':
			sb.WriteByte('%')
			continue
		case 'P':
			pct := 0.0
			if real > 0 {
				pct = float64(user+sys) / float64(real) * 100
			}
			fmt.Fprintf(&sb, "%.2f", pct)
			continue
		}
		prec, long := 3, false
		if c := format[i]; c >= '0' && c <= '9' {
			prec = min(int(c-'0'), 3)
			i++
		}
		if i < len(format) && format[i] == 'l' {
			long = true
			i++
		}
		if i == len(format) {
			return "", ""
		}
		var d time.Duration
		switch format[i] {
		case 'R':
			d = real
		case 'U':
			d = user
		case 'S':
			d = sys
		default:
			return "", format[i : i+1]
		}
		ms := d.Milliseconds()
		secs := ms / 1000
		if long {
			fmt.Fprintf(&sb, "%dm", secs/60)
			secs %= 60
		}
		fmt.Fprintf(&sb, "%d", secs)
		if prec > 0 {
			frac := fmt.Sprintf("%03d", ms%1000)
			fmt.Fprintf(&sb, ".%s", frac[:prec])
		}
		if long {
			sb.WriteByte('s')
		}
	}
	return sb.String(), ""
}

func (r *Runner) stmts(ctx context.Context, stmts []*syntax.Stmt) {
	for _, stmt := range stmts {
		r.stmt(ctx, stmt)
	}
}

// scriptStmts runs the statements of a script, such as a file or the
// argument to eval. Bash reads and runs a script one line at a time, and an
// error such as assigning to a read-only variable abandons the commands
// being run without exiting the shell, so we skip the rest of the line
// and resume at the next one. With errexit, the shell exits instead.
func (r *Runner) scriptStmts(ctx context.Context, stmts []*syntax.Stmt) {
	for i := 0; i < len(stmts); i++ {
		r.stmt(ctx, stmts[i])
		if !r.endDiscard() {
			continue
		}
		// Only a separator lets the next statement start on the same line.
		for i+1 < len(stmts) && stmts[i].Semicolon.IsValid() &&
			stmts[i+1].Pos().Line() == stmts[i].Semicolon.Line() {
			i++
		}
	}
}

// endDiscard stops abandoning commands after an error, reporting whether
// the shell carries on rather than exit; see [Runner.scriptStmts].
func (r *Runner) endDiscard() bool {
	if !r.exit.discarding {
		return false
	}
	r.exit.discarding = false
	if r.opts[optErrExit] {
		return false
	}
	r.exit.exiting = false
	return true
}

func (r *Runner) hdocReader(rd *syntax.Redirect) (stdinFile, error) {
	pr, pw, err := newPipe()
	if err != nil {
		return nil, err
	}
	hdoc := r.hdocString(rd)
	if hdocNeedsNewline(rd) {
		// Like Bash, end a body cut short by EOF or a backquote with a newline.
		hdoc += "\n"
	}
	// We write to the pipe in a new goroutine,
	// as pipe writes may block once the buffer gets full.
	// We still construct and buffer the entire heredoc first,
	// as doing it concurrently would lead to different semantics and be racy.
	go func() {
		io.WriteString(pw, hdoc)
		pw.Close()
	}()
	return pr, nil
}

// hdocQuotedDelim reports whether a here-document delimiter word is quoted,
// as in "<<'EOF'" or "<<\EOF", which makes its body literal.
// Keep in sync with unquotedWordBytes in the syntax package.
func hdocQuotedDelim(word *syntax.Word) bool {
	for _, wp := range word.Parts {
		switch wp := wp.(type) {
		case *syntax.Lit:
			if strings.Contains(wp.Value, "\\") {
				return true
			}
		case *syntax.SglQuoted, *syntax.DblQuoted:
			return true
		}
	}
	return false
}

// hdocWord returns a here-document body, or one of its lines, as a string.
// A quoted delimiter, as in "<<'EOF'", makes the body literal,
// in which case the parser only gives us literal parts.
func (r *Runner) hdocWord(word *syntax.Word, quoted bool) string {
	if quoted {
		if lit := word.Lit(); lit != "" {
			return lit
		}
	}
	return r.document(word)
}

// hdocString returns the body of a here-document as a string.
func (r *Runner) hdocString(rd *syntax.Redirect) string {
	if rd.Hdoc == nil {
		return "" // an empty here-document
	}
	quoted := hdocQuotedDelim(rd.Word)
	if rd.Op != syntax.DashHdoc {
		return r.hdocWord(rd.Hdoc, quoted)
	}
	// Strip the leading tabs from each line.
	var buf strings.Builder
	var cur []syntax.WordPart
	flushLine := func() {
		buf.WriteString(r.hdocWord(&syntax.Word{Parts: cur}, quoted))
		cur = cur[:0]
	}
	for _, wp := range rd.Hdoc.Parts {
		lit, ok := wp.(*syntax.Lit)
		if !ok {
			cur = append(cur, wp)
			continue
		}
		first := true
		for part := range strings.SplitSeq(lit.Value, "\n") {
			if !first {
				flushLine()
				buf.WriteByte('\n')
			}
			first = false
			if len(cur) == 0 { // not after an expansion or escaped newline
				part = strings.TrimLeft(part, "\t")
			}
			cur = append(cur, &syntax.Lit{Value: part})
		}
	}
	flushLine()
	return buf.String()
}

// hdocNeedsNewline reports whether a here-document body was cut short
// in the middle of a line, by EOF or by a closing backquote.
// Keep in sync with the copy in the syntax package's printer.
func hdocNeedsNewline(rd *syntax.Redirect) bool {
	if rd.Hdoc == nil || rd.ClosePos.IsValid() {
		return false
	}
	lit, ok := rd.Hdoc.Parts[len(rd.Hdoc.Parts)-1].(*syntax.Lit)
	return !ok || !strings.HasSuffix(lit.Value, "\n")
}

// redir applies a redirection, returning a hold on the file it opened, if any.
func (r *Runner) redir(ctx context.Context, rd *syntax.Redirect) (*stmtHold, error) {
	n, err := r.redirFD(rd)
	if err != nil {
		return nil, err
	}
	// Note that Hdoc is nil for an empty here-document.
	if rd.Op == syntax.Hdoc || rd.Op == syntax.DashHdoc {
		pr, err := r.hdocReader(rd)
		if err != nil {
			return nil, err
		}
		r.setFD(n, pr, nil)
		return r.hold(pr, pr), nil
	}
	arg := r.literal(rd.Word)
	switch rd.Op {
	case syntax.WordHdoc:
		pr, pw, err := newPipe()
		if err != nil {
			return nil, err
		}
		r.setFD(n, pr, nil)
		// We write to the pipe in a new goroutine,
		// as pipe writes may block once the buffer gets full.
		go func() {
			io.WriteString(pw, arg)
			io.WriteString(pw, "\n")
			pw.Close()
		}()
		return r.hold(pr, pr), nil
	case syntax.DplOut:
		return nil, r.dupFD(n, arg, false)
	case syntax.DplIn:
		return nil, r.dupFD(n, arg, true)
	case syntax.RdrIn, syntax.RdrOut, syntax.AppOut, syntax.RdrClob,
		syntax.RdrAll, syntax.AppAll, syntax.RdrInOut:
		// done further below
	default:
		return nil, fmt.Errorf("unhandled redirect op: %v", rd.Op)
	}
	mode := os.O_RDONLY
	switch rd.Op {
	case syntax.AppOut, syntax.AppAll:
		mode = os.O_WRONLY | os.O_CREATE | os.O_APPEND
	case syntax.RdrOut, syntax.RdrAll, syntax.RdrClob:
		mode = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	case syntax.RdrInOut:
		mode = os.O_RDWR | os.O_CREATE
	}
	if r.opts[optNoClobber] && (rd.Op == syntax.RdrOut || rd.Op == syntax.RdrAll) {
		// set -C: > doesn't truncate an existing regular file; >| does.
		if info, err := r.stat(ctx, r.absPath(arg)); err == nil && info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s: cannot overwrite existing file", arg)
		}
	}
	f, err := r.open(ctx, arg, mode, 0o666, false)
	if err != nil {
		return nil, err
	}
	switch rd.Op {
	case syntax.RdrIn:
		stdin, err := newStdinFile(f)
		if err != nil {
			return nil, err
		}
		r.setFD(n, stdin, nil)
		if n == 0 {
			r.ownStdin = stdin
		}
		return r.hold(f, stdin), nil
	case syntax.RdrOut, syntax.AppOut, syntax.RdrClob:
		r.setFD(n, nil, f)
	case syntax.RdrInOut:
		rd, err := newStdinFile(f)
		if err != nil {
			return nil, err
		}
		r.setFD(n, rd, f)
	case syntax.RdrAll, syntax.AppAll:
		r.stdout = f
		r.stderr = f
	}
	return r.hold(f, f), nil
}

func (r *Runner) loopStmtsBroken(ctx context.Context, stmts []*syntax.Stmt) bool {
	oldInLoop := r.inLoop
	r.inLoop = true
	defer func() {
		r.inLoop = oldInLoop
		if !oldInLoop { // break 9 only ends as many loops as there are
			r.breakEnclosing, r.contnEnclosing = 0, 0
		}
	}()
	for _, stmt := range stmts {
		r.stmt(ctx, stmt)
		if r.contnEnclosing > 0 {
			r.contnEnclosing--
			return r.contnEnclosing > 0
		}
		if r.breakEnclosing > 0 {
			r.breakEnclosing--
			return true
		}
	}
	return false
}

func (r *Runner) call(ctx context.Context, pos syntax.Pos, args []string) {
	if r.stop(ctx) {
		return
	}
	if r.callHandler != nil {
		var err error
		args, err = r.callHandler(r.handlerCtx(ctx, handlerKindCall, pos), args)
		if err != nil {
			// handler's custom fatal error
			r.exit.fatal(err)
			return
		}
	}
	name := args[0]
	body := r.Funcs[name]
	builtin := body == nil && r.isBuiltin(name)
	if body != nil || builtin {
		r.execHolds = nil // the files may be used after any program they start
	}
	if body != nil {
		r.reportBgStart(0) // not one external program
		r.callFunc(ctx, pos.Line(), name, body, r.unit(body), args[1:])
		return
	}
	if builtin {
		r.reportBgStart(0) // not one external program
		if code, ok := r.quickBuiltin(name, args[1:]); ok {
			r.exit = exitStatus{code: code}
			return
		}
		exiting := r.exit.exiting
		exit := r.builtin(ctx, pos, name, args[1:])
		if r.exit.exiting && !exiting {
			// An expansion error within the builtin, like in the subscript
			// of `unset 'a[1/0]'`, abandons the line or exits the shell.
			return
		}
		r.exit = exit
		return
	}
	r.exec(ctx, pos, args)
}

// maxCallDepth is the maximum number of nested function calls and sourced files,
// similar to FUNCNEST in Bash and Zsh. Nested eval calls are limited separately.
const maxCallDepth = 1000

// enterCall increments depth, or reports false along with
// a fatal error if [maxCallDepth] is reached.
func (r *Runner) enterCall(name string, depth *int) bool {
	if *depth >= maxCallDepth {
		r.exit.fatal(fmt.Errorf("%s: maximum nesting level exceeded (%d)", name, maxCallDepth))
		return false
	}
	*depth++
	return true
}

func (r *Runner) exec(ctx context.Context, pos syntax.Pos, args []string) {
	r.hash.ran(args[0])
	r.exit.fromHandlerError(r.execHandler(r.handlerCtx(ctx, handlerKindExec, pos), args))
}

func (r *Runner) open(ctx context.Context, path string, flags int, mode os.FileMode, print bool) (io.ReadWriteCloser, error) {
	// The path of an active process substitution is opened by its own
	// handler; for example, the named pipes created by the default handler
	// can only be opened directly via [os.OpenFile].
	if open := r.procSubsts.lookup(path); open != nil {
		return open(ctx, flags)
	}

	mode &^= r.umask // like bash, apply the shell's umask to created files
	f, err := r.openHandler(r.handlerCtx(ctx, handlerKindOpen, todoPos), path, flags, mode)
	// TODO: support wrapped PathError returned from openHandler.
	switch err.(type) {
	case nil:
		return f, nil
	case *os.PathError:
		if print {
			r.errf("%v\n", err)
		}
	default: // handler's custom fatal error
		r.exit.fatal(err)
	}
	return nil, err
}

func (r *Runner) stat(ctx context.Context, name string) (fs.FileInfo, error) {
	path := absPath(r.Dir, name)
	return r.statHandler(r.handlerCtx(ctx, handlerKindStat, todoPos), path, true)
}

func (r *Runner) lstat(ctx context.Context, name string) (fs.FileInfo, error) {
	path := absPath(r.Dir, name)
	return r.statHandler(r.handlerCtx(ctx, handlerKindStat, todoPos), path, false)
}

func (r *Runner) access(ctx context.Context, name string, mode AccessMode) error {
	path := absPath(r.Dir, name)
	return r.accessHandler(r.handlerCtx(ctx, handlerKindAccess, todoPos), path, mode)
}

// pipeStatusOf returns the exit codes of a pipeline element which r ran:
// all of them if it was a pipeline itself.
func pipeStatusOf(st *syntax.Stmt, r *Runner) []int {
	if b, ok := st.Cmd.(*syntax.BinaryCmd); ok && (b.Op == syntax.Pipe || b.Op == syntax.PipeAll) && len(r.pipeStatus) > 0 {
		return slices.Clone(r.pipeStatus)
	}
	return []int{int(r.exit.code)}
}
