package interp

import (
	"context"
	"io"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bn4t/bsh/internal/sh/syntax"
)

type inputMode uint8

const (
	// inputBytes reads a byte at a time, as anything after a line may be read
	// by others, such as a program run in a loop reading lines from a pipe.
	inputBytes inputMode = iota
	// inputFile reads ahead, but seeks back to what wasn't used.
	inputFile
	// inputTerminal reads a line at a time if the terminal returns no more
	// than that, and a byte at a time otherwise.
	inputTerminal
	// inputSole reads ahead, as nothing else will ever read from the file.
	inputSole
	// inputMemory has everything in the buffer, without any file.
	inputMemory
)

// inputBuffer holds what was read ahead from a file but not used yet.
type inputBuffer struct {
	file     stdinFile
	mode     inputMode
	buf      []byte
	pos, end int  // the unused part of buf
	size     int  // how much to read at once
	ready    int  // how many bytes can be read without waiting, if known
	regular  bool // whether reading never has to wait, in any mode
}

const (
	// minReadAhead is longer than most lines, but not so long that copying
	// it takes longer than the system call.
	minReadAhead = 1 << 10
	maxReadAhead = 1 << 15
)

// memFile stands for a here-document which is only in memory, as the standard
// input. Nothing uses it as a file; see [Runner.onlyReads].
var memFile = newClosedFile()

// newSoleInput returns a buffer for a file which nothing else reads from.
func newSoleInput(f stdinFile, regular bool) *inputBuffer {
	return &inputBuffer{file: f, mode: inputSole, size: 4 * minReadAhead, regular: regular}
}

// input returns the buffer to read from the standard input with.
func (r *Runner) input() *inputBuffer {
	if in := r.soleInput; in != nil && in.file == r.stdin {
		return in
	}
	in := &r.fileInput
	if in.file != r.stdin {
		if !in.empty() {
			in.giveBack()
		}
		in.file, in.mode, in.size, in.ready = r.stdin, inputModeOf(r.stdin), minReadAhead, 0
		in.regular = in.mode == inputFile
	}
	return in
}

func (in *inputBuffer) empty() bool { return in.pos == in.end }

// peek returns the bytes which are next, reading some if there are none.
// The caller must add as many as it used to in.pos.
func (in *inputBuffer) peek() ([]byte, error) {
	if in.pos < in.end {
		return in.buf[in.pos:in.end], nil
	}
	size := in.size
	switch in.mode {
	case inputBytes:
		size = 1
	case inputMemory:
		return nil, io.EOF
	}
	if len(in.buf) < size {
		in.buf = make([]byte, max(size, minReadAhead))
	}
	n, err := in.file.Read(in.buf[:size])
	in.pos, in.end = 0, n
	if in.mode == inputSole && n == size {
		in.size = min(2*size, maxReadAhead) // there is likely a lot more
	}
	if in.ready--; in.mode != inputBytes {
		in.ready = 0
	}
	return in.buf[:n], err
}

// await waits until reading more input up to delim won't block, or until ctx is
// done, whose error it returns then.
func (r *Runner) await(ctx context.Context, in *inputBuffer, delim int) error {
	if !in.empty() || in.ready > 0 || in.regular || in.mode == inputMemory {
		return nil
	}
	r.flushOutput()
	if in.mode == inputTerminal {
		in.size = 1
		if delim == '\n' && readsLines(in.file) {
			in.size = minReadAhead
		}
	}
	if ctx.Done() == nil {
		return nil
	}
	if err := waitInput(ctx, in.file); err != nil {
		return err
	}
	in.ready = 1
	if in.mode == inputBytes {
		in.ready = max(inputSize(in.file), 1)
	}
	return nil
}

// consume marks the next n bytes as used. The rest of a regular file is given
// back, but only once anything else could tell if it is a file which the
// shell opened itself, and which no background job uses at the same time.
func (r *Runner) consume(in *inputBuffer, n int) error {
	in.pos += n
	if in.mode != inputFile {
		return nil
	}
	if r.inCode && in.file == r.ownStdin && len(r.bgProcs) == 0 {
		if in.empty() {
			in.size = min(2*in.size, maxReadAhead)
		}
		return nil
	}
	return in.giveBack()
}

func (in *inputBuffer) giveBack() error {
	n := in.end - in.pos
	in.pos, in.end = 0, 0
	if n == 0 {
		return nil
	}
	in.size = minReadAhead
	return seekBack(in.file, n)
}

// outputBuffer collects what builtins like echo write to the standard output
// while running compiled code, rather than using a system call for each.
//
// This can't be told apart from the shell being a bit slower, or having been
// killed a bit earlier: the output is written before anything else that has
// effects outside of the shell's own variables, before waiting for anything,
// and within about a millisecond.
type outputBuffer struct {
	w     io.Writer // what buf is for: an [*os.File] or a [*cmdSubstWriter]
	limit int       // the most to write to it at once, or 0 to not buffer at all
	buf   []byte
	due   time.Time // when to write buf at the latest, if set
}

// outputDelay is how long output is held back for.
const outputDelay = time.Millisecond

// outputLimit returns how much to write to a file at once.
func outputLimit(f *os.File) int {
	info, err := f.Stat()
	switch {
	case err != nil:
		return 0
	case info.Mode().IsRegular():
		return 1 << 14
	case info.Mode()&(os.ModeNamedPipe|os.ModeSocket) != 0:
		// Others may write to a pipe at the same time, which doesn't
		// break up any lines as long as each write is atomic.
		if runtime.GOOS == "linux" {
			return 4096
		}
		return 512
	}
	return 0 // such as a terminal
}

// writeOutput writes to the standard output from compiled code.
func (r *Runner) writeOutput(p []byte) {
	if r.pending.redirs != nil {
		n := len(r.holds)
		if !r.applyPending() {
			return
		} else if len(r.holds) > n {
			// This may go to a file which is only for this command.
			r.writeNow(p)
			return
		}
	}
	switch w := r.stdout.(type) {
	case *os.File:
		if discards(w) {
			return
		}
		if r.output.w != io.Writer(w) {
			r.flushOutput()
			r.output.w, r.output.limit = w, 0
			// Don't hold back the first, so that echo itself fails if
			// writing to the file does.
			if r.writeNow(p) {
				r.output.limit = outputLimit(w)
			}
			return
		}
	case *cmdSubstWriter:
		if r.output.w != io.Writer(w) {
			r.flushOutput()
			r.output.w, r.output.limit = w, 1<<12
		}
	default:
		r.writeNow(p)
		return
	}
	if len(r.output.buf)+len(p) > r.output.limit {
		r.flushOutput()
		if len(p) >= r.output.limit {
			r.writeNow(p)
			return
		}
	}
	r.output.buf = append(r.output.buf, p...)
}

// writeNow is [Runner.writeOutput] without holding the output back.
// It reports whether that worked.
func (r *Runner) writeNow(p []byte) bool {
	if discards(r.stdout) {
		return true
	}
	r.flushOutput()
	_, err := r.stdout.Write(p)
	r.checkPipe(err)
	r.interpret = r.interpret || err != nil // the interpreter knows what to do
	return err == nil
}

// flushOutput writes any output held back.
func (r *Runner) flushOutput() {
	if len(r.output.buf) == 0 {
		return
	}
	_, err := r.output.w.Write(r.output.buf)
	r.output.buf, r.output.due = r.output.buf[:0], time.Time{}
	if err != nil {
		r.output.limit = 0 // so that the next command fails, rather than a later one
		r.checkPipe(err)
		r.checkOutput("echo", 1)
		r.interpret = true
	}
}

// flushDue is like [Runner.flushOutput], once the output was held back for
// long enough. It is called regularly.
func (r *Runner) flushDue() {
	if len(r.output.buf) == 0 {
		return
	}
	now := time.Now()
	if r.output.due.IsZero() {
		r.output.due = now.Add(outputDelay)
	} else if now.After(r.output.due) {
		r.flushOutput()
	}
}

// syncIO makes the shell's files look like they would without any buffers.
func (r *Runner) syncIO() {
	r.flushOutput()
	in := &r.fileInput
	in.ready = 0
	if !in.empty() {
		in.giveBack()
	}
}

// soleRedir returns the index of the redirection of the standard input if it
// is the only one, so that nothing but the command it is for can read from it.
// If there is none, it returns -1.
func soleRedir(redirs []*syntax.Redirect) int {
	sole := -1
	for i, rd := range redirs {
		n := defaultFD(rd.Op)
		if rd.N != nil {
			var err error
			if n, err = strconv.Atoi(rd.N.Value); err != nil {
				return -1
			}
		}
		switch rd.Op {
		case syntax.DplIn, syntax.DplOut:
			// Such as 3<&0, which the command may then use.
			if lit := rd.Word.Lit(); n == 0 || lit != "1" && lit != "2" && lit != "-" {
				return -1
			}
		}
		if n == 0 {
			if sole >= 0 || rd.Op == syntax.RdrInOut {
				return -1
			}
			sole = i
		}
	}
	return sole
}

// soleFile returns the buffer to read ahead with from a file which a
// redirection opened, if nothing else reads from it: a process substitution, or
// a file of which others have their own position.
func soleFile(rd *syntax.Redirect, f stdinFile) *inputBuffer {
	if inputModeOf(f) == inputFile {
		return newSoleInput(f, true)
	}
	if len(rd.Word.Parts) == 1 {
		if ps, ok := rd.Word.Parts[0].(*syntax.ProcSubst); ok && ps.Op == syntax.CmdIn {
			return newSoleInput(f, false)
		}
	}
	return nil
}

// readOnlyBuiltins are those which don't use the standard input at all, nor
// run any other commands, along with read.
var readOnlyBuiltins = []string{
	":", "true", "false", "echo", "printf", "read", "mapfile", "readarray", "test", "[",
	"break", "continue", "return", "exit", "shift", "local", "unset", "set",
	"cd", "pwd", "let", "getopts", "type", "hash", "umask", "ulimit", "times", "kill",
}

// onlyReads reports whether a command only uses its standard input by running
// the read or mapfile builtin, so that it can read ahead.
func (r *Runner) onlyReads(node syntax.Node) bool {
	if r.callHandler != nil {
		return false // it may run another command instead
	}
	if cm, ok := node.(*syntax.CallExpr); ok {
		// Its arguments are expanded before its redirections.
		reads := false
		return len(cm.Args) > 0 &&
			r.callOnlyReads(cm, true, &reads, func(*syntax.Stmt, string) bool { return false }) && reads
	}
	if len(r.traps) > 0 {
		return false
	}
	var funcs []string // which were already checked
	reads := false
	var check func(node syntax.Node, shared bool) bool
	// shared is unset within subshells, which don't share the buffer.
	check = func(node syntax.Node, shared bool) bool {
		ok := true
		syntax.Walk(node, func(node syntax.Node) bool {
			if !ok {
				return false
			}
			switch node := node.(type) {
			case *syntax.Stmt:
				if node.Background || node.Coprocess || node.Disown {
					ok = false
				}
			case *syntax.Redirect:
				switch node.Op {
				case syntax.DplIn, syntax.DplOut:
					// Such as 3<&0, which another command may then use.
					if lit := node.Word.Lit(); lit != "1" && lit != "2" && lit != "-" {
						ok = false
					}
				case syntax.RdrIn, syntax.RdrInOut:
					// A subshell can't use the buffer for /dev/stdin.
					if !shared && node.Word.Lit() == "" {
						ok = false
					}
				}
			case *syntax.Lit:
				if _, isFD := devFD(node.Value); isFD {
					ok = false
				}
			case *syntax.CallExpr:
				ok = ok && r.callOnlyReads(node, shared, &reads, func(body *syntax.Stmt, name string) bool {
					if slices.Contains(funcs, name) {
						return shared // it may have been checked as if shared
					}
					funcs = append(funcs, name)
					return check(body, shared)
				})
			case *syntax.Subshell:
				for _, st := range node.Stmts {
					ok = ok && check(st, false)
				}
				return false
			case *syntax.CmdSubst:
				if len(node.Stmts) == 1 && catShortcutArg(node.Stmts[0]) != nil {
					return true // reads the file itself
				}
				for _, st := range node.Stmts {
					ok = ok && check(st, false)
				}
				return false
			case *syntax.BinaryCmd:
				if node.Op == syntax.Pipe || node.Op == syntax.PipeAll {
					ok = ok && check(node.X, false) && check(node.Y, false)
					return false
				}
			case *syntax.ProcSubst, *syntax.CoprocClause, *syntax.FuncDecl:
				ok = false
			case *syntax.ForClause:
				if node.Select {
					ok = false
				}
			case nil:
				return true
			}
			return ok
		})
		return ok
	}
	return node != nil && check(node, true) && reads
}

// callOnlyReads implements [Runner.onlyReads] for a simple command.
func (r *Runner) callOnlyReads(cm *syntax.CallExpr, shared bool, reads *bool, function func(*syntax.Stmt, string) bool) bool {
	if len(cm.Args) == 0 {
		return true
	}
	name := cm.Args[0].Lit()
	if body := r.Funcs[name]; body != nil {
		return function(body, name)
	}
	if !slices.Contains(readOnlyBuiltins, name) || r.customBuiltins[name] != nil || r.disabledBuiltins[name] {
		return false
	}
	switch name {
	case "read", "mapfile", "readarray":
		if !shared {
			return false
		}
		*reads = true
		for _, arg := range cm.Args[1:] {
			lit := arg.Lit()
			if len(arg.Parts) == 1 {
				if sq, ok := arg.Parts[0].(*syntax.SglQuoted); ok && !sq.Dollar && !strings.HasPrefix(sq.Value, "-") {
					continue // such as the delimiter in -d ''
				}
			}
			if lit == "" {
				return false // may turn out to be a flag
			}
			if strings.HasPrefix(lit, "-") && (strings.ContainsAny(lit, "uC") || name == "read" && strings.Contains(lit, "t")) {
				return false // another file, a command, or a timeout
			}
		}
	case "set", "unset":
		for _, arg := range cm.Args[1:] {
			if arg.Lit() == "" {
				return false
			}
		}
	}
	return true
}
