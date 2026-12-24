// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp

import (
	"context"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bn4t/bsh/internal/sh/syntax"
)

// signalsCaught counts the signals the shell's traps received, and
// catching lists the signals they catch, process-wide.
var (
	signalsCaught atomic.Uint64
	catchingMu    sync.Mutex
	catching      = map[syscall.Signal]int{}
)

// awaitOwnSignal waits for a signal the shell sent itself to reach its
// trap, so that the trap runs before the next command, as in bash. It
// reports whether a trap catches the signal.
func (r *Runner) awaitOwnSignal(sig syscall.Signal, before uint64) bool {
	catchingMu.Lock()
	caught := catching[sig] > 0
	catchingMu.Unlock()
	if !caught {
		return false
	}
	// This shell's own trap, if it has one; else whichever catches it,
	// such as a subshell's.
	_, own := r.traps[signalName(sig)]
	own = own && r.sigs != nil
	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		if own && r.sigs.any.Load() || !own && signalsCaught.Load() != before {
			break
		}
		time.Sleep(50 * time.Microsecond)
	}
	return true
}

// trap is a command run on a condition: a signal, or one of the pseudo
// conditions EXIT, ERR, DEBUG and RETURN. An empty command ignores a signal.
type trap struct {
	cmd   string
	depth int    // the call depth it was set at; ERR and DEBUG apply there and above
	frame uint64 // the function call it was set in; RETURN applies to that call
}

// pseudoTraps are the conditions which aren't signals, in the order trap
// lists them after the signals.
var pseudoTraps = []string{"DEBUG", "ERR", "RETURN"}

// trapName normalizes a trap condition, like "int", "SIGINT" or "2" to
// "INT" and "0" to "EXIT".
func trapName(s string) (string, bool) {
	u := strings.ToUpper(s)
	switch u {
	case "0", "EXIT", "SIGEXIT":
		return "EXIT", true
	case "DEBUG", "ERR", "RETURN":
		return u, true
	}
	sig, ok := signalByName(s)
	if !ok || sig == 0 {
		return "", false
	}
	return signalName(sig), true
}

// sigTraps receives the signals which have traps, to run them between
// commands like bash does.
type sigTraps struct {
	ch      chan os.Signal
	wake    chan struct{} // gets a token when a signal arrives, for wait
	any     atomic.Bool
	mu      sync.Mutex
	pending []syscall.Signal
	ignored map[syscall.Signal]bool // ignored with signal.Ignore, to undo
	catch   []syscall.Signal        // what ch is notified of
	// defaults were ignored and then reset with trap - SIG. The Go
	// runtime can't give such a signal its default disposition back, so
	// it stays caught, and DefaultSignalHandler acts on it.
	defaults map[syscall.Signal]bool
}

var defaultSignalHandler atomic.Pointer[func(os.Signal)]

// SetDefaultSignalHandler sets what happens when a signal arrives which a
// trap ignored and then reset to its default (with trap ” SIG, then
// trap - SIG), as the process can't get its default action back. A shell
// would end the script, as for a signal without a trap. Nil drops them.
func SetDefaultSignalHandler(f func(os.Signal)) {
	if f == nil {
		defaultSignalHandler.Store(nil)
		return
	}
	defaultSignalHandler.Store(&f)
}

func newSigTraps() *sigTraps {
	s := &sigTraps{
		ch:       make(chan os.Signal, 16),
		wake:     make(chan struct{}, 1),
		ignored:  map[syscall.Signal]bool{},
		defaults: map[syscall.Signal]bool{},
	}
	go func() {
		for sig := range s.ch {
			ss, ok := sig.(syscall.Signal)
			if !ok {
				continue
			}
			s.mu.Lock()
			isDefault := s.defaults[ss]
			s.mu.Unlock()
			if isDefault {
				if h := defaultSignalHandler.Load(); h != nil {
					(*h)(sig)
				}
				signalsCaught.Add(1)
				continue
			}
			s.mu.Lock()
			s.pending = append(s.pending, ss)
			s.mu.Unlock()
			s.any.Store(true)
			signalsCaught.Add(1)
			select {
			case s.wake <- struct{}{}:
			default:
			}
		}
	}()
	return s
}

// take returns the signals received since the last call.
func (s *sigTraps) take() []syscall.Signal {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pending
	s.pending = nil
	s.any.Store(false)
	select {
	case <-s.wake:
	default:
	}
	return p
}

// setTrap sets or, with remove, resets the trap for a normalized name.
func (r *Runner) setTrap(name, cmd string, remove bool) {
	r.parentTraps = nil
	r.traps = maps.Clone(r.traps) // shared with subshells
	if remove {
		delete(r.traps, name)
	} else {
		if r.traps == nil {
			r.traps = map[string]trap{}
		}
		r.traps[name] = trap{cmd: cmd, depth: r.callDepth, frame: r.frame}
	}
	if name != "EXIT" && !slices.Contains(pseudoTraps, name) {
		r.updateSignals()
	}
}

// updateSignals makes the process catch the signals with traps, and ignore
// those with empty traps; programs started later inherit ignored signals.
// Interactive shells catch ignored signals too, as the shell handles some
// of them itself, and drop them.
func (r *Runner) updateSignals() {
	if r.sigs == nil {
		r.sigs = newSigTraps()
	}
	s := r.sigs
	signal.Stop(s.ch)
	var catch []os.Signal
	ignore := map[syscall.Signal]bool{}
	for name, t := range r.traps {
		sig, ok := signalByName(name)
		if !ok || sig == 0 || name == "EXIT" || slices.Contains(pseudoTraps, name) {
			continue
		}
		if t.cmd == "" && !r.interactive {
			ignore[sig] = true
			continue
		}
		catch = append(catch, sig)
	}
	s.mu.Lock()
	for sig := range s.ignored {
		if !ignore[sig] {
			// Undoing signal.Ignore would leave the signal ignored, also
			// by programs started later; keep it caught instead.
			delete(s.ignored, sig)
			s.defaults[sig] = true
		}
	}
	for sig := range s.defaults {
		if ignore[sig] || slices.Contains(catch, os.Signal(sig)) {
			delete(s.defaults, sig) // ignored or trapped again
		}
	}
	for sig := range s.defaults {
		catch = append(catch, sig)
	}
	s.mu.Unlock()
	for sig := range ignore {
		signal.Ignore(sig)
		s.ignored[sig] = true
	}
	catchingMu.Lock()
	for _, sig := range s.catch {
		catching[sig]--
	}
	s.catch = s.catch[:0]
	for _, sig := range catch {
		catching[sig.(syscall.Signal)]++
		s.catch = append(s.catch, sig.(syscall.Signal))
	}
	catchingMu.Unlock()
	if len(catch) > 0 {
		signal.Notify(s.ch, catch...)
	}
}

// runPendingTraps runs the traps of the signals received so far.
func (r *Runner) runPendingTraps(ctx context.Context) {
	if r.sigs == nil || !r.sigs.any.Load() || r.handlingTrap {
		return
	}
	for _, sig := range r.sigs.take() {
		name := signalName(sig)
		if t, ok := r.traps[name]; ok && t.cmd != "" {
			r.runTrap(ctx, t.cmd, name)
		}
	}
}

// trappedSignal returns the first pending signal with a trap, discarding
// signals without one, for wait to return early.
func (r *Runner) trappedSignal() (syscall.Signal, bool) {
	if r.sigs == nil {
		return 0, false
	}
	r.sigs.mu.Lock()
	defer r.sigs.mu.Unlock()
	for len(r.sigs.pending) > 0 {
		sig := r.sigs.pending[0]
		if t, ok := r.traps[signalName(sig)]; ok && t.cmd != "" {
			return sig, true
		}
		r.sigs.pending = r.sigs.pending[1:]
	}
	r.sigs.any.Store(false)
	return 0, false
}

// waitTrapped is like waitDone, but returns early with status 128+n when a
// signal with a trap arrives, like bash's wait builtin. The trap runs
// before the next command.
func (r *Runner) waitTrapped(ctx context.Context, done chan struct{}, exit *exitStatus) bool {
	if r.sigs == nil {
		return waitDone(ctx, done, exit)
	}
	for {
		if sig, ok := r.trappedSignal(); ok {
			exit.code = uint8(128 + int(sig))
			return false
		}
		select {
		case <-done:
			return true
		case <-ctx.Done():
			exit.fatal(ctx.Err())
			return false
		case <-r.sigs.wake:
		}
	}
}

// trapApplies reports whether an ERR or DEBUG trap applies at the current
// call depth: functions only inherit it with set -E or set -T.
func (r *Runner) trapApplies(name string, inherit int) (string, bool) {
	t, ok := r.traps[name]
	if !ok || t.cmd == "" || r.handlingTrap {
		return "", false
	}
	return t.cmd, r.callDepth <= t.depth || r.opts[inherit]
}

// debugTrap runs the DEBUG trap before a simple command, and records the
// command for BASH_COMMAND.
func (r *Runner) debugTrap(ctx context.Context, cm syntax.Command) (ran bool) {
	if r.handlingTrap {
		return false
	}
	r.curCmd = cm
	if len(r.traps) == 0 {
		return false
	}
	if cmd, ok := r.trapApplies("DEBUG", optFuncTrace); ok {
		r.runTrap(ctx, cmd, "DEBUG")
		return true
	}
	return false
}

// bashCommand returns the command being run, for BASH_COMMAND.
func (r *Runner) bashCommand() string {
	if r.curCmd == nil {
		return ""
	}
	var sb strings.Builder
	syntax.NewPrinter(syntax.SingleLine(true)).Print(&sb, r.curCmd)
	return strings.TrimSpace(sb.String())
}

// runTrap runs a trap's command. Its status doesn't replace the shell's,
// unless it ran exit.
func (r *Runner) runTrap(ctx context.Context, callback, name string) {
	if callback == "" || r.handlingTrap {
		return // don't recurse, as that could lead to cycles
	}
	file, err := syntax.NewParser().Parse(strings.NewReader(callback), name+" trap")
	if err != nil {
		r.errf("trap: %v\n", err)
		return
	}
	r.handlingTrap = true
	defer func() { r.handlingTrap = false }()
	oldExit, oldLastExit := r.exit, r.lastExit
	r.lastExit = r.exit
	r.exit.exiting, r.exit.returning = false, false
	r.scriptStmts(ctx, file.Stmts)
	if r.exit.exiting {
		return // exit in a trap exits the shell, with its status
	}
	r.exit, r.lastExit = oldExit, oldLastExit
}

// trapBuiltin implements trap.
func (r *Runner) trapBuiltin(args []string) exitStatus {
	var exit exitStatus
	fp := flagParser{remaining: args}
	printMode := false
	for fp.more() {
		switch flag := fp.flag(); flag {
		case "-l":
			for i, sig := range allSignals() {
				sep := "\t"
				if (i+1)%5 == 0 {
					sep = "\n"
				}
				r.outf("%2d) SIG%-8s%s", int(sig), signalName(sig), sep)
			}
			r.out("\n")
			return exit
		case "-p":
			printMode = true
		default:
			r.errf("trap: %s: invalid option\n", flag)
			r.errf("trap: usage: trap [-lp] [[arg] signal_spec ...]\n")
			exit.code = 2
			return exit
		}
	}
	args = fp.args()
	if printMode || len(args) == 0 {
		// Like bash, a subshell lists its parent's traps until it sets its
		// own, so that $(trap -p) can save them.
		traps := r.trapsToList()
		names := args
		if len(names) == 0 {
			names = trapNames(traps)
		}
		for _, n := range names {
			name, ok := trapName(n)
			if !ok {
				r.errf("trap: %s: invalid signal specification\n", n)
				exit.code = 1
				continue
			}
			if t, ok := traps[name]; ok {
				shown := name
				if name != "EXIT" && !slices.Contains(pseudoTraps, name) {
					shown = "SIG" + name
				}
				r.outf("trap -- %s %s\n", singleQuoted(t.cmd), shown)
			}
		}
		return exit
	}
	cmd, remove := args[0], false
	specs := args[1:]
	if len(args) == 1 {
		// A lone signal resets it.
		specs, remove = args, true
	} else if cmd == "-" {
		remove = true
	} else if _, err := strconv.Atoi(cmd); err == nil {
		// Like bash, a leading number is a signal to reset.
		specs, remove = args, true
	}
	for _, spec := range specs {
		name, ok := trapName(spec)
		if !ok {
			r.errf("trap: %s: invalid signal specification\n", spec)
			exit.code = 1
			continue
		}
		r.setTrap(name, cmd, remove)
	}
	return exit
}

// trapNames lists the set traps in the order bash prints them.
func trapNames(traps map[string]trap) []string {
	var names []string
	if _, ok := traps["EXIT"]; ok {
		names = append(names, "EXIT")
	}
	var sigs []int
	for name := range traps {
		if sig, ok := signalByName(name); ok && name != "EXIT" && !slices.Contains(pseudoTraps, name) {
			sigs = append(sigs, int(sig))
		}
	}
	slices.Sort(sigs)
	for _, s := range sigs {
		names = append(names, signalName(syscall.Signal(s)))
	}
	for _, p := range pseudoTraps {
		if _, ok := traps[p]; ok {
			names = append(names, p)
		}
	}
	return names
}

func singleQuoted(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// subshellTraps returns the traps a subshell starts with: like bash, only
// ignored signals stay ignored.
func (r *Runner) subshellTraps() map[string]trap {
	var out map[string]trap
	for name, t := range r.traps {
		if t.cmd == "" && name != "EXIT" && !slices.Contains(pseudoTraps, name) {
			if out == nil {
				out = map[string]trap{}
			}
			out[name] = t
		}
	}
	return out
}

// SignalTrapped reports whether a trap set with the trap builtin catches
// sig, in which case the interpreter handles it and the caller shouldn't.
func SignalTrapped(sig os.Signal) bool {
	ss, ok := sig.(syscall.Signal)
	if !ok {
		return false
	}
	catchingMu.Lock()
	defer catchingMu.Unlock()
	return catching[ss] > 0
}

// trapsToList returns the traps trap lists: a subshell lists its parent's
// until it sets its own.
func (r *Runner) trapsToList() map[string]trap {
	if r.parentTraps != nil {
		return r.parentTraps
	}
	return r.traps
}

// currentFile is the file whose code is running: the innermost function's
// or sourced file, else the script, else $0 for -c strings.
func (r *Runner) currentFile() string {
	if n := len(r.funcFiles); n > 0 {
		return r.funcFiles[n-1]
	}
	if r.mainFile != "" {
		return r.mainFile
	}
	return r.filename
}
