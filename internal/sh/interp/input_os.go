//go:build !js

package interp

import (
	"context"
	"io"
	"os"
	"time"

	"github.com/bn4t/bsh/internal/term"
)

// inputModeOf returns how to read lines from a file, given that others may
// read from it too.
func inputModeOf(f stdinFile) inputMode {
	if info, err := f.Stat(); err == nil && info.Mode().IsRegular() {
		return inputFile
	}
	if _, terminal := stdinTerminal(f); terminal {
		return inputTerminal
	}
	return inputBytes
}

// seekBack gives back the last n bytes read from a regular file.
func seekBack(f stdinFile, n int) error {
	_, err := f.Seek(-int64(n), io.SeekCurrent)
	return err
}

// readsLines reports whether a terminal returns no more than a line per read.
func readsLines(f stdinFile) bool { return term.ReadsLines(f.Fd()) }

// setReadMode prepares a terminal for read -s, -n and the like.
func setReadMode(f stdinFile, silent, chars bool) (restore func()) {
	// A signal must not end the shell before the terminal is as it was.
	needSignals()
	fd := f.Fd()
	old, err := term.SetReadMode(fd, silent, chars)
	if err != nil {
		return func() {}
	}
	return func() { term.Restore(fd, old) }
}

// inputReady waits for up to the given number of milliseconds until there is
// something to read from a file, which includes its end.
func inputReady(f stdinFile, timeout int) bool {
	rc, err := f.SyscallConn()
	if err != nil {
		return false // it is closed
	}
	ready := true
	if rc.Control(func(fd uintptr) { ready = term.WaitInput(timeout, fd) }) != nil {
		return false
	}
	return ready
}

// inputSize returns how much there is to read from a file already, or 0.
func inputSize(f stdinFile) (n int) {
	if rc, err := f.SyscallConn(); err == nil {
		rc.Control(func(fd uintptr) { n = term.InputSize(fd) })
	}
	return n
}

// waitInput waits until there is something to read from a file, or until ctx
// is done, whose error it returns then.
func waitInput(ctx context.Context, f stdinFile) error {
	if err := ctx.Err(); err != nil {
		return err // even if there is always more, as from /dev/zero
	}
	if f == closedFile || inputReady(f, 0) {
		return nil
	}
	in, err := f.SyscallConn()
	if err != nil {
		return nil // reading fails
	}
	if f.SetReadDeadline(time.Time{}) == nil {
		// Go can wait for a pipe like the ones the shell makes, without
		// using a thread for it.
		expired := make(chan struct{})
		stop := context.AfterFunc(ctx, func() {
			f.SetReadDeadline(time.Now())
			close(expired)
		})
		in.Read(func(fd uintptr) bool { return term.WaitInput(0, fd) })
		if !stop() {
			<-expired
			f.SetReadDeadline(time.Time{})
		}
		return ctx.Err()
	}
	// It can't for others, such as those which the shell was started with, or
	// the FIFOs of macOS. Most waits are short, so only prepare for being
	// interrupted if this one isn't.
	if inputReady(f, 5) {
		return nil
	}
	wake, done, err := os.Pipe() // wake can be read from once ctx is done
	if err != nil {
		return nil
	}
	defer wake.Close()
	stop := context.AfterFunc(ctx, func() { done.Close() })
	defer func() {
		if stop() {
			done.Close()
		}
	}()
	wakeConn, err := wake.SyscallConn()
	if err != nil {
		return nil
	}
	in.Control(func(fd uintptr) {
		wakeConn.Control(func(wakeFD uintptr) { term.WaitInput(-1, fd, wakeFD) })
	})
	return ctx.Err()
}
