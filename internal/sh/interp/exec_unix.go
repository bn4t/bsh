// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

//go:build unix

package interp

import (
	"context"
	"errors"
	"io"
	"math/bits"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bn4t/bsh/internal/sh/internal/rlimit"
	"github.com/bn4t/bsh/internal/sh/syntax"
	"github.com/bn4t/bsh/internal/term"
)

// procAttr is what [startProcess] needs to know other than the command.
type procAttr struct {
	dir     string   // the current directory if empty
	dirFile *os.File // the directory to use instead of dir, if set
	env     []string
	files   []*os.File // the program's descriptors, where nil is a closed one

	// defaults are signals which the shell's process ignores, but which get
	// their default action in the program; see [sigBit].
	defaults uint64

	// pgid is the process group to join, 0 to start a new one, or -1 to
	// stay in the shell's.
	pgid int
	// foreground, if set, gives the terminal to the new process group. It is
	// called before the program runs.
	foreground func(pgid int)
}

// forkProcess is [startProcess] with package os.
func forkProcess(path string, args []string, attr *procAttr) (*os.Process, error) {
	pa := &os.ProcAttr{Dir: attr.dir, Env: attr.env, Files: attr.files}
	if attr.dirFile != nil {
		pa.Dir = "/dev/fd/" + strconv.Itoa(int(attr.dirFile.Fd()))
	}
	if attr.pgid >= 0 {
		pa.Sys = &syscall.SysProcAttr{Setpgid: true, Pgid: attr.pgid}
	}
	foreground := attr.foreground
	if foreground != nil {
		for i, f := range attr.files {
			if f != nil && term.IsTerminal(int(f.Fd())) {
				// The program does it itself between fork and exec.
				pa.Sys.Foreground, pa.Sys.Ctty = true, i
				foreground = nil
				break
			}
		}
	}
	p, err := os.StartProcess(path, args, pa)
	if err != nil {
		return nil, err
	}
	if foreground != nil {
		// No standard stream is the terminal, but the program may still
		// open /dev/tty.
		foreground(p.Pid)
	}
	return p, nil
}

// startProgram starts a program with [startProcess], as this shell's child.
func (r *Runner) startProgram(path string, args []string, attr *procAttr) (*os.Process, error) {
	attr.defaults = processIgnores.Load() &^ r.ignores
	attrs := inheritedAttrs{umask: r.umask, ignores: r.ignores &^ processIgnores.Load(), limits: r.limits}
	startProcess := startProcess
	if r.limits.startNofile() && (!inheritsNofile || !fewFilesOpen()) {
		// Package os sets this limit in the program only.
		startProcess, attrs.limits = forkProcess, r.limits.replace(syscall.RLIMIT_NOFILE, nil)
	}
	inherited.enter(attrs)
	defer inherited.leave()
	p, err := startProcess(path, args, attr)
	if attr.dir != "" && errors.Is(err, syscall.ENOENT) && errors.Is(syscall.Access(attr.dir, 0), syscall.ENOENT) {
		// The current directory was removed, which doesn't keep other shells
		// from running programs in it. Use another such directory.
		if attr.dirFile, err = removedDir(); err == nil {
			defer attr.dirFile.Close()
			p, err = startProcess(path, args, attr)
		}
	}
	return p, err
}

// fewFilesOpen reports whether other subshells can go on to open files while
// the process has the limit which it was started with.
func fewFilesOpen() bool {
	// The lowest descriptor which is free tells how many are in use.
	fd, _, errno := syscall.Syscall(syscall.SYS_FCNTL, 0, syscall.F_DUPFD_CLOEXEC, 0)
	if errno != 0 {
		return errno == syscall.EBADF // there is no standard input
	}
	syscall.Close(int(fd))
	return uint64(fd) < rlimit.Nofile/2
}

// retryOpen calls open, and does so again if it failed due to the limit on open
// files while the process had that of its programs.
func retryOpen(open func() error) error {
	err := open()
	for i := 0; i < 100 && errors.Is(err, syscall.EMFILE) && inherited.waitLimits(); i++ {
		err = open()
	}
	return err
}

// removedDir opens a directory which no longer exists.
func removedDir() (*os.File, error) {
	dir, err := os.MkdirTemp("", "bsh-")
	if err != nil {
		return nil, err
	}
	defer os.Remove(dir)
	return os.Open(dir)
}

// inherited is held while programs are started, for the attributes of the
// process that they inherit and which each shell in this process has its own
// of. The process only has them for that time.
var inherited = newProcessAttrs()

type processAttrs struct {
	mu       sync.Mutex
	idle     sync.Cond
	starting int // programs being started, all with the same attributes
	attrs    inheritedAttrs

	// To restore the process's own.
	umask      int
	limits     shellLimits // those which were changed
	sigactions []savedSigaction

	limited bool           // whether any programs got other limits
	over    chan os.Signal // see setLimits
}

type inheritedAttrs struct {
	umask   os.FileMode
	ignores uint64 // signals to ignore; see [sigBit]
	limits  *shellLimits
}

type savedSigaction struct {
	sig    syscall.Signal
	action sigaction
}

func newProcessAttrs() *processAttrs {
	a := &processAttrs{over: make(chan os.Signal, 1)}
	a.idle.L = &a.mu
	return a
}

func (a *processAttrs) enter(attrs inheritedAttrs) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for a.starting > 0 && a.attrs != attrs {
		a.idle.Wait()
	}
	if a.starting++; a.starting > 1 {
		return
	}
	a.attrs = attrs
	a.umask = syscall.Umask(int(attrs.umask))
	if attrs.limits != nil {
		a.setLimits(*attrs.limits)
	}
	for set := attrs.ignores; set != 0; set &= set - 1 {
		saved := savedSigaction{sig: syscall.Signal(bits.TrailingZeros64(set))}
		if setSigaction(saved.sig, &sigaction{handler: sigIgn}, &saved.action) {
			a.sigactions = append(a.sigactions, saved)
		}
	}
}

// setLimits gives the process the limits of a shell, other than the hard ones,
// which it couldn't raise again.
func (a *processAttrs) setLimits(limits shellLimits) {
	for _, l := range limits {
		old := shellLimit{resource: l.resource}
		if syscall.Getrlimit(l.resource, &old.Rlimit) != nil {
			continue
		}
		// The process may be over its limit already. Go ends it for the
		// signals about that unless they are handled.
		switch l.resource {
		case syscall.RLIMIT_CPU:
			a.catch(syscall.SIGXCPU)
		case syscall.RLIMIT_FSIZE:
			a.catch(syscall.SIGXFSZ)
		}
		if setrlimit(l.resource, &syscall.Rlimit{Cur: min(l.Cur, old.Max), Max: old.Max}) == nil {
			a.limits = append(a.limits, old)
			a.limited = true
		}
	}
}

func (a *processAttrs) catch(sig syscall.Signal) {
	if processIgnores.Load()&sigBit(sig) == 0 {
		signal.Notify(a.over, sig)
	}
}

// exclusive calls a function while no program is being started.
func (a *processAttrs) exclusive(f func() error) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	for a.starting > 0 {
		a.idle.Wait()
	}
	return f()
}

// The handlers which stand for a signal's default action, and to ignore it.
const (
	sigDfl = 0
	sigIgn = 1
)

// waitLimits waits until the process has its own limits, and reports whether it
// may not have had them before.
func (a *processAttrs) waitLimits() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for a.starting > 0 && len(a.limits) > 0 {
		a.idle.Wait()
	}
	return a.limited
}

func (a *processAttrs) leave() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.starting--; a.starting > 0 {
		return
	}
	if a.umask != int(a.attrs.umask) {
		syscall.Umask(a.umask)
	}
	if len(a.limits) > 0 {
		for _, l := range a.limits {
			_ = setrlimit(l.resource, &l.Rlimit)
		}
		a.limits = a.limits[:0]
		signal.Stop(a.over)
	}
	for _, saved := range a.sigactions {
		setSigaction(saved.sig, &saved.action, nil)
	}
	a.sigactions = a.sigactions[:0]
	a.idle.Broadcast()
}

// umaskSet is set once any shell has a umask of its own.
var umaskSet atomic.Bool

// createUmask is called before creating the file at path, and returns what to
// call afterwards. The shell applies its umask itself, but the process's may
// be a stricter one, also while a program is started by another subshell.
func (r *Runner) createUmask(path string) (done func()) {
	// A file which exists needs no umask, and opening it may block forever.
	if !umaskSet.Load() || syscall.Access(absPath(r.Dir, path), 0) == nil {
		return func() {}
	}
	inherited.enter(inheritedAttrs{umask: r.umask})
	return inherited.leave
}

// runProgram runs a program and waits for it.
func runProgram(ctx context.Context, hc HandlerContext, killTimeout time.Duration, cmd program) error {
	r := hc.runner
	var std stdio
	defer std.started() // in case it didn't
	err := std.open(hc.Stdin, hc.Stdout, hc.Stderr)
	if err != nil {
		return startError{err}
	}
	extra, extraStarted, extraDone, err := r.extraFiles()
	if err != nil {
		return startError{err}
	}
	defer extraDone()
	defer extraStarted()

	attr := &procAttr{dir: hc.Dir, env: cmd.env, files: append(std.files, extra...), pgid: -1}
	if attr.dir == r.processDir {
		attr.dir = ""
	}
	if cmd.replace && len(std.theirs) == 0 {
		r.replaceProcess(cmd, attr) // only returns if it can't
	}
	var proc process
	start := func() error {
		p, err := r.startProgram(cmd.path, cmd.args, attr)
		proc = plainProcess{p}
		return err
	}
	if g := jobGroupFrom(ctx); g != nil && r.jc != nil {
		start = func() error {
			p, err := g.start(r, cmd.path, cmd.args, attr)
			proc = jobProcess{p, g}
			return err
		}
	}
	err = start()
	// A concurrently forked process may briefly hold a write file descriptor
	// for the file inherited before its exec, making our exec fail with
	// ETXTBSY; see https://go.dev/issue/22315. The window is short-lived, so
	// retry with backoff. Like bash, do so for longer if there are too many
	// processes, as some of them may end.
	for delay := time.Millisecond; ctx.Err() == nil; delay *= 2 {
		if !(errors.Is(err, syscall.ETXTBSY) && delay < 300*time.Millisecond || errors.Is(err, syscall.EAGAIN) && delay < 3*time.Second) {
			break
		}
		select {
		case <-time.After(delay):
		case <-ctx.Done():
		}
		err = start()
	}
	std.started()
	extraStarted()
	if err != nil {
		return startError{err}
	}
	r.reportBgStart(proc.id())
	r.execStarted()

	var ws syscall.WaitStatus
	stopped := false
	wait := func() syscall.Signal {
		ws, stopped = proc.wait(ctx, killTimeout)
		if ctx.Err() != nil || !ws.Signaled() {
			return 0
		}
		return ws.Signal()
	}
	if jobGroupFrom(ctx) != nil {
		wait()
	} else {
		r.waitForeground(wait)
	}
	if stopped {
		// Leave the copies running: the stopped job may be continued.
		return ExitStatus(stopStatus)
	}
	std.wait(ctx, killTimeout)
	if err := ctx.Err(); err != nil && jobGroupFrom(ctx) == nil && (ws == 0 || ws.Signaled()) {
		return err // it was most likely us who ended it
	}
	if code := waitStatusCode(ws); code != 0 {
		return ExitStatus(code)
	}
	return nil
}

// process is a running program.
type process interface {
	id() int
	// wait waits for the program to exit, or for its job to be stopped. Once
	// the context is cancelled, it interrupts the program, and kills it
	// after the timeout.
	wait(ctx context.Context, killTimeout time.Duration) (ws syscall.WaitStatus, stopped bool)
}

// plainProcess is a program run without job control.
type plainProcess struct{ *os.Process }

func (p plainProcess) id() int { return p.Pid }

func (p plainProcess) wait(ctx context.Context, killTimeout time.Duration) (syscall.WaitStatus, bool) {
	stop := context.AfterFunc(ctx, func() {
		if killTimeout <= 0 {
			_ = p.Kill()
			return
		}
		_ = p.Signal(cancelSignal(ctx))
		time.AfterFunc(killTimeout, func() { _ = p.Kill() }) // no-op once it exited
	})
	defer stop()
	state, err := p.Wait()
	if err != nil {
		return 0, false // should not happen, as only we wait for it
	}
	return state.Sys().(syscall.WaitStatus), false
}

// cancelSignal returns the signal for a program whose context was cancelled:
// the one which ended the shell, or else an interrupt.
func cancelSignal(ctx context.Context) syscall.Signal {
	if cause, ok := context.Cause(ctx).(interface{ Signal() syscall.Signal }); ok {
		return cause.Signal()
	}
	return syscall.SIGINT
}

// stdio are the standard streams of a program. Those which aren't files are
// connected with pipes, and goroutines which copy between the two.
type stdio struct {
	files  []*os.File
	theirs []*os.File // only used by the program
	ours   []*os.File // the other ends
	copies sync.WaitGroup
}

func (s *stdio) open(stdin io.Reader, stdout, stderr io.Writer) error {
	in, ok := stdin.(*os.File)
	if ok && in == closedFile {
		in = nil // likewise
	} else if stdin == nil {
		f, err := osOpenFile(os.DevNull, os.O_RDONLY, 0)
		if err != nil {
			return err
		}
		in = f
		s.theirs = append(s.theirs, f)
	} else if !ok {
		pr, pw, err := pipe()
		if err != nil {
			return err
		}
		in = pr
		s.theirs = append(s.theirs, pr)
		s.copies.Go(func() {
			io.Copy(pw, stdin)
			pw.Close()
		})
	}
	out, err := s.output(stdout)
	if err != nil {
		return err
	}
	errOut := out
	if !sameWriter(stdout, stderr) {
		if errOut, err = s.output(stderr); err != nil {
			return err
		}
	}
	s.files = []*os.File{in, out, errOut}
	return nil
}

func (s *stdio) output(w io.Writer) (*os.File, error) {
	if f, ok := w.(*os.File); ok {
		if f == closedFile {
			return nil, nil // closed in the program too
		}
		return f, nil
	}
	if w == nil || w == io.Discard {
		f, err := osOpenFile(os.DevNull, os.O_WRONLY, 0)
		if err == nil {
			s.theirs = append(s.theirs, f)
		}
		return f, err
	}
	pr, pw, err := pipe()
	if err != nil {
		return nil, err
	}
	s.theirs = append(s.theirs, pw)
	s.ours = append(s.ours, pr)
	s.copies.Go(func() {
		copyOutput(w, pr)
		pr.Close()
	})
	return pw, nil
}

func sameWriter(a, b io.Writer) (same bool) {
	defer func() { _ = recover() }() // for types which can't be compared
	return a == b
}

var outputBuffers = sync.Pool{New: func() any { return new([1 << 15]byte) }}

func copyOutput(w io.Writer, pr *os.File) {
	buf := outputBuffers.Get().(*[1 << 15]byte)
	defer outputBuffers.Put(buf)
	for {
		n, err := pr.Read(buf[:])
		if n > 0 {
			if _, err := w.Write(buf[:n]); err != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// started closes the files which only the program uses, which has its own
// copies.
func (s *stdio) started() {
	for _, f := range s.theirs {
		f.Close()
	}
	s.theirs = nil
}

// wait waits until all output was copied, once the program has exited. Like
// in any shell, this includes that of processes it left behind, but we don't
// wait much longer for those once the context is cancelled.
func (s *stdio) wait(ctx context.Context, timeout time.Duration) {
	if len(s.ours) > 0 {
		stop := context.AfterFunc(ctx, func() {
			time.AfterFunc(max(timeout, 0), func() {
				for _, f := range s.ours {
					f.Close()
				}
			})
		})
		defer stop()
	}
	s.copies.Wait()
}

// report prints why a program did not start, and returns the status of the
// command, both like bash.
func (e startError) report(hc HandlerContext, cmd program) error {
	code, msg := ExitStatus(126), e.Error()
	if errno, ok := errors.AsType[syscall.Errno](e.error); ok {
		msg = ErrText(errno)
		if errno == syscall.EAGAIN {
			// Like bash, don't go on without the program, as nothing is
			// wrong with the command.
			hc.errf("fork: %s\n", msg)
			if hc.runner.interactive {
				return errBuiltinExitStatus{code: 254, exiting: true, discarding: true}
			}
			return Fatal(254, nil)
		}
		path := absPath(hc.Dir, cmd.path)
		switch errno {
		case syscall.ENOENT:
			if interp := shebang(path); interp != "" {
				msg = interp + ": bad interpreter: " + msg
			} else {
				code = 127
			}
		case syscall.EACCES:
			if info, err := os.Stat(path); err == nil && info.IsDir() {
				msg = ErrText(syscall.EISDIR)
			}
		}
	}
	hc.errf("%s: %s\n", cmd.path, msg)
	return code
}

// shebang returns the interpreter which a script's first line names, if any.
func shebang(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	buf := make([]byte, 256)
	n, _ := io.ReadFull(f, buf)
	line, _, _ := strings.Cut(string(buf[:n]), "\n")
	line, ok := strings.CutPrefix(line, "#!")
	if fields := strings.Fields(line); ok && len(fields) > 0 {
		return fields[0]
	}
	return ""
}

// isExecutable reports whether a file can be run by the current user, and
// whether it is a file at all.
func isExecutable(path string) (exec, file bool) {
	err := syscall.Access(path, uint32(AccessExec))
	if err != nil && !errors.Is(err, syscall.EACCES) {
		return false, false
	}
	var st syscall.Stat_t
	if syscall.Stat(path, &st) != nil || st.Mode&syscall.S_IFMT == syscall.S_IFDIR {
		return false, false
	}
	return err == nil, true
}

// replaceProcess runs a program instead of the shell, so that it has the same
// process ID and parent. This only returns when that isn't possible, because
// the shell runs other commands at the same time, or because the program
// doesn't start.
func (r *Runner) replaceProcess(cmd program, attr *procAttr) {
	if !r.main || r.hdocInput || slices.ContainsFunc(r.pipeProcSubsts, func(done chan struct{}) bool { return !isDone(done) }) {
		return
	}
	for i := range r.bgProcs {
		if bg := &r.bgProcs[i]; !isDone(bg.done) && !r.isProgram(bg) {
			return
		}
	}
	if exec, _ := isExecutable(absPath(r.Dir, cmd.path)); !exec {
		return
	}
	n := len(attr.files)
	fds := make([]int, n)
	for i, f := range attr.files {
		fds[i] = -1
		if f != nil {
			fds[i] = int(f.Fd())
		}
	}
	for i := 3; i < n; i++ {
		if isOpen(i) && !slices.Contains(fds, i) {
			return // Go's runtime may use it
		}
	}
	if attr.dir != "" {
		if os.Chdir(attr.dir) != nil {
			return
		}
		defer os.Chdir(r.processDir)
	}
	// Copy all files out of the way first, along with those they replace, in
	// case the program doesn't start after all.
	old := make([]int, n)
	for i := range n {
		fds[i], old[i] = dupAbove(fds[i], n), dupAbove(i, n)
	}
	setFiles := func(fds []int) {
		for i, fd := range fds {
			if fd < 0 {
				syscall.Close(i)
			} else {
				_ = dup2(fd, i)
			}
		}
	}
	setFiles(fds)
	inherited.enter(inheritedAttrs{umask: r.umask, ignores: r.ignores &^ processIgnores.Load(), limits: r.limits})
	_ = syscall.Exec(cmd.path, cmd.args, cmd.env)
	inherited.leave()
	setFiles(old)
	for i := range n {
		if i > 2 && old[i] >= 0 {
			syscall.CloseOnExec(i)
		}
		syscall.Close(fds[i])
		syscall.Close(old[i])
	}
}

func isOpen(fd int) bool {
	_, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0)
	return errno == 0
}

// dupAbove returns a copy of a descriptor which is at least n, or -1 if it
// isn't open.
func dupAbove(fd, n int) int {
	dup := -1
	_ = retryOpen(func() error {
		r, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_DUPFD_CLOEXEC, uintptr(max(n, 10)))
		if errno != 0 {
			return errno
		}
		dup = int(r)
		return nil
	})
	return dup
}

// takeOver makes the runner start with the process's umask and files.
func (r *Runner) takeOver() {
	r.main = true
	r.processDir = r.Dir
	umask := syscall.Umask(0)
	syscall.Umask(umask)
	r.origUmask = os.FileMode(umask)
	for fd := 3; fd < 256; fd++ {
		// All files of the process itself are closed in programs.
		flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0)
		if errno != 0 || flags&syscall.FD_CLOEXEC != 0 {
			continue
		}
		syscall.CloseOnExec(fd) // programs are given those still in use
		f := os.NewFile(uintptr(fd), "/dev/fd/"+strconv.Itoa(fd))
		if r.origFDs == nil {
			r.origFDs = make(map[int]extraFD)
		}
		r.origFDs[fd] = extraFD{r: f, w: f}
	}
}

// DieBySignal ends the process by a signal which it otherwise handles, so that
// its parent can tell. It only returns if that fails.
func DieBySignal(sig syscall.Signal) {
	signal.Reset(sig)
	setSigaction(sig, &sigaction{handler: sigDfl}, nil)
	if syscall.Kill(os.Getpid(), sig) == nil {
		time.Sleep(time.Second)
	}
}

// hasFDPaths reports whether files can be opened by their descriptor, as
// /dev/fd/N.
var hasFDPaths = sync.OnceValue(func() bool {
	pr, pw, err := os.Pipe()
	if err != nil {
		return false
	}
	defer pr.Close()
	defer pw.Close()
	info, err := os.Stat(fdPath(pr))
	return err == nil && info.Mode()&os.ModeNamedPipe != 0
})

func fdPath(f *os.File) string { return "/dev/fd/" + strconv.Itoa(int(f.Fd())) }

// pipeProcSubst sets up a process substitution with a pipe.
func (r *Runner) pipeProcSubst(op syntax.ProcOperator) (*ProcSubstFile, error) {
	pr, pw, err := pipe()
	if err != nil {
		return nil, err
	}
	ours, theirs := pw, pr
	if op == syntax.CmdOut {
		ours, theirs = pr, pw
	}
	// Like in bash, use a high number, out of the way of those that scripts
	// use. Files opened by the path share the pipe's flags, so it must not be
	// in the non-blocking mode which package os uses.
	fd := dupAbove(int(theirs.Fd()), 63)
	for r.fds[fd] != (extraFD{}) {
		next := dupAbove(int(theirs.Fd()), fd+1)
		syscall.Close(fd)
		fd = next
	}
	if fd < 0 { // over the limit
		fd = dupAbove(int(theirs.Fd()), 10)
	}
	theirs.Close()
	if fd < 0 {
		ours.Close()
		return nil, syscall.EMFILE
	}
	file := os.NewFile(uintptr(fd), "/dev/fd/"+strconv.Itoa(fd))
	return &ProcSubstFile{
		Path:         file.Name(),
		OpenSubshell: func(context.Context) (io.ReadWriteCloser, error) { return ours, nil },
		OpenConsumer: func(ctx context.Context, flag int) (io.ReadWriteCloser, error) {
			return osOpenFile(file.Name(), flag, 0)
		},
		file: file,
	}, nil
}
