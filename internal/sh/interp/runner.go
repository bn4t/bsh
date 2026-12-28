// Copyright (c) 2017, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

package interp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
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

	hold  stmtHold // by all shells which may write to it
	holds [1]*stmtHold

	mu     sync.Mutex
	w      io.Writer     // [io.Discard] once the substitution is done
	closed bool          // whether no shell may write to it anymore
	idle   chan struct{} // if waited for, closed along with it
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

// Close is called once no shell writes to it anymore.
func (cw *cmdSubstWriter) Close() error {
	cw.mu.Lock()
	defer cw.mu.Unlock()
	cw.closed = true
	if cw.idle != nil {
		close(cw.idle)
	}
	return nil
}

// finish waits until no shell may write to it anymore, including any background
// jobs, after which nothing is written to w, which may be reused then.
func (cw *cmdSubstWriter) finish(ctx context.Context) error {
	cw.mu.Lock()
	defer cw.mu.Unlock()
	var err error
	if !cw.closed {
		cw.idle = make(chan struct{})
		cw.mu.Unlock()
		select {
		case <-cw.idle:
		case <-ctx.Done():
			err = ctx.Err()
		}
		cw.mu.Lock()
	}
	cw.w = io.Discard
	return err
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
				r.lastExpandExit = exitStatus{}
				path, err := r.redirWord(word)
				if r.lastExpandExit.fatalExit {
					return r.lastExpandExit.err // from within the path
				}
				if r.exit.exiting {
					return nil // it failed to expand
				}
				var f io.ReadWriteCloser
				if err == nil {
					f, err = r.open(ctx, path, os.O_RDONLY, 0, false)
				}
				if err != nil {
					if !r.exit.fatalExit {
						r.redirErr(path, err)
						r.lastExpandExit.code = 1
						r.lastExit = r.lastExpandExit
					}
					return nil
				}
				r.lastExit = r.lastExpandExit
				_, err = io.Copy(w, f)
				f.Close()
				if _, ok := errors.AsType[*os.PathError](err); ok {
					err = nil // such as for a directory, which bash ignores
				}
				return err
			}
			r2 := r.subshell(false)
			if !r.opts[optInheritErrExit] && !r.opts[optPosix] {
				r2.opts[optErrExit] = false
			}
			r2.jc = nil          // like bash, command substitutions have no job control
			r2.inLoop = r.inLoop // break ends the substitution
			r2.traceDepth++
			cw := &cmdSubstWriter{parent: r.cmdSubst, w: w}
			r2.stdout, r2.cmdSubst = cw, cw
			r2.parentJobs = r.knownJobs()
			cw.hold.closer, cw.hold.file = cw, cw
			cw.hold.acquire()
			n := len(r2.holds)
			if n == 0 {
				r2.holds = cw.holds[:0] // saves an allocation
			}
			r2.holds = append(r2.holds, &cw.hold)
			if src, ok := r2.aliasedCode(cs.Stmts); ok && !cs.Aliased {
				r2.runAliasedCode(ctx, cs.Stmts, src)
			} else {
				r2.subshellStmts(ctx, cs, cs.Stmts, r.inLoop || r.inFunc)
			}
			r2.exitSubshell(ctx)
			r2.releaseHolds(n)
			if err := cw.finish(ctx); err != nil {
				r2.exit.fatal(err)
			}
			r.lastExpandExit = r2.exit
			r.lastExit = r2.exit // for $? in what is yet to be expanded
			if r2.exit.fatalExit {
				return r2.exit.err // surface fatal errors immediately
			}
			r.lastExit = exitStatus{code: r2.exit.code} // like bash, for $?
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
			if psf.file != nil {
				r.holdFD(psf.file, ps.Op == syntax.CmdOut)
			}
			// TODO: note that `man bash` mentions that `wait` only waits for the last
			// process substitution as long as it is $!; the logic here would mean we wait for all of them.
			bg, _ := newBgProc()
			bg.procSubst = true
			r.bgProcs = append(r.bgProcs, bg)
			var started chan int
			if len(ps.Stmts) == 1 && !ps.Stmts[0].Background && r.mayBeProgram(ps.Stmts[0]) {
				started = r2.reportsStart()
			}
			if ps.Op == syntax.CmdOut {
				// The shell must not exit before it has read all its input,
				// unless that is up to a program.
				r.unfinished.add(1)
				r.bgJobs.Go(func() {
					defer r.unfinished.add(-1)
					if started == nil || <-started == 0 {
						<-bg.done
					}
				})
			}
			psCtx, stop := ctx, func() {}
			if r.jobsCtx != nil && !r.interactive {
				psCtx, stop = r.outliveStmt(ctx)
				r2.jobsCtx = nil
			}
			r.bgJobs.Go(func() {
				defer stop()
				defer func() {
					r2.reportBgStart(0) // in case we didn't get to start a program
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
				default:
					// Should only happen if we forgot a case above.
					panic(fmt.Sprintf("unexpected process substitution operator: %q", ps.Op))
				}
				r2.dropUnusedHolds(len(r2.holds))
				if src, ok := r2.aliasedCode(ps.Stmts); ok {
					r2.runAliasedCode(psCtx, ps.Stmts, src)
				} else {
					r2.stmts(psCtx, ps.Stmts)
				}
				r2.exitSubshell(psCtx)
			})
			return psf.Path, nil
		},
		PromptInfo: r.PromptInfo,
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
	if redir.Op != syntax.RdrIn || redir.N != nil && redir.N.Value != "0" {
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
	r.ecfg.Stat = func(s string, follow bool) (fs.FileInfo, error) {
		return r.statHandler(r.handlerCtx(r.ectx, handlerKindStat, todoPos), s, follow)
	}
	r.ecfg.GlobStar = r.opts[optGlobStar]
	r.ecfg.DotGlob = r.opts[optDotGlob]
	r.ecfg.NoCaseGlob = r.opts[optNoCaseGlob]
	r.ecfg.NullGlob = r.opts[optNullGlob]
	r.ecfg.NoUnset = r.opts[optNoUnset]
	r.ecfg.ExtGlob = r.opts[optExtGlob]
	r.ecfg.FailGlob = r.opts[optFailGlob]
	r.ecfg.NoCaseMatch = r.opts[optNoCaseMatch]
	r.ecfg.PatsubReplacement = r.opts[optPatsubReplacement]
}

func (r *Runner) expandErr(err error) {
	if err == nil {
		return
	}
	if ee, ok := errors.AsType[*ExitError](err); ok && ee.fatal && ee.err == nil {
		r.exit.fromHandlerError(err) // a substitution failed, which reported it
		return
	}
	if errors.Is(err, context.Canceled) {
		r.exit.fatal(err) // the shell got a signal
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
	if strings.HasSuffix(name, "]") { // what a nameref refers to
		if base, sub, ok := cutElemSubscript(name); ok {
			return e.r.setElemString(base, sub, vr.String())
		}
	}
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
	return plainInt(val) && e.r.setElem(name, assoc, index, key, val)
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
	"FUNCNAME", "FUNCNEST", "HOSTNAME", "HOSTTYPE", "MACHTYPE", "OSTYPE", "PIPESTATUS", "PPID",
	"RANDOM", "SECONDS", "SRANDOM", "_",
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
	if r.outHeld {
		r.outBuf = append(r.outBuf, s...)
		return
	}
	if s == "" || discards(r.stdout) {
		return
	}
	_, err := io.WriteString(r.stdout, s)
	r.checkPipe(err)
}

// outBytes is like [Runner.out].
func (r *Runner) outBytes(b []byte) {
	if r.outHeld {
		r.outBuf = append(r.outBuf, b...)
		return
	}
	if len(b) > 0 && !discards(r.stdout) {
		_, err := r.stdout.Write(b)
		r.checkPipe(err)
	}
}

// holdOutput collects the output of a builtin which writes it in many parts,
// but runs no commands, to write it all at once when calling the returned
// function.
func (r *Runner) holdOutput() (release func()) {
	if r.outHeld {
		return func() {}
	}
	r.outHeld = true
	return func() {
		r.outHeld = false
		r.outBytes(r.outBuf)
		r.outBuf = r.outBuf[:0]
		if cap(r.outBuf) > maxOutBuf {
			r.outBuf = nil
		}
	}
}

// maxOutBuf limits the size of a buffer for output which is kept to be used
// again.
const maxOutBuf = 1 << 16

// checkPipe ends the shell, unless it is interactive, once nothing reads its
// output anymore. A program would be killed by SIGPIPE, which the shell can't
// rely on for the elements of a pipeline, as they are all the same process.
// Any other error fails the builtin; see [Runner.checkOutput].
func (r *Runner) checkPipe(err error) {
	if err == nil {
		return
	}
	if errors.Is(err, syscall.EPIPE) && !(r.interactive && r.subshellLevel == 0) {
		if _, ok := r.traps["PIPE"]; !ok {
			r.brokenPipe = true
			return
		}
	}
	if _, ok := r.stdout.(*cmdSubstWriter); !ok && r.writeErr == nil {
		r.writeErr = err
	}
}

func (r *Runner) outf(format string, a ...any) {
	if !r.outHeld && discards(r.stdout) {
		return
	}
	r.outBytes(fmt.Appendf(nil, format, a...))
}

// flushHeld writes the output which [Runner.holdOutput] holds back before an
// error is, in case both go to the same file.
func (r *Runner) flushHeld() {
	if r.outHeld && len(r.outBuf) > 0 {
		_, err := r.stdout.Write(r.outBuf)
		r.outBuf = r.outBuf[:0]
		r.checkPipe(err)
	}
}

// checkOutput reports an error writing the output of a builtin, if there was
// any, returning its exit status.
func (r *Runner) checkOutput(name string, code uint8) uint8 {
	if r.writeErr == nil {
		return code
	}
	err := r.writeErr
	r.writeErr = nil
	r.errf("%s: write error: %s\n", name, ErrText(err))
	return max(code, 1)
}

// errf prints an error message, starting like bash's; see [Runner.errPrefix].
func (r *Runner) errf(format string, a ...any) {
	r.flushHeld()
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
	if r.exit.discarding || r.exit.returning || r.exit.exiting {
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
const maxStmtDepth = 50_000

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
	r.line = st.Pos().Line() + r.lineOffset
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
	r2.background = r.jc == nil
	st2 := *st
	st2.Background = false
	run := r2.ownSubshell(&st2)
	r2.bgDropHolds = true
	bg, pid := newBgProc()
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
	r2.setPid(pid, cancel)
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
	if r.mayBeProgram(st) {
		bg.started = r2.reportsStart()
	}
	r.bgProcs = append(r.bgProcs, bg)
	r.bgJobs.Go(func() {
		r2.Run(bgCtx, run)
		r2.reportBgStart(0) // in case we didn't get to start a program
		if sig, ok := context.Cause(bgCtx).(killSignal); ok {
			r2.exit = exitStatus{code: 128 + uint8(sig)} // like Bash
		}
		r2.exitSubshell(bgCtx)
		r2.releaseHolds(0)
		*bg.exit = r2.exit
		close(bg.done)
		// The jobs started within this one, including those of its
		// subshells, follow its context; release it once they are done.
		// As each of them waits in turn, this covers all descendants.
		r2.bgJobs.Wait()
		stopAfter()
		cancel(nil)
	})
	if r.jc != nil && r.interactive {
		bgp := &r.bgProcs[len(r.bgProcs)-1]
		if r.isProgram(bgp) {
			r.notef("[%d] %s\n", bgp.num, bgp.id)
		} else {
			r.notef("[%d]\n", bgp.num)
		}
	}
}

// outliveStmt returns the context for something which goes on in the background
// once the statement is done, with the values of its context.
func (r *Runner) outliveStmt(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	stopAfter := context.AfterFunc(r.jobsCtx, func() { cancel(killSignal(1)) })
	return ctx, func() {
		stopAfter()
		cancel(nil)
	}
}

// mayBeProgram reports whether running a statement may amount to running a
// single program.
func (r *Runner) mayBeProgram(st *syntax.Stmt) bool {
	ce, ok := st.Cmd.(*syntax.CallExpr)
	return ok && len(ce.Args) > 0 && r.execHandlerIsDefault && r.callHandler == nil
}

// reportsStart makes a background subshell report the program it starts to the
// channel; see [Runner.reportBgStart].
func (r *Runner) reportsStart() chan int {
	r.bgStarted = make(chan int, 1)
	r.unfinished.add(1)
	return r.bgStarted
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
	// fd is the descriptor it is until the statement is done, if any.
	fd int

	// keep is set for a redirection which outlives its command.
	keep bool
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

// endHolds releases the holds recorded since there were n of them, as their
// statement is done. Files which it leaves open, as exec or a redirection like
// {fd}>file do, are kept.
func (r *Runner) endHolds(n int) {
	if n == len(r.holds) {
		return
	}
	for _, h := range r.holds[n:] {
		if h.fd > 0 {
			r.setFD(h.fd, extraFD{})
		}
		if h.file != nil && r.usesFile(h.file) {
			r.keptFiles = append(r.keptFiles, h)
		} else {
			h.release()
		}
	}
	r.holds = slices.Delete(r.holds, n, len(r.holds))
}

// dropKeptFiles releases the kept files which no descriptor refers to anymore,
// such as after exec 3>&-, so that e.g. a FIFO's reader sees EOF.
func (r *Runner) dropKeptFiles() {
	r.keptFiles = slices.DeleteFunc(r.keptFiles, func(h *stmtHold) bool {
		if r.usesFile(h.file) {
			return false
		}
		h.release()
		return true
	})
}

// releaseHolds releases the holds recorded since there were n of them.
func (r *Runner) releaseHolds(n int) {
	if n == len(r.holds) {
		return
	}
	for _, h := range r.holds[n:] {
		if h.fd > 0 {
			r.setFD(h.fd, extraFD{})
		}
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

// dropUnusedHolds releases the holds before index n which no descriptor of a
// background subshell refers to, so that e.g. a FIFO's reader can see EOF, and
// returns how many are left.
func (r *Runner) dropUnusedHolds(n int) int {
	kept := r.holds[:0]
	for _, h := range r.holds[:n] {
		if h.file == nil || r.usesFile(h.file) {
			kept = append(kept, h)
		} else {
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
// a custom handler, or opening a FIFO for a redirection, which blocks until
// another process opens the other end.
func (r *Runner) reportBgStart(pid int) {
	if r.bgStarted != nil {
		r.bgStarted <- pid
		r.bgStarted = nil
		r.unfinished.add(-1)
	}
}

func (r *Runner) stmtSync(ctx context.Context, st *syntax.Stmt) {
	oldNoErrExit := r.noErrExit
	if st.Negated {
		r.noErrExit = true
	}
	redirected := true
	if len(st.Redirs) > 0 {
		redirected = r.redirectedCmd(ctx, st)
	} else {
		n := len(r.holds)
		if r.bgDropHolds {
			r.bgDropHolds = false
			n = r.dropUnusedHolds(n)
		}
		if st.Cmd != nil {
			r.cmd(ctx, st.Cmd)
		}
		r.keepRedirs = false
		r.endHolds(n)
	}
	r.execHolds = nil
	if _, ok := st.Cmd.(*syntax.Subshell); ok || !redirected || st.Cmd == nil || simpleCmd(st.Cmd) {
		r.pipeStatus = append(r.pipeStatus[:0], int(r.exit.code))
	}
	r.noErrExit = oldNoErrExit
	if st.Negated {
		if r.exit.ok() {
			r.exit.code = 1
		} else {
			r.exit.clear()
		}
	} else if redirected && compoundCmd(st.Cmd) {
		// Any command within it which failed was already considered.
	} else if st == r.pipeStmt {
		// Only the status of the entire pipeline matters.
	} else if r.exit.exiting || r.exit.returning {
		// Leaving the shell or function, or abandoning the current commands,
		// skips the ERR trap. The caller considers the status of a function.
	} else if !r.exit.ok() && !r.noErrExit {
		if t, ok := r.trapApplies("ERR", optErrTrace); ok {
			r.runTrap(ctx, t, "ERR")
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
}

// redirectedCmd runs a statement's command with its redirections. It reports
// false if one of them failed, in which case the command doesn't run.
//
// Like in Bash, the redirections of a simple command only apply to the command
// itself rather than to what its words expand, so that `echo "$(sort f)" >f`
// works.
func (r *Runner) redirectedCmd(ctx context.Context, st *syntax.Stmt) (redirected bool) {
	if r.stop(ctx) || simpleCmd(st.Cmd) && !r.debugTrap(ctx, st.Cmd) {
		return true
	}
	m := r.markRedirs()
	n := m.holds // changes if a job drops what it inherited
	cm, _ := st.Cmd.(*syntax.CallExpr)
	redirect := func() bool {
		redirected = r.redirect(ctx, st.Redirs, st.Cmd)
		if r.bgDropHolds {
			// The job's own redirections may replace what it inherited.
			r.bgDropHolds = false
			m.undo = len(r.redirUndo) // as the job ends with this command
			clear(r.redirUndo)
			n = r.dropUnusedHolds(n)
		}
		if cm != nil && redirected {
			r.holdForExec(n)
		}
		return redirected
	}
	switch cmd := st.Cmd.(type) {
	case *syntax.CallExpr:
		redirected = true // unless it gets to them
		r.callExpr(ctx, cmd, redirect)
	case *syntax.DeclClause:
		redirected = true // likewise
		var d declaration
		if !r.expandDecl(ctx, &d, cmd) || r.stop(ctx) {
			break
		}
		exit := r.exit // of the arrays which it assigned
		r.exit = exitStatus{}
		if redirect() {
			r.exit = exit
			r.declare(ctx, &d)
			r.lastArg.setDecl(cmd)
			r.exit.code = r.checkOutput(cmd.Variant.Value, r.exit.code)
		}
	default:
		if redirect() && cmd != nil {
			r.command(ctx, cmd)
		}
	}
	if st == r.subshellStmt {
		r.keepRedirs = true // a subshell's traps may still use its redirections
	}
	r.undoRedirs(m)
	r.endHolds(n)
	if len(r.keptFiles) > 0 {
		r.dropKeptFiles()
	}
	if !redirected {
		r.exit.code = 1
	}
	return redirected
}

// holdForExec lets a program close the files opened since there were n holds,
// rather than have goroutines copy to or from them while the program runs.
func (r *Runner) holdForExec(n int) {
	for _, h := range r.holds[n:] {
		if f, ok := h.closer.(*os.File); ok && h.file == any(f) && !h.keep && h.fd == 0 {
			r.execHolds = append(r.execHolds, h)
		}
	}
}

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

// exitSubshell cleans up once a subshell is done, without exiting its parent.
func (r *Runner) exitSubshell(ctx context.Context) {
	if r.killedBy() != syscall.SIGKILL {
		if ctx.Err() != nil && r.traps["EXIT"].cmd != "" {
			// Like in the main shell, it runs even if a signal ended the shell.
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			r.fillExpandConfig(ctx)
		}
		r.runExitTrap(ctx)
	}
	r.exit.exiting = false
	r.exit.discarding = false
	r.exit.returning = false // a return only exits the subshell
	r.closeKeptFiles()
	r.releaseSignals()
	r.syms.reset() // the parent shell may have variables of the same names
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
	if r.stop(ctx) || simpleCmd(cm) && !r.debugTrap(ctx, cm) {
		return
	}
	r.command(ctx, cm)
}

// command runs a command, once [Runner.cmd] ran the trap for it, if any.
func (r *Runner) command(ctx context.Context, cm syntax.Command) {
	// The most common commands have functions of their own,
	// whose stack frames are a lot smaller than that of all others.
	switch cm := cm.(type) {
	case *syntax.Block:
		r.stmts(ctx, cm.Stmts)
	case *syntax.CallExpr:
		r.callExpr(ctx, cm, nil)
	case *syntax.ArithmCmd:
		if cm.Unsigned { // mksh's ((# expr))
			r.unsupported()
			break
		}
		if r.opts[optXTrace] {
			r.trace("(( " + arithmCmdSource(cm) + " ))")
		}
		n, _ := r.arithm("((", cm.X)
		r.exit.oneIf(n == 0)
	case *syntax.TestClause:
		if code := r.condTest(ctx, cm.X, false); r.exit.ok() {
			r.exit.code = code
		}
	case *syntax.IfClause:
		r.ifClause(ctx, cm)
	case *syntax.DeclClause:
		if r.opts[optXTrace] || !r.quickLocal(cm) {
			r.otherCmd(ctx, cm)
			r.exit.code = r.checkOutput(cm.Variant.Value, r.exit.code)
		}
		r.lastArg.setDecl(cm)
	default:
		r.otherCmd(ctx, cm)
	}
}

// callExpr runs a simple command, or assignments without one. The redirections
// only happen after expanding it; redirect does them, if there are any, or
// reports false.
func (r *Runner) callExpr(ctx context.Context, cm *syntax.CallExpr, redirect func() bool) {
	r.lastExpandExit = exitStatus{}
	fields := r.fields(cm.Args...)
	if len(fields) == 0 {
		if redirect != nil && r.stop(ctx) {
			return
		}
		r.assigns(cm)
		if redirect != nil && !r.stop(ctx) {
			redirect()
		}
		return
	}
	origEnv, env := r.writeEnv, r.writeEnv
	if len(cm.Assigns) > 0 {
		env = r.prefixAssigns(cm.Assigns)
	}
	if r.opts[optXTrace] {
		r.trace(traceFields(fields))
	}
	if redirect != nil && (r.stop(ctx) || !redirect()) {
		return
	}
	if env != origEnv {
		r.writeEnv = env
		r.syms.reset()
		env.ofFunc = r.Funcs[fields[0]] != nil
	}
	r.call(ctx, cm.Args[0].Pos(), fields)
	r.lastArg.set(fields[len(fields)-1])
	if r.writeEnv != origEnv {
		r.writeEnv = origEnv
		r.syms.reset()
		if env.value("OPTIND") != nil {
			r.resetGetopts()
		}
	}
}

// assigns runs the assignments of a command which is nothing else.
func (r *Runner) assigns(cm *syntax.CallExpr) {
	for _, as := range cm.Assigns {
		if r.opts[optXTrace] {
			as = r.traceAssign(as)
		}
		name := as.Name.Value
		prev := r.lookupVar(name)
		done, err := r.assignInPlace(name, prev, as)
		if err == nil && !done {
			var vr expand.Variable
			if name, vr, err = r.assignVal(name, prev, as, ""); err == nil {
				err = r.setVar(name, vr)
			}
		}
		if err != nil {
			// Like Bash, an assignment error such as writing to a
			// read-only variable abandons the current commands.
			r.exit.discard()
			break
		}
	}
	// If interpreting the last expansion like $(foo) failed,
	// and the expansion and assignments otherwise succeeded,
	// we need to surface that last exit code.
	if r.exit.ok() {
		r.exit = r.lastExpandExit
	}
	r.lastArg.set("")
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
	switch cm := cm.(type) {
	case *syntax.Subshell:
		r2 := r.subshell(false)
		r2.subshellStmts(ctx, cm, cm.Stmts, r.inLoop || r.inFunc)
		r2.exitSubshell(ctx)
		r.exit = r2.exit
		r.curCmd = cm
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
			debugRan := r.debugRan
			if len(r.traps) > 0 && !debugRan {
				debugRan = r.debugPipeline(ctx, cm.X)
				if debugRan {
					r.debugPipeline(ctx, cm.Y)
				}
				if r.stop(ctx) {
					return
				}
			}
			pr, pw, err := newPipe()
			if err != nil {
				r.exit.fatal(err) // not being able to create a pipe is rare but critical
				return
			}
			r2 := r.subshell(true)
			r2.parentJobs = slices.Clone(r.knownJobs())
			r2.debugRan = debugRan && !compoundElem(cm.X)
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
			})
			var yStatus []int
			if r.opts[optLastPipe] {
				// Like Bash, the shell holds its stdin while the command runs.
				oldIn := r.stdin
				r.stdin = pr
				r.debugRan = debugRan && !compoundElem(cm.Y)
				r.stmt(ctx, cm.Y)
				r.stdin = oldIn
				pr.Close()
				yStatus = pipeStatusOf(cm.Y, r)
			} else {
				// Like Bash, the last command runs in a subshell too,
				// so `cmd | read x` does not set x in the current shell.
				r3 := r.subshell(false)
				r3.parentJobs = r.knownJobs()
				r3.debugRan = debugRan && !compoundElem(cm.Y)
				r3.inLoop = r.inLoop && pipeElemInLoop(cm.Y)
				r3.stdin = pr
				if r3.onlyReads(cm.Y) {
					r3.soleInput = newSoleInput(pr, false)
				}
				r3.pipeElem(ctx, cm.Y, pr, handed)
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
				if r.opts[optXTrace] {
					r.trace(strings.Replace(loopSource(y), "for", "select", 1))
				}
				ps3 := cmp.Or(r.envGet(shellReplyPS3Var), shellDefaultPS3)

				if !r.debugTrap(ctx, cm) {
					break
				}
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
						r.out("\n")
						r.exit.code = r.checkOutput("select", 1)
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
				if r.hotLoop(ctx, cm, i, items[i:]) {
					break
				}
				if len(r.traps) > 0 && !r.debugTrap(ctx, cm) {
					if r.stop(ctx) {
						break
					}
					continue
				}
				if !r.setLoopVar(y, field) {
					break
				}
				if r.loopStmtsBroken(ctx, cm.Do) || r.stop(ctx) {
					break
				}
			}
		case *syntax.CStyleLoop:
			if y.Init != nil && r.debugArithm(ctx, y.Init) {
				r.traceArithm(y.Init)
				if _, err := r.arithm("((", y.Init); err != nil {
					break
				}
			}
			for i := 0; ; i++ {
				if r.hotLoop(ctx, cm, i, nil) {
					break
				}
				if y.Cond != nil && r.debugArithm(ctx, y.Cond) {
					r.traceArithm(y.Cond)
					if n, err := r.arithm("((", y.Cond); n == 0 || err != nil {
						break
					}
				}
				if r.stop(ctx) || r.loopStmtsBroken(ctx, cm.Do) || r.stop(ctx) {
					break
				}
				if y.Post != nil && r.debugArithm(ctx, y.Post) {
					r.traceArithm(y.Post)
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
		if r.opts[optXTrace] {
			line := "let"
			for _, expr := range cm.Exprs {
				line += " " + r.letArgString(expr)
			}
			r.trace(line)
		}
		var val int
		for _, expr := range cm.Exprs {
			var err error
			if val, err = r.arithm("let", expr); err != nil {
				break // like Bash, stop at the first error
			}
		}
		r.exit.oneIf(val == 0)
		if n := len(cm.Exprs); n > 0 {
			r.lastArg.setNode(cm.Exprs[n-1])
		}
	case *syntax.CaseClause:
		if slices.ContainsFunc(cm.Items, func(ci *syntax.CaseItem) bool {
			return ci.Op == syntax.ResumeKorn // mksh's and zsh's ;|
		}) {
			r.unsupported()
			break
		}
		if len(r.traps) > 0 && !r.debugTrap(ctx, cm) {
			break
		}
		if r.opts[optXTrace] {
			r.trace("case " + nodeSource(cm.Word) + " in")
		}
		str := r.literal(cm.Word)
		runNext := false // whether the previous item ended with ";&"
		for _, ci := range cm.Items {
			if !runNext && !slices.ContainsFunc(ci.Patterns, func(word *syntax.Word) bool {
				// Unlike in [[, a variable only has such operators with extglob.
				extGlob := r.opts[optExtGlob] || slices.ContainsFunc(word.Parts, func(part syntax.WordPart) bool {
					_, ok := part.(*syntax.ExtGlob)
					return ok
				})
				return r.match(r.pattern(word), str, extGlob)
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
		r.declClause(ctx, cm)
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
			err = r.setVar(name, withString(vr, field))
		}
	} else {
		// Like Bash, a nameref refers to each word in turn.
		err = r.setNameRef(name, vr, field, false)
	}
	if err != nil {
		r.exit.code = 1
		return false
	}
	if r.opts[optXTrace] {
		r.trace(loopSource(y))
	}
	return true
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
	run := r.ownSubshell(st)
	r.pipeStmt = run
	r.stmt(ctx, run)
	r.exitSubshell(ctx) // while it still has its end of the pipe
	r.releaseHolds(n)
}

// ownSubshell returns what to run for a statement in a subshell which was only
// started for it. Like in bash, (list) doesn't start yet another one then.
func (r *Runner) ownSubshell(st *syntax.Stmt) *syntax.Stmt {
	sub, ok := st.Cmd.(*syntax.Subshell)
	if !ok || st.Negated {
		return st
	}
	r.subshellStmt = &syntax.Stmt{
		Position: st.Position,
		Cmd:      &syntax.Block{Lbrace: sub.Lparen, Rbrace: sub.Rparen, Stmts: sub.Stmts, Last: sub.Last},
		Redirs:   st.Redirs,
	}
	return r.subshellStmt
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

// compoundElem reports whether [Runner.debugPipeline] skips a pipeline
// element, whose subshell then runs the trap itself if it inherits it.
func compoundElem(st *syntax.Stmt) bool {
	return !simpleCmd(st.Cmd) && !pipeElemInLoop(st)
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
		scalar := expand.Variable{Set: prev.IsSet(), Integer: prev.Integer, Kind: expand.String, Str: prev.String()}
		name, vr, err := r.assignVal(name, scalar, as, "")
		if err == errAbandoned {
			break
		} else if err != nil {
			continue
		}
		vr.Exported, vr.Integer = true, false
		if r.opts[optXTrace] {
			r.trace(string(appendQuoted([]byte(as.Name.Value+"="), vr.String())))
		}
		// Like Bash, report any error and run the command anyway.
		r.varErr(temp.set(name, vr))
		if name == "OPTIND" {
			r.resetGetopts()
		}
	}
	r.writeEnv = parent
	r.syms.reset()
	return temp
}

// letArgString reproduces one expression of a let clause as bash would print it
// when tracing, that is, as the single quoted word that bash's let receives.
func (r *Runner) letArgString(expr syntax.ArithmExpr) string {
	if word, ok := expr.(*syntax.Word); ok {
		return string(appendQuoted(nil, r.literal(word)))
	}
	return arithmSource(expr)
}

func (r *Runner) match(pat, name string, extGlob bool) bool {
	mode := pattern.EntireString
	if extGlob {
		mode |= pattern.ExtendedOperators
	}
	if r.opts[optNoCaseMatch] {
		mode |= pattern.NoGlobCase
	}
	matcher, err := internal.ExtendedPatternMatcher(pat, mode)
	if err != nil {
		r.expandErr(err)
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

// hdocString returns the body of a here-document as a string.
func (r *Runner) hdocString(rd *syntax.Redirect) string {
	if rd.Hdoc == nil {
		return "" // an empty here-document
	}
	word := hdocWord(rd)
	doc := ""
	if hdocQuotedDelim(rd.Word) {
		// The body is literal, and the parser only gives us literal parts.
		doc = word.Lit()
	} else {
		doc = r.document(word)
	}
	if hdocNeedsNewline(rd) {
		// Like Bash, end a body cut short by EOF or a backquote with a newline.
		doc += "\n"
	}
	return doc
}

// hdocWord returns the body of a here-document without the leading tabs of
// each line if it is to be stripped of them, as in "<<-EOF".
func hdocWord(rd *syntax.Redirect) *syntax.Word {
	if rd.Op != syntax.DashHdoc {
		return rd.Hdoc
	}
	word := &syntax.Word{}
	lineStart := true
	for _, wp := range rd.Hdoc.Parts {
		lit, ok := wp.(*syntax.Lit)
		if !ok {
			word.Parts = append(word.Parts, wp)
			lineStart = false
			continue
		}
		var buf strings.Builder
		for line := range strings.Lines(lit.Value) {
			if lineStart { // not after an expansion or escaped newline
				line = strings.TrimLeft(line, "\t")
			}
			buf.WriteString(line)
			lineStart = true
		}
		lineStart = strings.HasSuffix(lit.Value, "\n")
		word.Parts = append(word.Parts, &syntax.Lit{Value: buf.String()})
	}
	return word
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

// redirect applies the redirections of a command in order, reporting any error
// and returning false then. [Runner.undoRedirs] undoes them.
func (r *Runner) redirect(ctx context.Context, redirs []*syntax.Redirect, cm syntax.Command) bool {
	sole := soleRedir(redirs)
	if sole >= 0 && !r.onlyReads(cm) {
		sole = -1
	}
	for i, rd := range redirs {
		arg, err := "", error(nil)
		n, err := r.redirFD(rd)
		if err == nil {
			switch rd.Op {
			// Note that Hdoc is nil for an empty here-document.
			case syntax.Hdoc, syntax.DashHdoc:
				arg = r.hdocString(rd)
			case syntax.WordHdoc:
				arg = r.literal(rd.Word) + "\n"
			default:
				arg, err = r.redirWord(rd.Word)
			}
		}
		if err == nil && r.stop(ctx) {
			return false // an expansion failed
		}
		if err == nil {
			err = r.redir(ctx, rd, n, arg, i == sole)
		}
		if name, ok := redirVar(rd); ok && err == nil && arg != "-" {
			if r.setVarString(name, strconv.Itoa(n)) != nil {
				r.setFD(n, extraFD{})
				return false
			}
		}
		if err != nil {
			r.redirErr(arg, err)
			return false
		}
	}
	return true
}

// redirErr reports an error of a redirection from or to arg.
func (r *Runner) redirErr(arg string, err error) {
	if r.exit.fatalExit {
		return // a fatal error from a handler is reported by [Runner.Run]
	}
	r.flushOutput()
	if _, ok := errors.AsType[*os.PathError](err); ok {
		r.errf("%s: %s\n", arg, ErrText(err))
	} else {
		r.errf("%v\n", err)
	}
}

// redirWord expands the word a redirection refers to, which like in Bash must
// result in a single field.
func (r *Runner) redirWord(word *syntax.Word) (string, error) {
	if !mayBeFields(word) {
		return r.literal(word), nil
	}
	fields := r.fields(word)
	if len(fields) != 1 {
		if r.exit.exiting {
			return "", nil // it failed to expand
		}
		var buf strings.Builder
		syntax.NewPrinter().Print(&buf, word)
		return "", fmt.Errorf("%s: ambiguous redirect", buf.String())
	}
	return fields[0], nil
}

// mayBeFields reports whether a word could expand to any number of fields.
func mayBeFields(word *syntax.Word) bool {
	for _, part := range word.Parts {
		switch part := part.(type) {
		case *syntax.Lit:
			if !expand.PlainLit(part.Value, true) {
				return true
			}
		case *syntax.SglQuoted:
		case *syntax.DblQuoted:
			for _, part := range part.Parts {
				if pe, ok := part.(*syntax.ParamExp); ok && !expand.PlainParam(pe) || ok && pe.Param.Value == "@" {
					return true // such as "$@"
				}
			}
		default:
			return true
		}
	}
	return false
}

// redir applies a redirection of the descriptor n from or to arg, which is the
// document itself for a here-document. sole is set if nothing but the read
// builtin uses the standard input which it is for; see [Runner.onlyReads].
// Compiled code and the interpreter share this.
func (r *Runner) redir(ctx context.Context, rd *syntax.Redirect, n int, arg string, sole bool) error {
	keep := false // whether it stays once the command is done, like in Bash
	if _, ok := redirVar(rd); ok && !r.opts[optVarRedirClose] {
		keep = arg != "-"
	}
	set := r.redirFDTo
	if keep {
		set = r.setFD
	}
	if n == 0 && r.soleInput != nil {
		if m, ok := devFD(arg); ok && m == 0 || rd.Op == syntax.DplIn && arg == "0" {
			return nil // from itself
		}
		r.soleInput = nil // it isn't for what this reads from
	}
	mode := os.O_RDONLY
	switch rd.Op {
	case syntax.WordHdoc, syntax.Hdoc, syntax.DashHdoc:
		if sole {
			// Nothing else needs a file.
			r.soleInput = &inputBuffer{file: memFile, mode: inputMemory, buf: []byte(arg), end: len(arg)}
			set(n, extraFD{r: memFile})
			return nil
		}
		f, written, err := docFile(arg)
		if err != nil {
			return err
		}
		r.hdocInput = r.hdocInput || !written
		r.hold(f, f).keep = keep
		fd := extraFD{r: f}
		fd.w, _ = any(f).(io.Writer)
		set(n, fd)
		return nil
	case syntax.DplOut, syntax.DplIn:
		ok, err := r.dupFD(n, arg, set)
		if ok || err != nil {
			return err
		}
		if rd.Op == syntax.DplIn || rd.N != nil && n != 1 || arg == "" {
			return fmt.Errorf("%s: ambiguous redirect", arg)
		}
		// Like in Bash, >&file is the same as &>file.
		fallthrough
	case syntax.RdrAll, syntax.RdrOut, syntax.RdrClob:
		mode = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	case syntax.AppOut, syntax.AppAll:
		mode = os.O_WRONLY | os.O_CREATE | os.O_APPEND
	case syntax.RdrInOut:
		mode = os.O_RDWR | os.O_CREATE
	case syntax.RdrIn:
	default:
		return fmt.Errorf("unhandled redirect op: %v", rd.Op)
	}
	var fd extraFD
	opened := false
	if m, ok := devFD(arg); ok && r.procSubsts.lookup(arg) == nil {
		if fd, ok = r.getFD(m); !ok {
			return &os.PathError{Op: "open", Path: arg, Err: syscall.EBADF}
		}
	} else if null := r.devNullFor(arg, mode); null != nil {
		fd = extraFD{r: null, w: null}
	} else {
		if r.opts[optNoClobber] && mode&os.O_TRUNC != 0 && rd.Op != syntax.RdrClob {
			// set -C: > doesn't truncate an existing regular file; >| does.
			info, err := r.stat(ctx, r.absPath(arg))
			if err == nil && info.Mode().IsRegular() {
				return fmt.Errorf("%s: cannot overwrite existing file", arg)
			} else if err != nil {
				mode |= os.O_EXCL // or a dangling symlink
			}
		}
		r.flushOutput()
		f, err := r.open(ctx, arg, mode, 0o666, false)
		if mode&os.O_EXCL != 0 && errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%s: cannot overwrite existing file", arg)
		} else if err != nil {
			return err
		}
		opened = true
		fd.w = f
		if rd.Op == syntax.RdrIn || rd.Op == syntax.RdrInOut {
			if fd.r, err = newStdinFile(f); err != nil {
				f.Close()
				return err
			}
		} else {
			fd.r = fileInput(f)
		}
		h := r.hold(f, f)
		h.keep = keep
		if rd.Op == syntax.RdrIn {
			h.file = fd.r
		}
	}
	switch rd.Op {
	case syntax.RdrAll, syntax.AppAll, syntax.DplOut:
		set(1, fd)
		set(2, fd)
		return nil
	}
	set(n, fd)
	if n == 0 && rd.Op == syntax.RdrIn && opened {
		r.ownStdin = fd.r
		if sole {
			r.soleInput = soleFile(rd, fd.r)
		}
	}
	return nil
}

// devNullFor returns the shared file for a redirection from or to /dev/null, or
// nil for any other path.
func (r *Runner) devNullFor(path string, mode int) *os.File {
	if path != os.DevNull || r.openHandler != nil {
		return nil
	}
	return devNull(mode & (os.O_WRONLY | os.O_RDWR))
}

// mayBlock reports whether opening a file may block, like a FIFO does until
// something else opens it too.
func (r *Runner) mayBlock(ctx context.Context, path string) bool {
	if r.openHandler != nil {
		return true
	}
	if r.procSubsts.lookup(path) != nil {
		return false // the shell itself is about to
	}
	info, err := r.stat(ctx, path)
	return err == nil && !info.Mode().IsRegular()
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
		r.callFunc(ctx, pos.Line()+r.lineOffset, name, body, r.unit(body), args[1:])
		return
	}
	if builtin {
		r.reportBgStart(0) // not one external program
		if code, ok := r.quickBuiltin(name, args[1:]); ok {
			r.exit = exitStatus{code: r.checkOutput(name, code)}
			return
		}
		exiting := r.exit.exiting
		exit := r.builtin(ctx, pos, name, args[1:])
		exit.code = r.checkOutput(name, exit.code)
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
// Calls in nested subshells take a lot more time and memory each.
const (
	maxCallDepth     = 10_000
	maxSubshellDepth = 1000
)

// enterCall increments depth, or reports false along with
// a fatal error if [maxCallDepth] is reached.
func (r *Runner) enterCall(name string, depth *int) bool {
	if limit := maxCallDepth; *depth >= limit || r.subshellLevel >= maxSubshellDepth {
		if *depth < limit {
			limit = maxSubshellDepth
		}
		r.exit.fatal(fmt.Errorf("%s: maximum nesting level exceeded (%d)", name, limit))
		return false
	}
	*depth++
	return true
}

func (r *Runner) exec(ctx context.Context, pos syntax.Pos, args []string) {
	r.exit.fromHandlerError(r.execHandler(r.handlerCtx(ctx, handlerKindExec, pos), args))
}

func (r *Runner) open(ctx context.Context, path string, flags int, mode os.FileMode, print bool) (io.ReadWriteCloser, error) {
	// The path of an active process substitution is opened by its own
	// handler; for example, the named pipes created by the default handler
	// can only be opened directly via [os.OpenFile].
	if open := r.procSubsts.lookup(path); open != nil {
		return open(ctx, flags)
	}
	if r.bgStarted != nil {
		if info, err := os.Stat(absPath(r.Dir, path)); err == nil && info.Mode()&fs.ModeNamedPipe != 0 {
			r.reportBgStart(0) // opening it may block
		}
	}

	if n, ok := devFD(path); ok {
		return r.openFD(n, path)
	}
	if r.bgStarted != nil && r.mayBlock(ctx, path) {
		r.reportBgStart(0)
	}

	if flags&os.O_CREATE != 0 {
		mode &^= r.umask // like bash, apply the shell's umask to created files
		defer r.createUmask(path)()
	}
	var f io.ReadWriteCloser
	var err error
	if r.openHandler != nil {
		f, err = r.openHandler(r.handlerCtx(ctx, handlerKindOpen, todoPos), path, flags, mode)
	} else {
		f, err = openFile(r.Dir, path, flags, mode)
	}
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
	if n, ok := devFD(name); ok {
		if fd, ok := r.getFD(n); !ok {
			return nil, &os.PathError{Op: "stat", Path: name, Err: syscall.EBADF}
		} else if f, ok := fd.w.(*os.File); ok {
			return f.Stat()
		}
	}
	path := absPath(r.Dir, name)
	return r.statHandler(r.handlerCtx(ctx, handlerKindStat, todoPos), path, true)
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
