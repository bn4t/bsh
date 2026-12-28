// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

//go:build !unix

package interp

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bn4t/bsh/internal/sh/syntax"
)

// runProgram runs a program and waits for it.
func runProgram(ctx context.Context, hc HandlerContext, killTimeout time.Duration, cmd program) error {
	extra, extraStarted, extraDone, err := hc.runner.extraFiles()
	if err != nil {
		return startError{err}
	}
	defer extraDone()
	defer extraStarted()
	c := exec.CommandContext(ctx, absPath(hc.Dir, cmd.path))
	c.Args = cmd.args
	c.Env = cmd.env
	c.Dir = hc.Dir
	c.Stdin, c.Stdout, c.Stderr = hc.Stdin, hc.Stdout, hc.Stderr
	c.ExtraFiles = extra
	if killTimeout > 0 && runtime.GOOS != "windows" {
		// On cancellation, send an interrupt signal first, and let WaitDelay
		// escalate to a kill signal if the process does not exit in time.
		c.Cancel = func() error { return c.Process.Signal(os.Interrupt) }
		c.WaitDelay = killTimeout
	}
	if err := c.Start(); err != nil {
		return startError{err}
	}
	hc.runner.reportBgStart(c.Process.Pid)
	hc.runner.execStarted()
	err = c.Wait()
	if err, ok := errors.AsType[*exec.ExitError](err); ok {
		return ExitStatus(err.ExitCode())
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		return nil // it exited with success, but its pipes are still open
	}
	return err
}

// report prints why a program did not start, and returns the status of the
// command.
func (e startError) report(hc HandlerContext, cmd program) error {
	hc.errf("%s: %v\n", cmd.path, e.error)
	if errors.Is(e.error, os.ErrNotExist) {
		return ExitStatus(127)
	}
	return ExitStatus(126)
}

// isExecutable reports whether a file can be run, and whether it is a file at
// all.
func isExecutable(path string) (exec, file bool) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false, false
	}
	return runtime.GOOS == "windows" || info.Mode()&0o111 != 0, true
}

func retryOpen(open func() error) error { return open() }

// umaskSet is set once any shell has a umask of its own.
var umaskSet atomic.Bool

func (r *Runner) createUmask(string) (done func()) { return func() {} }

func (r *Runner) takeOver() {}

func hasFDPaths() bool { return false }

func (r *Runner) pipeProcSubst(syntax.ProcOperator) (*ProcSubstFile, error) {
	return nil, errors.New("unsupported")
}

// DieBySignal does nothing, as the signals of this platform don't end processes.
func DieBySignal(syscall.Signal) {}

const canIgnoreInPrograms = false
