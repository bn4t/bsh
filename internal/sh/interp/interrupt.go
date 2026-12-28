// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp

import (
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Like bash, a script which gets SIGINT while it runs a program leaves it to
// the program what it means: if that is killed by the signal, the script stops
// too, and if it handles the signal, like an editor or a REPL, so does Ctrl-C
// for the script. All of this is process-wide, just as signals are.

// catchSignals is set with [SetSignalCatcher].
var catchSignals atomic.Pointer[func()]

// SetSignalCatcher sets a function which makes the shell catch signals, and
// which returns once it does. It is called, possibly many times, before the
// default action of a signal would be wrong, such as when there is an EXIT trap
// to run. A shell can thus avoid catching signals from the start, which takes a
// good part of the time that a short script runs for.
func SetSignalCatcher(f func()) { catchSignals.Store(&f) }

func needSignals() {
	if f := catchSignals.Load(); f != nil {
		(*f)()
	}
}

// foreground is about the programs which scripts wait for.
var foreground struct {
	mu      sync.Mutex
	running int
	stop    func() // for the SIGINT which arrived meanwhile, if any
}

// Interrupt is for a shell to call when it gets SIGINT while running a script,
// with what ends the script. If a program is running, that is only called later,
// if the signal kills it.
func Interrupt(stop func()) {
	foreground.mu.Lock()
	defer foreground.mu.Unlock()
	if foreground.running > 0 {
		foreground.stop = stop
		return
	}
	stop()
	signalsCaught.Add(1)
}

// waitForeground calls wait, which waits for a program and returns the signal
// which killed it, if any. SIGINT is left to the program meanwhile. Those of
// background jobs don't count: scripts don't wait for them.
func (r *Runner) waitForeground(wait func() syscall.Signal) {
	if catchSignals.Load() == nil || r.interactive {
		wait()
		return
	}
	fg := &foreground
	caught := signalsCaught.Load()
	if !r.background {
		fg.mu.Lock()
		fg.running++
		fg.mu.Unlock()
		needSignals()
	}
	sig := wait()
	if sig == syscall.SIGINT || sig != 0 && SignalTrapped(sig) {
		// A signal for the whole process group, such as Ctrl-C, reaches the
		// shell about now. The next command must not run before that.
		for deadline := time.Now().Add(50 * time.Millisecond); time.Now().Before(deadline); {
			fg.mu.Lock()
			interrupted := fg.stop != nil
			fg.mu.Unlock()
			if interrupted || signalsCaught.Load() != caught {
				break
			}
			time.Sleep(50 * time.Microsecond)
		}
	}
	if r.background {
		return
	}
	fg.mu.Lock()
	defer fg.mu.Unlock()
	fg.running--
	if fg.stop != nil && sig == syscall.SIGINT {
		fg.stop()
		fg.stop = nil
	} else if fg.running == 0 {
		fg.stop = nil
	}
}

// ignoredAtStart are the signals which the process was started with ignored,
// like by nohup or for a background job of a shell without job control. The
// runtime only tells about these two.
var ignoredAtStart = sync.OnceValue(func() map[syscall.Signal]bool {
	ignored := map[syscall.Signal]bool{}
	for _, sig := range []syscall.Signal{syscall.SIGHUP, syscall.SIGINT} {
		if signal.Ignored(sig) {
			ignored[sig] = true
		}
	}
	return ignored
})

// SignalIgnored reports whether sig was ignored when the process started, in
// which case a script must keep it ignored, and can't trap it either.
func SignalIgnored(sig os.Signal) bool {
	ss, ok := sig.(syscall.Signal)
	return ok && ignoredAtStart()[ss]
}
