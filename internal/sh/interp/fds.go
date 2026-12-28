// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp

import (
	"context"
	"errors"
	"fmt"
	"io"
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

	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// extraFD is what a file descriptor refers to, such as one numbered 3 or
// higher opened by a redirection like `3>file`, `exec {fd}<file` or `4>&1`.
// A file is both r and w, however it was opened: like for any program, it is
// up to the system whether reading from it or writing to it works.
type extraFD struct {
	r stdinFile // nil if it can't be read from
	w io.Writer // nil if it can't be written to

	// cloexec keeps programs from inheriting it, like a coprocess's pipe.
	cloexec bool
}

func (fd extraFD) open() bool { return fd.r != nil || fd.w != nil }

// firstVarFD is the lowest descriptor allocated for {var}>file, like bash.
const firstVarFD = 10

// maxFD bounds descriptor numbers, which programs receive as a dense list.
const maxFD = 1023

// closedFile is what a standard stream which was closed refers to. Reading and
// writing fail, and programs start without the descriptor.
var closedFile = newClosedFile()

// newClosedFile returns a file which was closed, but unlike any other one.
func newClosedFile() *os.File {
	f := os.NewFile(math.MaxInt32, "closed") // never in use
	f.Close()
	return f
}

// devNulls are the files for [devNull], once opened.
var devNulls [3]struct {
	once sync.Once
	file atomic.Pointer[os.File]
}

// devNull returns /dev/null opened with the given access mode, or nil if that
// fails. As it is the same each time, one file does for everyone, which must
// not be closed.
func devNull(mode int) *os.File {
	null := &devNulls[mode&(os.O_RDONLY|os.O_WRONLY|os.O_RDWR)]
	null.once.Do(func() {
		if f, err := os.OpenFile(os.DevNull, mode, 0); err == nil {
			null.file.Store(f)
		}
	})
	return null.file.Load()
}

// discards reports whether writing to w has no effect.
func discards(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && f != nil && (f == devNulls[os.O_WRONLY].file.Load() || f == devNulls[os.O_RDWR].file.Load())
}

// fileInput returns what a descriptor's writer reads from, if it is a file.
func fileInput(w io.Writer) stdinFile {
	if f, ok := w.(*os.File); ok && f != nil {
		return f
	}
	return nil
}

// getFD returns what an open descriptor refers to.
func (r *Runner) getFD(n int) (extraFD, bool) {
	var fd extraFD
	switch n {
	case 0:
		if r.stdin == nil {
			f := devNull(os.O_RDONLY) // like for programs
			return extraFD{r: f, w: f}, f != nil
		}
		fd.r = r.stdin
		fd.w, _ = any(r.stdin).(io.Writer)
	case 1:
		fd.r, fd.w = fileInput(r.stdout), r.stdout
	case 2:
		fd.r, fd.w = fileInput(r.stderr), r.stderr
	default:
		fd, ok := r.fds[n]
		fd.cloexec = false // only for the coprocess's own descriptor
		return fd, ok
	}
	f, _ := fd.w.(*os.File)
	return fd, f != closedFile
}

// setFD makes a descriptor refer to something else, or closes it.
func (r *Runner) setFD(n int, fd extraFD) {
	switch n {
	case 0:
		if fd.r == nil {
			fd.r = fileInput(fd.w)
		}
		if fd.r == nil {
			fd.r = closedFile
		}
		r.stdin = fd.r
		return
	case 1, 2:
		if fd.w == nil && fd.r != nil {
			fd.w, _ = any(fd.r).(io.Writer)
		}
		if fd.w == nil {
			fd.w = closedFile
		}
		if n == 1 {
			r.stdout = fd.w
		} else {
			r.stderr = fd.w
		}
		return
	}
	r.fds = maps.Clone(r.fds) // shared with subshells
	if !fd.open() {
		delete(r.fds, n)
		return
	}
	if r.fds == nil {
		r.fds = make(map[int]extraFD)
	}
	r.fds[n] = fd
}

// undoFD is what a descriptor referred to before a redirection.
type undoFD struct {
	n  int
	fd extraFD
}

// redirMark is the state before a statement's redirections.
type redirMark struct {
	undo  int // the length of [Runner.redirUndo]
	holds int // the length of [Runner.holds]
	sole  *inputBuffer
	own   stdinFile
	hdoc  bool
}

func (r *Runner) markRedirs() redirMark {
	r.keepRedirs = false // in case exec was run without any
	return redirMark{undo: len(r.redirUndo), holds: len(r.holds), sole: r.soleInput, own: r.ownStdin, hdoc: r.hdocInput}
}

// redirFDTo is [Runner.setFD] for a redirection, until [Runner.undoRedirs].
func (r *Runner) redirFDTo(n int, fd extraFD) {
	u := undoFD{n: n}
	switch n {
	case 0:
		u.fd.r = r.stdin
	case 1:
		u.fd.w = r.stdout
	case 2:
		u.fd.w = r.stderr
	default:
		u.fd = r.fds[n]
	}
	r.redirUndo = append(r.redirUndo, u)
	r.setFD(n, fd)
}

// undoRedirs undoes a statement's redirections. Like in Bash, this only
// affects the descriptors which they are for: others which the statement's
// commands changed using exec stay that way.
func (r *Runner) undoRedirs(m redirMark) {
	if r.keepRedirs {
		// The exec builtin made them apply to the shell itself.
		r.keepRedirs = false
		r.redirUndo = r.redirUndo[:m.undo]
		r.closeCoprocFDs()
		return
	}
	if len(r.holds) > m.holds {
		r.flushOutput() // before closing the file which it may be for
	}
	for len(r.redirUndo) > m.undo {
		u := r.redirUndo[len(r.redirUndo)-1]
		r.redirUndo[len(r.redirUndo)-1] = undoFD{}
		r.redirUndo = r.redirUndo[:len(r.redirUndo)-1]
		switch u.n {
		case 0:
			r.stdin = u.fd.r
		case 1:
			r.stdout = u.fd.w
		case 2:
			r.stderr = u.fd.w
		default:
			r.setFD(u.n, u.fd)
		}
	}
	r.soleInput, r.ownStdin, r.hdocInput = m.sole, m.own, m.hdoc
}

// usesFile reports whether any descriptor refers to a file, now or once the
// redirections in effect are undone.
func (r *Runner) usesFile(file any) bool {
	if !reflect.ValueOf(file).Comparable() {
		return true // comparing it could panic
	}
	if file == any(r.stdin) || file == any(r.stdout) || file == any(r.stderr) {
		return true
	}
	for _, fd := range r.fds {
		if file == any(fd.r) || file == any(fd.w) {
			return true
		}
	}
	for _, u := range r.redirUndo {
		if file == any(u.fd.r) || file == any(u.fd.w) {
			return true
		}
	}
	return false
}

// pipe is [os.Pipe], and osOpenFile [os.OpenFile], via [retryOpen].
func pipe() (r, w *os.File, err error) {
	err = retryOpen(func() (err error) {
		r, w, err = os.Pipe()
		return err
	})
	return r, w, err
}

func osOpenFile(path string, flag int, perm os.FileMode) (f *os.File, err error) {
	err = retryOpen(func() (err error) {
		f, err = os.OpenFile(path, flag, perm)
		return err
	})
	return f, err
}

func readDir(path string) (entries []os.DirEntry, err error) {
	err = retryOpen(func() (err error) {
		entries, err = os.ReadDir(path)
		return err
	})
	return entries, err
}

// holdFD makes a file one of the descriptors which programs inherit, with the
// number it has in this process, until the current statement is done.
func (r *Runner) holdFD(f *os.File, write bool) {
	h := r.hold(f, f)
	h.fd = int(f.Fd())
	if write {
		r.setFD(h.fd, extraFD{w: f})
	} else {
		r.setFD(h.fd, extraFD{r: f})
	}
}

// redirFD resolves the descriptor a redirection applies to: its number,
// the default for its operator, or an unused one for {var}.
func (r *Runner) redirFD(rd *syntax.Redirect) (int, error) {
	if rd.N == nil {
		return defaultFD(rd.Op), nil
	}
	val := rd.N.Value
	if name, ok := redirVar(rd); ok {
		if rd.Op == syntax.DplOut || rd.Op == syntax.DplIn {
			if arg := r.literal(rd.Word); arg == "-" {
				// {var}>&- closes the descriptor the variable holds.
				val := r.envGet(name)
				if base, sub, ok := cutElemSubscript(name); ok {
					val, _ = r.lookupElem(base, sub)
				}
				n, err := strconv.Atoi(val)
				if err != nil {
					return 0, fmt.Errorf("%s: ambiguous redirect", val)
				}
				return n, nil
			}
		}
		n := firstVarFD
		for ; n < maxFD; n++ {
			if _, used := r.fds[n]; !used {
				break
			}
		}
		return n, nil
	}
	n, err := strconv.Atoi(val)
	if err != nil || n < 0 || n > maxFD {
		return 0, fmt.Errorf("%s: Bad file descriptor", val)
	}
	return n, nil
}

// defaultFD is the descriptor for an operator without any before it.
func defaultFD(op syntax.RedirOperator) int {
	switch op {
	case syntax.RdrIn, syntax.DplIn, syntax.RdrInOut, syntax.WordHdoc, syntax.Hdoc, syntax.DashHdoc:
		return 0
	}
	return 1
}

// redirVar returns the variable of a redirection like {var}>file.
func redirVar(rd *syntax.Redirect) (string, bool) {
	if rd.N == nil {
		return "", false
	}
	name, ok := strings.CutPrefix(rd.N.Value, "{")
	return strings.TrimSuffix(name, "}"), ok
}

// dupFD implements N>&M and N<&M using set: N becomes a copy of M, or is
// closed if M is "-". Like bash, M may also be followed by "-" to move it.
// It reports false if arg is no descriptor at all.
func (r *Runner) dupFD(n int, arg string, set func(int, extraFD)) (bool, error) {
	if arg == "-" {
		set(n, extraFD{})
		return true, nil
	}
	num, move := strings.CutSuffix(arg, "-")
	if num == "" || strings.Trim(num, "0123456789") != "" {
		return false, nil
	}
	m, err := strconv.Atoi(num)
	fd, ok := r.getFD(m)
	if err != nil || !ok {
		return true, fmt.Errorf("%s: Bad file descriptor", num)
	}
	set(n, fd)
	if move && m != n {
		r.redirFDTo(m, extraFD{})
	}
	return true, nil
}

// devFD returns the descriptor which a path like /dev/stdin or /dev/fd/3
// stands for. The process itself doesn't have the shell's descriptors, so the
// shell has to know about these.
func devFD(path string) (int, bool) {
	name, ok := strings.CutPrefix(path, "/dev/")
	if !ok {
		return 0, false
	}
	switch name {
	case "stdin":
		return 0, true
	case "stdout":
		return 1, true
	case "stderr":
		return 2, true
	}
	if name, ok = strings.CutPrefix(name, "fd/"); !ok || name == "" || strings.Trim(name, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.Atoi(name)
	return n, err == nil
}

// fdReader reads from a descriptor, for a path like /dev/stdin.
type fdReader struct {
	r  *Runner
	n  int
	fd extraFD
}

// openFD opens the descriptor n by its path. Closing it does nothing.
func (r *Runner) openFD(n int, path string) (io.ReadWriteCloser, error) {
	fd, ok := r.getFD(n)
	if !ok {
		return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EBADF}
	}
	return fdReader{r, n, fd}, nil
}

func (f fdReader) Read(p []byte) (int, error) {
	if f.n == 0 {
		if in := f.r.input(); !in.empty() || in.mode == inputMemory {
			buf, err := in.peek()
			n := copy(p, buf)
			in.pos += n
			return n, err
		}
	}
	if f.fd.r == nil {
		return 0, syscall.EBADF
	}
	return f.fd.r.Read(p)
}

func (f fdReader) Write(p []byte) (int, error) {
	if f.fd.w == nil {
		return 0, syscall.EBADF
	}
	return f.fd.w.Write(p)
}

func (fdReader) Close() error { return nil }

// ErrText describes an error like bash does: "No such file or directory".
func ErrText(err error) string {
	errno, ok := errors.AsType[syscall.Errno](err)
	switch {
	case errors.Is(err, os.ErrClosed):
		errno = syscall.EBADF
	case !ok:
		return err.Error()
	}
	s := errno.Error()
	return strings.ToUpper(s[:1]) + s[1:]
}

// extraFiles returns the files to give a program as descriptors 3 and up:
// files[i] becomes descriptor 3+i. Writers which aren't files are fed
// through pipes: started closes the program's ends once it started, and
// done waits for the copies once it exited.
func (r *Runner) extraFiles() (files []*os.File, started, done func(), err error) {
	var toClose []*os.File
	var copiers sync.WaitGroup
	started = func() {
		for _, f := range toClose {
			f.Close()
		}
		toClose = nil
	}
	done = copiers.Wait
	for _, n := range slices.Sorted(maps.Keys(r.fds)) {
		fd := r.fds[n]
		if fd.cloexec {
			continue
		}
		var f *os.File
		switch {
		case fd.r != nil:
			f = fd.r
		default:
			pr, pw, err := pipe()
			if err != nil {
				started()
				return nil, nil, nil, err
			}
			toClose = append(toClose, pw)
			w := fd.w
			copiers.Go(func() {
				io.Copy(w, pr)
				pr.Close()
			})
			f = pw
		}
		for len(files) < n-3 {
			files = append(files, nil)
		}
		files = append(files, f)
	}
	return files, started, done, nil
}

// coproc starts a coprocess like bash: the command runs in the background
// with its stdin and stdout connected to pipes, whose other ends the shell
// gets as descriptors NAME[1] and NAME[0]; NAME_PID is its process ID.
// NAME defaults to COPROC.
func (r *Runner) coproc(ctx context.Context, cc *syntax.CoprocClause) {
	name := "COPROC"
	if cc.Name != nil {
		name = r.literal(cc.Name)
	}
	if !syntax.ValidName(name) {
		r.errf("coproc: `%s': not a valid identifier\n", name)
		r.exit.code = 1
		return
	}
	inR, inW, err := pipe()
	if err != nil {
		r.errf("coproc: %v\n", err)
		r.exit.code = 1
		return
	}
	outR, outW, err := pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		r.errf("coproc: %v\n", err)
		r.exit.code = 1
		return
	}
	// The job holds its ends until it is done, so that the shell reads
	// EOF from it then.
	oldIn, oldOut, n := r.stdin, r.stdout, len(r.holds)
	r.stdin, r.stdout = inR, outW
	r.hold(inR, inR)
	r.hold(outW, outW)
	st := *cc.Stmt
	st.Background = true
	r.stmt(ctx, &st)
	r.releaseHolds(n)
	r.stdin, r.stdout = oldIn, oldOut

	// Like bash, the descriptors are taken from 63 down.
	var fds []int
	for fd := 63; fd >= firstVarFD && len(fds) < 2; fd-- {
		if _, used := r.fds[fd]; !used {
			fds = append(fds, fd)
		}
	}
	if len(fds) < 2 {
		outR.Close()
		inW.Close()
		r.errf("coproc: no free file descriptors\n")
		r.exit.code = 1
		return
	}
	r.setFD(fds[0], extraFD{r: outR, w: outR, cloexec: true})
	r.setFD(fds[1], extraFD{r: inW, w: inW, cloexec: true})
	if r.coprocFiles == nil {
		r.coprocFiles = make(map[int]*os.File)
	}
	r.coprocFiles[fds[0]], r.coprocFiles[fds[1]] = outR, inW
	r.setVar(name, expand.Variable{Set: true, Kind: expand.Indexed,
		List: []string{strconv.Itoa(fds[0]), strconv.Itoa(fds[1])}})
	r.setVarString(name+"_PID", r.lookupVar("!").String())
}

// closeCoprocFDs closes the coprocess pipe ends which exec closed or
// replaced, so that e.g. the coprocess reads EOF.
func (r *Runner) closeCoprocFDs() {
	for fd, f := range r.coprocFiles {
		if !r.usesFile(f) { // it may have been moved
			f.Close()
			delete(r.coprocFiles, fd)
		}
	}
}
