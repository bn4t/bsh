// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

//go:build unix

package interp

// Job control for interactive shells, as in bash with "set -m": every job
// runs in its own process group, the foreground job owns the terminal, and
// jobs can be stopped with Ctrl-Z, then resumed with fg or bg.
//
// The interpreter runs shell code in goroutines rather than forked
// processes, so a job here is the process group of the external programs
// that one statement starts. Statements run with "&" are goroutines with
// their own process group; a foreground statement which gets stopped is
// abandoned, like bash abandons the rest of a command list, and its stopped
// processes live on as a job.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/bn4t/bsh/internal/term"
)

var (
	errJobStopped     = errors.New("job stopped")
	errJobInterrupted = errors.New("job interrupted")
)

// jobControl is the shell-wide job control state.
type jobControl struct {
	tty       int // descriptor of the controlling terminal
	shellPgid int
	mu        sync.Mutex
}

func newJobControl(tty *os.File) (*jobControl, error) {
	fd := int(tty.Fd())
	if !term.IsTerminal(fd) {
		return nil, fmt.Errorf("job control: not a terminal")
	}
	// Like bash, put the shell in its own process group and make it the
	// terminal's foreground group.
	pgid := syscall.Getpgrp()
	if pgid != os.Getpid() {
		if err := syscall.Setpgid(0, 0); err == nil {
			pgid = os.Getpid()
		}
	}
	jc := &jobControl{tty: fd, shellPgid: pgid}
	if err := jc.setForeground(pgid); err != nil {
		return nil, fmt.Errorf("job control: %w", err)
	}
	return jc, nil
}

// setForeground gives the terminal to process group pgid. The shell may be
// in the background while doing so, which would send it SIGTTOU, so that
// signal is ignored for the duration of the call.
func (jc *jobControl) setForeground(pgid int) error {
	jc.mu.Lock()
	defer jc.mu.Unlock()
	signal.Ignore(syscall.SIGTTOU)
	defer signal.Reset(syscall.SIGTTOU)
	for {
		err := term.SetForeground(jc.tty, pgid)
		if err != syscall.EINTR {
			return err
		}
	}
}

// reclaim gives the terminal back to the shell.
func (jc *jobControl) reclaim() { _ = jc.setForeground(jc.shellPgid) }

// jobGroup is the process group of a job.
type jobGroup struct {
	jc *jobControl

	mu      sync.Mutex
	pgid    int  // 0 until the first process starts
	fg      bool // in the foreground: owns the terminal while running
	procs   []*jobProc
	changed chan struct{} // closed and replaced when a process changes state
	last    *jobProc      // the last process started; its status is the job's

	// stoppedFg is set when the job was stopped while in the foreground,
	// for whoever waits on it to report and register it.
	stoppedFg bool

	// cancel abandons the statement running the job, with errJobStopped
	// or errJobInterrupted as the cause.
	cancel context.CancelCauseFunc

	// detach is set for a statement run by the shell itself, which must
	// give control back to the shell when stopped. A background job keeps
	// waiting on its stopped processes instead, as it runs on its own.
	detach bool

	// onStart is called once, with the first process ID, for "[1] 1234".
	onStart func(pid int)
}

type jobProc struct {
	pid     int
	stopped bool
	exited  bool
	status  syscall.WaitStatus
}

func (jc *jobControl) newGroup(fg bool) *jobGroup {
	return &jobGroup{jc: jc, fg: fg, changed: make(chan struct{})}
}

type jobGroupKey struct{}

func withJobGroup(ctx context.Context, g *jobGroup) context.Context {
	return context.WithValue(ctx, jobGroupKey{}, g)
}

func jobGroupFrom(ctx context.Context) *jobGroup {
	g, _ := ctx.Value(jobGroupKey{}).(*jobGroup)
	return g
}

// broadcast wakes up everyone waiting for a state change. g.mu must be held.
func (g *jobGroup) broadcast() {
	close(g.changed)
	g.changed = make(chan struct{})
}

// live returns the processes that have not exited. g.mu must be held.
func (g *jobGroup) live() []*jobProc {
	var live []*jobProc
	for _, p := range g.procs {
		if !p.exited {
			live = append(live, p)
		}
	}
	return live
}

// isStopped reports whether the job has live processes and all are stopped.
func (g *jobGroup) isStopped() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.allStoppedLocked()
}

func (g *jobGroup) allStoppedLocked() bool {
	live := g.live()
	for _, p := range live {
		if !p.stopped {
			return false
		}
	}
	return len(live) > 0
}

// signal sends sig to the job's process group, if it has one.
func (g *jobGroup) signal(sig syscall.Signal) error {
	g.mu.Lock()
	pgid := g.pgid
	g.mu.Unlock()
	if pgid == 0 {
		return nil
	}
	return syscall.Kill(-pgid, sig)
}

// foreground puts the job in the foreground and continues it if stopped.
func (g *jobGroup) foreground() {
	g.mu.Lock()
	g.fg = true
	g.stoppedFg = false
	pgid := g.pgid
	g.markContinuedLocked()
	g.mu.Unlock()
	if pgid != 0 {
		_ = g.jc.setForeground(pgid)
		_ = syscall.Kill(-pgid, syscall.SIGCONT)
	}
}

// background continues a stopped job without giving it the terminal.
func (g *jobGroup) background() {
	g.mu.Lock()
	g.fg = false
	g.stoppedFg = false
	pgid := g.pgid
	g.markContinuedLocked()
	g.mu.Unlock()
	if pgid != 0 {
		_ = syscall.Kill(-pgid, syscall.SIGCONT)
	}
}

// markContinuedLocked records that the job's processes are about to be
// continued, like bash does when it sends SIGCONT, rather than waiting for
// wait4 to report it, which some systems never do. g.mu must be held.
func (g *jobGroup) markContinuedLocked() {
	for _, p := range g.procs {
		p.stopped = false
	}
	g.broadcast()
}

// start starts a program in the job's process group. A foreground job's
// first process puts its group in the foreground itself, between fork and
// exec, so it never touches the terminal while in the background.
func (g *jobGroup) start(path string, args, env []string, dir string, files []*os.File) (*jobProc, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	proc, err := g.startLocked(path, args, env, dir, files)
	if err != nil && g.pgid != 0 && errors.Is(err, syscall.EPERM) {
		// Every process of the group exited, so it no longer exists;
		// start a new group.
		g.pgid = 0
		proc, err = g.startLocked(path, args, env, dir, files)
	}
	return proc, err
}

func (g *jobGroup) startLocked(path string, args, env []string, dir string, files []*os.File) (*jobProc, error) {
	attr := &syscall.SysProcAttr{Setpgid: true, Pgid: g.pgid}
	ctty := -1
	if g.pgid == 0 && g.fg {
		for i, f := range files {
			if term.IsTerminal(int(f.Fd())) {
				ctty = i
				break
			}
		}
		if ctty >= 0 {
			attr.Foreground, attr.Ctty = true, ctty
		}
	}
	p, err := os.StartProcess(path, args, &os.ProcAttr{Dir: dir, Env: env, Files: files, Sys: attr})
	if err != nil {
		return nil, err
	}
	pid := p.Pid
	_ = p.Release() // we reap it ourselves with wait4, to see it stop
	first := g.pgid == 0 && g.onStart != nil
	if g.pgid == 0 {
		g.pgid = pid
		if g.fg && ctty < 0 {
			// No standard stream is the terminal, but the program may
			// still open /dev/tty itself.
			_ = g.jc.setForeground(pid)
		}
	}
	proc := &jobProc{pid: pid}
	g.procs = append(g.procs, proc)
	g.last = proc
	go g.waitLoop(proc)
	if first {
		onStart := g.onStart
		g.onStart = nil
		onStart(pid)
	}
	return proc, nil
}

// waitLoop reaps a process, tracking when it stops, continues and exits.
func (g *jobGroup) waitLoop(p *jobProc) {
	for {
		var ws syscall.WaitStatus
		_, err := syscall.Wait4(p.pid, &ws, syscall.WUNTRACED|syscall.WCONTINUED, nil)
		if err == syscall.EINTR {
			continue
		}
		stopped, continued, _ := waitState(ws)
		g.mu.Lock()
		switch {
		case err != nil:
			p.exited = true // reaped elsewhere; should not happen
		case stopped:
			p.stopped = true
		case continued:
			p.stopped = false
		default:
			p.exited, p.status = true, ws
		}
		if g.fg {
			switch {
			case len(g.live()) == 0:
				// The foreground job finished: the shell gets the
				// terminal back, and a later program of the same
				// statement starts a new foreground group.
				g.pgid = 0
				g.jc.reclaim()
			case g.allStoppedLocked():
				// Ctrl-Z: the shell gets the terminal back, and the
				// statement running the job is abandoned.
				g.fg = false
				g.stoppedFg = true
				g.jc.reclaim()
				if g.detach && g.cancel != nil {
					g.cancel(errJobStopped)
				}
			}
		}
		exited := p.exited
		g.broadcast()
		g.mu.Unlock()
		if exited {
			return
		}
	}
}

// done reports whether every process of the job has exited.
func (g *jobGroup) done() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.live()) == 0
}

// status returns the job's exit status: that of its last process.
func (g *jobGroup) status() uint8 {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.last == nil {
		return 0
	}
	return waitStatusCode(g.last.status)
}

func waitStatusCode(ws syscall.WaitStatus) uint8 {
	if stopped, _, sig := waitState(ws); stopped {
		return 128 + uint8(sig)
	}
	if ws.Signaled() {
		return 128 + uint8(ws.Signal())
	}
	return uint8(ws.ExitStatus())
}

// stopStatus is the status of a command stopped by Ctrl-Z, like bash.
const stopStatus = 128 + uint8(syscall.SIGTSTP)

// runJobProcess runs a program as part of job g and waits for it to exit or
// stop, like DefaultExecHandler does for a program without job control.
func runJobProcess(ctx context.Context, g *jobGroup, hc HandlerContext, killTimeout time.Duration, path string, args []string) error {
	files, closeFiles, copiers, err := stdioFiles(hc.Stdin, hc.Stdout, hc.Stderr)
	if err != nil {
		fmt.Fprintln(hc.Stderr, err)
		return ExitStatus(126)
	}
	extra, extraStarted, extraDone, err := hc.runner.extraFiles()
	if err != nil {
		closeFiles()
		fmt.Fprintln(hc.Stderr, err)
		return ExitStatus(126)
	}
	defer extraDone()
	files = append(files, extra...)
	env := execEnv(hc.Env)
	var proc *jobProc
	err = nil
	for delay := time.Millisecond; ; delay *= 2 {
		proc, err = g.start(path, args, env, hc.Dir, files)
		if !isETXTBSY(err) || delay >= 300*time.Millisecond {
			break
		}
		time.Sleep(delay) // see DefaultExecHandler
	}
	closeFiles() // the child has its own copies
	extraStarted()
	if err != nil {
		copiers.Wait()
		if isENOEXEC(err) {
			hc.runner.reportBgStart(0)
			return runScriptENOEXEC(ctx, hc, killTimeout, path, args)
		}
		fmt.Fprintf(hc.Stderr, "%s%s: %v\n", hc.shellErrPrefix(), args[0], err)
		return ExitStatus(126)
	}
	hc.runner.reportBgStart(proc.pid)
	hc.runner.execStarted()

	ws, stopped := g.waitProc(ctx, proc, killTimeout)
	if stopped {
		// Leave the copiers running: the stopped job may be continued.
		return ExitStatus(stopStatus)
	}
	copiers.Wait()
	code := waitStatusCode(ws)
	if ws.Signaled() && ws.Signal() == syscall.SIGINT {
		// Like bash, Ctrl-C in a foreground job abandons the rest of the
		// command line, as if the shell itself had been interrupted.
		g.mu.Lock()
		fg := g.fg || g.pgid == 0
		cancel := g.cancel
		g.mu.Unlock()
		if fg && cancel != nil {
			cancel(errJobInterrupted)
		}
	}
	if code == 0 {
		return nil
	}
	return ExitStatus(code)
}

// waitProc waits for p to exit, or for the job to stop. When the context is
// cancelled, the process is signalled, except when the cancellation is
// because the job stopped.
func (g *jobGroup) waitProc(ctx context.Context, p *jobProc, killTimeout time.Duration) (syscall.WaitStatus, bool) {
	ctxDone := ctx.Done()
	var killTimer <-chan time.Time
	for {
		g.mu.Lock()
		changed, exited, ws := g.changed, p.exited, p.status
		detached := g.stoppedFg && g.detach
		g.mu.Unlock()
		if exited {
			return ws, false
		}
		if detached {
			return 0, true
		}
		select {
		case <-changed:
		case <-killTimer:
			_ = syscall.Kill(p.pid, syscall.SIGKILL)
			killTimer = nil
		case <-ctxDone:
			ctxDone = nil
			cause := context.Cause(ctx)
			switch {
			case errors.Is(cause, errJobStopped):
				return 0, true
			case errors.Is(cause, errJobInterrupted):
				// Another process of the job got Ctrl-C; this one
				// got it too, so let it finish on its own.
			default:
				sig := syscall.SIGINT
				if ks, ok := cause.(killSignal); ok {
					sig = syscall.Signal(ks)
				}
				_ = syscall.Kill(p.pid, sig)
				_ = syscall.Kill(p.pid, syscall.SIGCONT) // a stopped process can't die
				if killTimeout > 0 {
					killTimer = time.After(killTimeout)
				}
			}
		}
	}
}

// stdioFiles returns the three standard streams as files, creating pipes
// with copying goroutines for any reader or writer which isn't one.
func stdioFiles(stdin io.Reader, stdout, stderr io.Writer) (files []*os.File, closeChild func(), copiers *sync.WaitGroup, err error) {
	copiers = new(sync.WaitGroup)
	var toClose []*os.File
	closeChild = func() {
		for _, f := range toClose {
			f.Close()
		}
		toClose = nil
	}
	devNull := func(flag int) (*os.File, error) {
		f, err := os.OpenFile(os.DevNull, flag, 0)
		if err == nil {
			toClose = append(toClose, f)
		}
		return f, err
	}
	in, err := func() (*os.File, error) {
		if f, ok := stdin.(*os.File); ok && f != nil {
			return f, nil
		}
		if stdin == nil {
			return devNull(os.O_RDONLY)
		}
		pr, pw, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		toClose = append(toClose, pr)
		copiers.Go(func() {
			io.Copy(pw, stdin)
			pw.Close()
		})
		return pr, nil
	}()
	if err != nil {
		closeChild()
		return nil, nil, nil, err
	}
	out := func(w io.Writer) (*os.File, error) {
		if f, ok := w.(*os.File); ok && f != nil {
			return f, nil
		}
		if w == nil {
			return devNull(os.O_WRONLY)
		}
		pr, pw, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		toClose = append(toClose, pw)
		copiers.Go(func() {
			io.Copy(w, pr)
			pr.Close()
		})
		return pw, nil
	}
	o, err := out(stdout)
	if err != nil {
		closeChild()
		return nil, nil, nil, err
	}
	e := o
	if stderr != stdout {
		if e, err = out(stderr); err != nil {
			closeChild()
			return nil, nil, nil, err
		}
	}
	return []*os.File{in, o, e}, closeChild, copiers, nil
}

// signalByName parses a signal name or number, like "TERM", "SIGTERM" or "15".
func signalByName(s string) (syscall.Signal, bool) {
	var n int
	if _, err := fmt.Sscanf(s, "%d", &n); err == nil && fmt.Sprint(n) == s {
		return syscall.Signal(n), n >= 0 && n < 65
	}
	name := s
	if len(name) < 3 || name[:3] != "SIG" {
		name = "SIG" + name
	}
	sig := signalNum(upper(name))
	return sig, sig != 0
}

// signalNum returns the signal with a name like "SIGTERM", or zero.
func signalNum(name string) syscall.Signal {
	for sig, n := range sigNames {
		if n == name {
			return sig
		}
	}
	return 0
}

func upper(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'a' <= c && c <= 'z' {
			b[i] = c - 'a' + 'A'
		}
	}
	return string(b)
}

// signalName returns a signal's name without "SIG", like "TERM".
func signalName(sig syscall.Signal) string {
	name := sigNames[sig]
	if len(name) > 3 {
		return name[3:]
	}
	return fmt.Sprint(int(sig))
}

// allSignals lists the signals the platform knows, for kill -l.
func allSignals() []syscall.Signal {
	var sigs []syscall.Signal
	for i := 1; i < 65; i++ {
		if sigNames[syscall.Signal(i)] != "" {
			sigs = append(sigs, syscall.Signal(i))
		}
	}
	return sigs
}

// sendSignal signals a process, or a process group when pid is negative.
func sendSignal(pid int, sig syscall.Signal) error { return syscall.Kill(pid, sig) }

// changedCh returns a channel closed on the job's next state change.
func (g *jobGroup) changedCh() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.changed
}

// stoppedInForeground reports whether the job was stopped while in the
// foreground, since it was last put there.
func (g *jobGroup) stoppedInForeground() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.stoppedFg
}
