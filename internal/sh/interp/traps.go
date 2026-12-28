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
	file  *syntax.File // cmd parsed, unless err is set
	err   error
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
	ch      chan os.Signal // nil until there is a signal to catch
	wake    chan struct{}  // gets a token when a signal arrives, for wait
	any     atomic.Bool
	mu      sync.Mutex
	pending []syscall.Signal
	ignored map[syscall.Signal]bool // ignored with signal.Ignore, to undo
	catch   []syscall.Signal        // what ch is notified of

	// The rest is for [signalShell]: whether a signal has a trap, or is
	// ignored if false, the signal which ended the shell, if any, and how to
	// also end the programs it runs.
	trapped map[syscall.Signal]bool
	killed  syscall.Signal
	cancel  context.CancelCauseFunc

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
	return &sigTraps{
		wake:     make(chan struct{}, 1),
		ignored:  map[syscall.Signal]bool{},
		defaults: map[syscall.Signal]bool{},
	}
}

// listen starts to handle the signals which ch is notified of.
func (s *sigTraps) listen() {
	s.ch = make(chan os.Signal, 16)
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
			s.add(ss)
			s.mu.Unlock()
			signalsCaught.Add(1)
		}
	}()
}

// add records a signal for the shell to act on. s.mu must be held.
func (s *sigTraps) add(sig syscall.Signal) {
	s.pending = append(s.pending, sig)
	s.any.Store(true)
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// close stops catching signals, as the shell is done.
func (s *sigTraps) close() {
	if s.ch == nil {
		return
	}
	signal.Stop(s.ch)
	close(s.ch)
	catchingMu.Lock()
	for _, sig := range s.catch {
		catching[sig]--
	}
	catchingMu.Unlock()
	s.catch = nil
}

// lastShellPid is the last process ID made up for a subshell, which is a
// goroutine. They are larger than any which the system uses.
var lastShellPid atomic.Int64

func init() { lastShellPid.Store(1 << 22) }

// shells are the running subshells with a made up process ID.
var shells struct {
	sync.Mutex
	byPid map[int]*sigTraps
}

// shellPid returns the shell's process ID, for BASHPID.
func (r *Runner) shellPid() int {
	if r.pid == 0 {
		if !r.forked {
			return os.Getpid()
		}
		r.setPid(int(lastShellPid.Add(1)), nil)
	}
	return r.pid
}

// setPid lets the kill builtin signal a subshell by a made up process ID.
func (r *Runner) setPid(pid int, cancel context.CancelCauseFunc) {
	if r.sigs == nil {
		r.sigs = newSigTraps()
	}
	r.pid = pid
	r.sigs.cancel = cancel
	r.recordTraps()
	shells.Lock()
	defer shells.Unlock()
	if shells.byPid == nil {
		shells.byPid = make(map[int]*sigTraps)
	}
	shells.byPid[pid] = r.sigs
}

// sigBit returns a signal as a member of a set of signals.
func sigBit(sig syscall.Signal) uint64 { return 1 << sig }

// processIgnores are the signals which the process ignores due to a trap.
var processIgnores atomic.Uint64

// recordTraps updates [sigTraps.trapped] and [Runner.ignores].
func (r *Runner) recordTraps() {
	trapped := make(map[syscall.Signal]bool)
	if r.background {
		// Like in bash, unless they have a trap.
		trapped[syscall.SIGINT], trapped[syscall.SIGQUIT] = false, false
	}
	for name, t := range r.traps {
		if sig, ok := signalByName(name); ok && name != "EXIT" && !slices.Contains(pseudoTraps, name) {
			trapped[sig] = t.cmd != ""
		}
	}
	r.ignores = 0
	for sig, trap := range trapped {
		if !trap && signalName(sig) != "CHLD" {
			r.ignores |= sigBit(sig)
		}
	}
	r.sigs.mu.Lock()
	r.sigs.trapped = trapped
	r.sigs.mu.Unlock()
}

// signalShell sends a signal to a subshell, reporting whether there is one
// with the given process ID.
func signalShell(pid int, sig syscall.Signal) bool {
	shells.Lock()
	s := shells.byPid[pid]
	shells.Unlock()
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch trapped, ok := s.trapped[sig]; {
	case sig == 0:
	case trapped && signalName(sig) != "KILL":
		s.add(sig)
	case ok && signalName(sig) != "KILL": // ignored
	case terminates(sig):
		s.killed = sig
		s.add(sig)
		if s.cancel != nil {
			s.cancel(killSignal(sig))
		}
	}
	return true
}

// releaseSignals stops handling signals once a subshell is done.
func (r *Runner) releaseSignals() {
	if r.pid != 0 {
		shells.Lock()
		delete(shells.byPid, r.pid)
		shells.Unlock()
	}
	if r.sigs != nil {
		r.sigs.close()
	}
}

// killedBy returns the signal which ended the shell, if any.
func (r *Runner) killedBy() syscall.Signal {
	if r.sigs == nil {
		return 0
	}
	r.sigs.mu.Lock()
	defer r.sigs.mu.Unlock()
	return r.sigs.killed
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
	if sig, ok := signalByName(name); ok && !r.interactive && SignalIgnored(syscall.Signal(sig)) {
		return
	}
	if name == "EXIT" {
		needSignals()
	}
	r.traps = maps.Clone(r.traps) // shared with subshells
	if remove {
		delete(r.traps, name)
	} else {
		if r.traps == nil {
			r.traps = map[string]trap{}
		}
		t := trap{cmd: cmd, depth: r.callDepth, frame: r.frame}
		t.file, t.err = newParser().Parse(strings.NewReader(cmd), name+" trap")
		r.traps[name] = t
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
	r.recordTraps()
	var catch []os.Signal
	ignore := map[syscall.Signal]bool{}
	for name, t := range r.traps {
		sig, ok := signalByName(name)
		if !ok || sig == 0 || name == "EXIT" || slices.Contains(pseudoTraps, name) {
			continue
		}
		if t.cmd == "" && name == "CHLD" {
			continue // or else the system would keep exit statuses to itself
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
			processIgnores.And(^sigBit(sig))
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
	if r.forked && canIgnoreInPrograms {
		clear(ignore) // only the shell's programs do; see [Runner.ignores]
	}
	if maps.Equal(ignore, s.ignored) && len(catch) == len(s.catch) &&
		!slices.ContainsFunc(catch, func(sig os.Signal) bool { return !slices.Contains(s.catch, sig.(syscall.Signal)) }) {
		return // only the command of a trap changed
	}
	if s.ch != nil {
		signal.Stop(s.ch)
	}
	for sig := range ignore {
		signal.Ignore(sig)
		s.ignored[sig] = true
		processIgnores.Or(sigBit(sig))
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
		if s.ch == nil {
			s.listen()
		}
		signal.Notify(s.ch, catch...)
	}
}

// runPendingTraps runs the traps of the signals received so far.
func (r *Runner) runPendingTraps(ctx context.Context) {
	if r.sigs == nil || !r.sigs.any.Load() || r.handlingTrap {
		return
	}
	pending := r.sigs.take()
	if sig := r.killedBy(); sig != 0 {
		r.exit = exitStatus{code: 128 + uint8(sig), exiting: true}
		return
	}
	for _, sig := range pending {
		name := signalName(sig)
		r.runTrap(ctx, r.traps[name], name)
	}
}

// trappedSignal returns the first pending signal with a trap, for wait to
// return early.
func (r *Runner) trappedSignal() (syscall.Signal, bool) {
	if r.sigs == nil {
		return 0, false
	}
	r.sigs.mu.Lock()
	defer r.sigs.mu.Unlock()
	if r.sigs.killed != 0 {
		return r.sigs.killed, true
	}
	for _, sig := range r.sigs.pending {
		// Like in bash, a trap for SIGCHLD doesn't end wait.
		if t, ok := r.traps[signalName(sig)]; ok && t.cmd != "" && signalName(sig) != "CHLD" {
			return sig, true
		}
	}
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
			r.awaitChildSignal()
			return true
		case <-ctx.Done():
			exit.fatal(ctx.Err())
			return false
		case <-r.sigs.wake:
		}
	}
}

// awaitChildSignal gives the SIGCHLD of a program which just ended a moment to
// arrive if there is a trap for it, so that this runs before what follows wait.
func (r *Runner) awaitChildSignal() {
	if t := r.traps["CHLD"]; t.cmd == "" {
		return
	}
	timeout := time.NewTimer(10 * time.Millisecond)
	defer timeout.Stop()
	for {
		r.sigs.mu.Lock()
		arrived := slices.Contains(r.sigs.pending, syscall.SIGCHLD)
		r.sigs.mu.Unlock()
		if arrived {
			return
		}
		select {
		case <-r.sigs.wake:
		case <-timeout.C: // it has already been handled, or there was no program
			return
		}
	}
}

// trapApplies reports whether an ERR or DEBUG trap applies at the current
// call depth: functions only inherit it with set -E or set -T.
func (r *Runner) trapApplies(name string, inherit int) (trap, bool) {
	t, ok := r.traps[name]
	if !ok || t.cmd == "" || r.handlingTrap {
		return trap{}, false
	}
	return t, r.callDepth <= t.depth || r.opts[inherit]
}

// debugTrap runs the DEBUG trap before a simple command, or before each step
// of a loop and the like, and records the command for BASH_COMMAND. It
// reports whether to run the command, which the trap may prevent.
func (r *Runner) debugTrap(ctx context.Context, cm syntax.Command) bool {
	if r.handlingTrap {
		return true
	}
	r.curCmd = cm
	if len(r.traps) == 0 {
		return true
	}
	if r.debugRan {
		r.debugRan = false
		return true
	}
	t, ok := r.trapApplies("DEBUG", optFuncTrace)
	if !ok {
		return true
	}
	code := r.runTrap(ctx, t, "DEBUG")
	if r.stop(ctx) {
		return false
	}
	return code == 0 || !r.opts[optExtDebug]
}

// debugArithm is [Runner.debugTrap] for an expression of a C-style loop.
func (r *Runner) debugArithm(ctx context.Context, expr syntax.ArithmExpr) bool {
	if len(r.traps) == 0 {
		return true
	}
	return r.debugTrap(ctx, &syntax.ArithmCmd{X: expr})
}

// debugPipeline runs the DEBUG trap for the simple commands of a pipeline
// before any of them starts, like bash, where the subshells which run them
// don't have the trap. It reports whether there is such a trap.
func (r *Runner) debugPipeline(ctx context.Context, st *syntax.Stmt) bool {
	if _, ok := r.trapApplies("DEBUG", optFuncTrace); !ok {
		return false
	}
	if b, ok := st.Cmd.(*syntax.BinaryCmd); ok && (b.Op == syntax.Pipe || b.Op == syntax.PipeAll) {
		r.debugPipeline(ctx, b.X)
		r.debugPipeline(ctx, b.Y)
	} else if simpleCmd(st.Cmd) {
		r.debugTrap(ctx, st.Cmd)
	}
	return true
}

// simpleCmd reports whether a command has the DEBUG trap run before it, being
// one without any others in it.
func simpleCmd(cm syntax.Command) bool {
	switch cm.(type) {
	case *syntax.CallExpr, *syntax.TestClause, *syntax.ArithmCmd, *syntax.DeclClause, *syntax.LetClause:
		return true
	}
	return false
}

// bashCommand returns the command being run, for BASH_COMMAND. Of a loop or
// case, that is only the part before any other commands.
func (r *Runner) bashCommand() string {
	if r.curCmd == nil {
		return ""
	}
	var sb strings.Builder
	printer := syntax.NewPrinter(syntax.SingleLine(true))
	word := func(w *syntax.Word) {
		sb.WriteByte(' ')
		printer.Print(&sb, w)
	}
	switch cm := r.curCmd.(type) {
	case *syntax.ForClause:
		y, ok := cm.Loop.(*syntax.WordIter)
		if !ok || y.Name == nil {
			break
		}
		line := loopSource(y)
		if cm.Select {
			line = "select" + strings.TrimPrefix(line, "for")
		}
		return line
	case *syntax.CaseClause:
		sb.WriteString("case")
		word(cm.Word)
		sb.WriteString(" in")
	case *syntax.ArithmCmd:
		sb.WriteString("((" + arithmCmdSource(cm) + "))")
	default:
		printer.Print(&sb, r.curCmd)
	}
	return strings.TrimSpace(sb.String())
}

// runTrap runs a trap's command, returning its status, which doesn't replace
// the shell's unless it ran exit or return.
func (r *Runner) runTrap(ctx context.Context, t trap, name string) (code uint8) {
	if t.cmd == "" || r.handlingTrap && name != "EXIT" {
		return 0 // don't recurse, as that could lead to cycles
	}
	aliases := r.usesAliases(t.cmd)
	if t.err != nil && !aliases {
		r.errf("trap: %v\n", t.err)
		return 0
	}
	wasHandling := r.handlingTrap
	r.handlingTrap = true
	oldExit, oldLastExit, oldOffset := r.exit, r.lastExit, r.lineOffset
	var statuses [8]int // usually enough to not allocate
	oldPipeStatus := append(statuses[:0], r.pipeStatus...)
	r.lineOffset = 0
	switch name {
	case "DEBUG":
		// The command didn't run yet, so $? is still the previous one's status.
		r.lineOffset = r.line - 1
	case "ERR", "RETURN":
		r.lineOffset = r.line - 1
		fallthrough
	default:
		r.lastExit = r.exit
	}
	r.exit = exitStatus{}
	if aliases {
		lines := r.newParser().Lines(strings.NewReader(t.cmd), name+" trap")
		r.scriptLines(ctx, lines, func(err error) { r.errf("trap: %v\n", err) })
	} else {
		r.scriptStmts(ctx, t.file.Stmts)
	}
	r.handlingTrap = wasHandling
	r.lineOffset, r.pipeStatus = oldOffset, append(r.pipeStatus[:0], oldPipeStatus...)
	code = r.exit.code
	if r.exit.exiting || r.exit.returning && name != "RETURN" {
		return code // exit in a trap exits the shell, with its status
	}
	r.exit, r.lastExit = oldExit, oldLastExit
	return code
}

// returnTrap runs the RETURN trap as a function or sourced file is done.
func (r *Runner) returnTrap(ctx context.Context) {
	if t, ok := r.traps["RETURN"]; ok && (t.frame == r.frame || r.opts[optFuncTrace]) {
		r.runTrap(ctx, t, "RETURN")
	}
}

// runExitTrap runs the EXIT trap, unless it ran already, as the shell or a
// subshell exits.
func (r *Runner) runExitTrap(ctx context.Context) {
	if r.ranExitTrap {
		return
	}
	if t, ok := r.traps["EXIT"]; ok {
		r.ranExitTrap = true
		r.runTrap(ctx, t, "EXIT")
	}
}

// trapBuiltin implements trap.
func (r *Runner) trapBuiltin(args []string) exitStatus {
	defer r.holdOutput()()
	var exit exitStatus
	fp := flagParser{remaining: args}
	printMode, onlyCmd := false, false
	for fp.more() {
		switch flag := fp.flag(); flag {
		case "-l":
			for i, sig := range allSignals() {
				sep := "\t"
				if (i+1)%5 == 0 {
					sep = "\n"
				}
				r.outf("%2d) SIG%s%s", int(sig), signalName(sig), sep)
			}
			r.out("\n")
			return exit
		case "-p":
			printMode = true
		case "-P":
			printMode, onlyCmd = true, true
		default:
			return r.badOption("trap", flag)
		}
	}
	args = fp.args()
	if onlyCmd && len(args) == 0 {
		r.errf("trap: -P requires at least one signal name\n")
		r.usage("trap")
		exit.code = 2
		return exit
	}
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
			if t, ok := traps[name]; ok && onlyCmd {
				r.out(t.cmd + "\n")
			} else if ok {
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
		if _, ok := trapName(cmd); !ok {
			r.usage("trap")
			exit.code = 2
			return exit
		}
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

// singleQuoted quotes a word in single quotes, other than one by itself.
func singleQuoted(s string) string {
	if s == "'" {
		return `\'`
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// subshellTraps returns the traps a subshell starts with: like bash, only
// ignored signals stay ignored, and set -E and -T let it inherit ERR, and
// DEBUG and RETURN.
func (r *Runner) subshellTraps() map[string]trap {
	var out map[string]trap
	for name, t := range r.traps {
		keep := false
		switch name {
		case "EXIT":
		case "ERR":
			keep = r.opts[optErrTrace]
		case "DEBUG", "RETURN":
			keep = r.opts[optFuncTrace]
		default:
			keep = t.cmd == ""
		}
		if keep {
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

// signalIgnored reports whether the process ignores a signal due to a trap.
func signalIgnored(sig syscall.Signal) bool { return signal.Ignored(sig) }
