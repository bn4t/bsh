package interp

import (
	"os"
	"runtime"
	"slices"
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
	// inputSole reads ahead, as nothing else will ever read from the file.
	inputSole
)

// inputBuffer holds what was read ahead from a file but not used yet.
type inputBuffer struct {
	file     stdinFile
	mode     inputMode
	buf      []byte
	pos, end int // the unused part of buf
	size     int // how much to read at once
}

const (
	// minReadAhead is longer than most lines, but not so long that copying
	// it takes longer than the system call.
	minReadAhead = 1 << 10
	maxReadAhead = 1 << 15
)

func newSoleInput(f stdinFile) *inputBuffer {
	return &inputBuffer{file: f, mode: inputSole, size: maxReadAhead}
}

// input returns the buffer to read from the standard input with.
func (r *Runner) input() *inputBuffer {
	if in := r.soleInput; in != nil && in.file == r.stdin {
		return in
	}
	in := &r.fileInput
	if in.file != r.stdin {
		in.file, in.mode, in.size = r.stdin, inputModeOf(r.stdin), minReadAhead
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
	if in.mode == inputBytes {
		size = 1
	}
	if len(in.buf) < size {
		in.buf = make([]byte, max(size, minReadAhead))
	}
	n, err := in.file.Read(in.buf[:size])
	in.pos, in.end = 0, n
	return in.buf[:n], err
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
	file  *os.File // the last file written to
	limit int      // the most to write to it at once, or 0 to not buffer at all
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
	limit := 1 << 12
	switch w := r.stdout.(type) {
	case *os.File:
		if w != r.output.file {
			r.output.file, r.output.limit = w, outputLimit(w)
		}
		limit = r.output.limit
	case *cmdSubstWriter:
	default:
		limit = 0
	}
	if len(r.output.buf)+len(p) > limit {
		r.flushOutput()
		if len(p) >= limit {
			_, err := r.stdout.Write(p)
			r.checkPipe(err)
			r.interpret = r.interpret || err != nil
			return
		}
	}
	r.output.buf = append(r.output.buf, p...)
}

// flushOutput writes any output held back.
func (r *Runner) flushOutput() {
	if len(r.output.buf) == 0 {
		return
	}
	_, err := r.stdout.Write(r.output.buf)
	r.output.buf, r.output.due = r.output.buf[:0], time.Time{}
	r.checkPipe(err)
	r.interpret = r.interpret || err != nil // the interpreter knows what to do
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
	if in := &r.fileInput; !in.empty() {
		in.giveBack()
	}
}

// pipeRedir reports whether the only redirection is for the standard input to
// come from a pipe that the redirection itself creates.
func pipeRedir(redirs []*syntax.Redirect) bool {
	if len(redirs) != 1 || redirs[0].N != nil {
		return false
	}
	switch rd := redirs[0]; rd.Op {
	case syntax.WordHdoc, syntax.Hdoc, syntax.DashHdoc:
		return true
	case syntax.RdrIn:
		if len(rd.Word.Parts) == 1 {
			ps, ok := rd.Word.Parts[0].(*syntax.ProcSubst)
			return ok && ps.Op == syntax.CmdIn
		}
	}
	return false
}

// readOnlyBuiltins are those which don't use the standard input at all, nor
// run any other commands, along with read.
var readOnlyBuiltins = []string{
	":", "true", "false", "echo", "printf", "read", "test", "[",
	"break", "continue", "return", "exit", "shift", "local", "unset", "set",
}

// onlyReads reports whether a command only uses its standard input by running
// the read builtin, so that it can read ahead.
func (r *Runner) onlyReads(node syntax.Node) bool {
	if len(r.traps) > 0 || r.callHandler != nil || r.opts[optExpandAliases] && len(r.alias) > 0 {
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
	case "read":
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
			if strings.HasPrefix(lit, "-") && strings.ContainsAny(lit, "tu") {
				return false // a timeout, or another file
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
