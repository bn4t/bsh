package shell

import (
	"context"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bn4t/bsh/internal/sh/interp"
)

// fatalSignals end a script. The EXIT trap runs, and so does what else has to
// be cleaned up. The runtime deals with those which crashes cause.
var fatalSignals = []os.Signal{
	syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGALRM, syscall.SIGUSR1, syscall.SIGUSR2,
}

// fatalSignal is the cause of a script's context being cancelled by a
// signal, for its exit status.
type fatalSignal syscall.Signal

func (s fatalSignal) Error() string { return syscall.Signal(s).String() }

// Signal is also what the programs which the shell runs then get.
func (s fatalSignal) Signal() syscall.Signal { return syscall.Signal(s) }

// scriptCancel ends the running script, if there is one.
var scriptCancel atomic.Pointer[context.CancelCauseFunc]

// catchSignals makes the process catch signals for scripts from now on.
var catchSignals = sync.OnceFunc(func() {
	ch := make(chan os.Signal, 16)
	// Like in bash, SIGQUIT does nothing. It isn't ignored as programs would
	// inherit that.
	caught := []os.Signal{syscall.SIGQUIT}
	for _, sig := range fatalSignals {
		if !interp.SignalIgnored(sig) {
			caught = append(caught, sig)
		}
	}
	go func() {
		for sig := range ch {
			if sig != syscall.SIGQUIT && !interp.SignalTrapped(sig) {
				endScript(sig)
			}
		}
	}()
	signal.Notify(ch, caught...)
})

func endScript(sig os.Signal) {
	cancel := scriptCancel.Load()
	if cancel == nil {
		return
	}
	stop := func() { (*cancel)(fatalSignal(sig.(syscall.Signal))) }
	if sig == os.Interrupt {
		interp.Interrupt(stop)
	} else {
		stop()
	}
}

// signalContext returns a context for a script, which a signal cancels, so that
// programs are stopped and the EXIT trap runs, unless a trap set in the script
// handles the signal.
//
// Catching signals takes a while to set up, and few scripts get any. So this only
// happens when the interpreter needs it, or else when the script turns out to
// take longer. Until then, a signal just kills the shell.
func signalContext() (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(context.Background())
	scriptCancel.Store(&cancel)
	// A signal which a trap ignored and then reset ends the script too.
	interp.SetDefaultSignalHandler(endScript)
	interp.SetSignalCatcher(catchSignals)
	timer := time.AfterFunc(time.Millisecond, func() {
		tuneGC()
		catchSignals()
	})
	return ctx, func() {
		timer.Stop()
		interp.SetDefaultSignalHandler(nil)
		scriptCancel.Store(nil)
		cancel(nil)
	}
}

// DieOfSignal kills the process with the signal which ended the script, if
// there was one, as whoever started the shell may want to know: when Ctrl-C ends
// a script, a shell which ran it in a loop ends too.
func (sh *Shell) DieOfSignal() {
	if sh.killedBy != 0 {
		interp.DieBySignal(sh.killedBy)
	}
}
