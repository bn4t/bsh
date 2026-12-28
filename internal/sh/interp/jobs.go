// Copyright (c) 2026, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

package interp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bn4t/bsh/internal/sh/syntax"
)

// A job is a background shell running as a goroutine rather than a process,
// so the kill builtin cancels it with any signal which terminates a process.
// Nothing is ever stopped, so like a non-interactive Bash, fg and bg fail.

// signalNames are the signals accepted by the kill builtin,
// whose numbers are fixed by POSIX and the same on every platform.
var signalNames = [...]string{1: "HUP", 2: "INT", 3: "QUIT", 6: "ABRT", 9: "KILL", 14: "ALRM", 15: "TERM"}

// killSignal is the cause with which the kill builtin cancels a job.
type killSignal uint8

func (s killSignal) Signal() syscall.Signal { return syscall.Signal(s) }

func (s killSignal) Error() string {
	if int(s) < len(signalNames) && signalNames[s] != "" {
		return "SIG" + signalNames[s]
	}
	return "SIG" + signalName(syscall.Signal(s))
}

func parseSignal(s string) (uint8, bool) {
	n, err := strconv.Atoi(s)
	if err != nil {
		n = slices.Index(signalNames[:], strings.TrimPrefix(strings.ToUpper(s), "SIG"))
	}
	if n == 0 { // only "0" itself, as a bare "SIG" matches the empty name
		return 0, err == nil
	}
	return uint8(n), validSignal(n)
}

// validSignal reports whether n is one of [signalNames].
func validSignal(n int) bool {
	return n > 0 && n < len(signalNames) && signalNames[n] != ""
}

func isDone(done chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// waitDone waits for a job to finish, unless the context is cancelled first,
// as a job may outlive it; see [BackgroundContext]. In that case, it sets exit
// as fatal and returns false.
func waitDone(ctx context.Context, done chan struct{}, exit *exitStatus) bool {
	select {
	case <-done:
		return true
	case <-ctx.Done():
		exit.fatal(ctx.Err())
		return false
	}
}

func jobText(bg *bgProc) string {
	var sb strings.Builder
	syntax.NewPrinter(syntax.SingleLine(true)).Print(&sb, bg.stmt)
	return sb.String()
}

// knownJobs returns the jobs which the jobs builtin lists in the subshells of
// pipelines and command substitutions, which have none of their own yet.
func (r *Runner) knownJobs() []bgProc {
	if len(r.bgProcs) == 0 {
		return r.parentJobs
	}
	for i := range r.bgProcs {
		r.bgProcID(&r.bgProcs[i]) // which can only be received once
	}
	return r.bgProcs
}

// jobList returns the jobs not yet disowned nor reported as finished.
func (r *Runner) jobList() []*bgProc {
	var jobs []*bgProc
	bgProcs := r.bgProcs
	if len(bgProcs) == 0 && len(r.parentJobs) > 0 {
		r.parentJobs = slices.Clone(r.parentJobs)
		bgProcs = r.parentJobs
	}
	for i := range bgProcs {
		if bg := &bgProcs[i]; !bg.procSubst && !bg.hidden {
			jobs = append(jobs, bg)
		}
	}
	return jobs
}

// findJob finds a job by a spec such as %1, %+, %-, or %prefix,
// or by what $! expanded to.
func (r *Runner) findJob(spec string) (*bgProc, error) {
	rest, ok := strings.CutPrefix(spec, "%")
	if !ok {
		// TODO: allow signalling other processes behind an option; see #171.
		if bg, _ := r.lookupBgProc(spec); bg != nil && !bg.procSubst {
			return bg, nil
		}
		return nil, fmt.Errorf("%s: no such job", spec)
	}
	jobs := r.jobList()
	var match *bgProc
	switch n, err := strconv.Atoi(rest); {
	case rest == "" || rest == "%" || rest == "+":
		if len(jobs) > 0 {
			match = jobs[len(jobs)-1]
		}
	case rest == "-":
		if len(jobs) > 1 {
			match = jobs[len(jobs)-2]
		}
	case err == nil:
		if i := slices.IndexFunc(jobs, func(bg *bgProc) bool { return bg.num == n }); i >= 0 {
			match = jobs[i]
		}
	default:
		matches := strings.HasPrefix
		if sub, ok := strings.CutPrefix(rest, "?"); ok {
			rest, matches = sub, strings.Contains
		}
		for _, bg := range jobs {
			if matches(jobText(bg), rest) {
				if match != nil {
					return nil, fmt.Errorf("%s: ambiguous job spec", rest)
				}
				match = bg
			}
		}
	}
	if match == nil {
		return nil, fmt.Errorf("%s: no such job", spec)
	}
	return match, nil
}

// findJobs is like [Runner.findJob] for many specs,
// reporting the ones not found as errors of the named builtin.
func (r *Runner) findJobs(name string, specs []string) (jobs []*bgProc, exit exitStatus) {
	for _, spec := range specs {
		if bg, err := r.findJob(spec); err != nil {
			r.errf("%s: %v\n", name, err)
			exit.code = 1
		} else {
			jobs = append(jobs, bg)
		}
	}
	return jobs, exit
}

// waitBuiltin implements wait [-fn] [-p var] [id ...].
func (r *Runner) waitBuiltin(ctx context.Context, args []string) exitStatus {
	fp := flagParser{remaining: args}
	next, pidVar := false, ""
	for fp.more() {
		switch flag := fp.flag(); flag {
		case "-n":
			next = true
		case "-f":
			// Waiting for a job to finish rather than change state is
			// all wait does.
		case "-p":
			var ok bool
			if pidVar, ok = fp.optValue(); !ok {
				r.errf("wait: -p: option requires an argument\n")
				return exitStatus{code: 2}
			}
		default:
			return r.badOption("wait", flag)
		}
	}
	if pidVar != "" && r.lookupVar(pidVar).Declared() {
		// It is only set once a job finished.
		if err := r.varErr(r.delVar(pidVar)); err != nil {
			return exitStatus{code: 1}
		}
	}
	finished := func(bg *bgProc) exitStatus {
		bg.hidden = true
		if pidVar != "" {
			r.setVarString(pidVar, r.bgProcID(bg))
		}
		return *bg.exit
	}
	specs := fp.args()
	if len(specs) == 0 && !next {
		return r.waitAll(ctx)
	}

	var exit exitStatus
	var jobs []*bgProc
	for _, spec := range specs {
		bg, err := r.waitedJob(spec)
		switch {
		case err != nil:
			r.errf("wait: %v\n", err)
			exit = exitStatus{code: 127}
			if errors.Is(err, errNoPid) {
				exit.code = 1
			}
		case next:
			jobs = append(jobs, bg)
		case !r.waitTrapped(ctx, bg.done, &exit):
			return exit
		default:
			exit = finished(bg)
		}
	}
	if !next {
		return exit
	}
	if len(specs) == 0 {
		for i := range r.bgProcs {
			if bg := &r.bgProcs[i]; !bg.hidden && !bg.procSubst {
				jobs = append(jobs, bg)
			}
		}
	}
	bg, exit := r.waitAny(ctx, jobs)
	if bg == nil {
		return exit
	}
	return finished(bg)
}

// waitAll waits for all jobs. Like in bash, the status is always zero, and
// the shell then forgets the jobs.
func (r *Runner) waitAll(ctx context.Context) (exit exitStatus) {
	for i := range r.bgProcs {
		if bg := &r.bgProcs[i]; !bg.gone && !r.waitTrapped(ctx, bg.done, &exit) {
			return exit
		}
	}
	for _, done := range r.pipeProcSubsts {
		if !r.waitTrapped(ctx, done, &exit) {
			return exit
		}
	}
	for i := range r.bgProcs {
		r.bgProcs[i].hidden, r.bgProcs[i].gone = true, true
	}
	r.pipeProcSubsts = nil
	return exit
}

var errNoPid = errors.New("not a pid or valid job spec")

// waitedJob returns the job for an argument to wait.
func (r *Runner) waitedJob(spec string) (*bgProc, error) {
	if strings.HasPrefix(spec, "%") {
		return r.findJob(spec)
	}
	if _, err := strconv.ParseUint(spec, 10, 64); err != nil {
		return nil, fmt.Errorf("`%s': %w", spec, errNoPid)
	}
	if bg, ok := r.lookupBgProc(spec); ok {
		return bg, nil
	}
	return nil, fmt.Errorf("pid %s is not a child of this shell", spec)
}

// waitAny waits for the first of the jobs to finish, and returns it. If there
// is none, or a trapped signal arrives, it returns the status of wait.
func (r *Runner) waitAny(ctx context.Context, jobs []*bgProc) (*bgProc, exitStatus) {
	if len(jobs) == 0 {
		return nil, exitStatus{code: 127}
	}
	// Those which already finished come first, except if waited for before.
	for _, waited := range [...]bool{false, true} {
		for _, bg := range jobs {
			if isDone(bg.done) && bg.hidden == waited {
				return bg, exitStatus{}
			}
		}
	}
	any := make(chan struct{})
	stop := make(chan struct{})
	defer close(stop)
	var once sync.Once
	for _, bg := range jobs {
		go func() {
			select {
			case <-bg.done:
				once.Do(func() { close(any) })
			case <-stop:
			}
		}()
	}
	var exit exitStatus
	if !r.waitTrapped(ctx, any, &exit) {
		return nil, exit
	}
	for _, bg := range jobs {
		if isDone(bg.done) {
			return bg, exitStatus{}
		}
	}
	panic("unreachable: no job is done")
}

// jobsBuiltin implements jobs [-lnprs] [jobspec ...] and
// jobs -x command [args ...].
func (r *Runner) jobsBuiltin(ctx context.Context, pos syntax.Pos, args []string) exitStatus {
	form := "" // like Bash, the last of -l, -n and -p wins
	state := ""
	fp := flagParser{remaining: args}
	for fp.more() {
		switch flag := fp.flag(); flag {
		case "-l", "-n", "-p":
			form = flag
		case "-r":
			state = "Running"
		case "-s":
			state = "Stopped"
		case "-x":
			// Run a command with job specs replaced by process IDs.
			args := slices.Clone(fp.args())
			for i, arg := range args {
				if strings.HasPrefix(arg, "%") {
					if bg, err := r.findJob(arg); err == nil {
						args[i] = r.bgProcID(bg)
					}
				}
			}
			if len(args) > 0 {
				r.exit = exitStatus{}
				r.call(ctx, pos, args)
			}
			return r.exit
		default:
			return r.badOption("jobs", flag)
		}
	}
	all := r.jobList()
	jobs, exit := all, exitStatus{}
	if specs := fp.args(); len(specs) > 0 {
		jobs, exit = r.findJobs("jobs", specs)
	}
	for _, bg := range jobs {
		done := isDone(bg.done)
		status, _ := jobStatus(bg)
		if state != "" && status != state {
			continue
		}
		if form == "-p" {
			r.outf("%s\n", r.bgProcID(bg))
			continue // like Bash, this does not count as reporting the job
		}
		if form == "-n" && !done && bg.notified {
			continue
		}
		mark, suffix := " ", " &"
		if n := len(all); bg == all[n-1] {
			mark = "+"
		} else if n > 1 && bg == all[n-2] {
			mark = "-"
		}
		if status != "Running" {
			suffix = ""
		}
		pid := ""
		if form == "-l" {
			pid = r.bgProcID(bg) + " "
		}
		r.outf("[%d]%s  %s%-27s%s%s\n", bg.num, mark, pid, status, jobText(bg), suffix)
		bg.notified = true
		if status == "Stopped" {
			bg.reportedStop = true // like bash, don't report it again at the prompt
		}
		if done {
			bg.hidden = true // like Bash, only report finished jobs once
		}
	}
	return exit
}

// disownBuiltin implements disown [-h] [-ar] [jobspec ... | pid ...].
func (r *Runner) disownBuiltin(args []string) exitStatus {
	all, running, keep := false, false, false
	fp := flagParser{remaining: args}
	for fp.more() {
		switch flag := fp.flag(); flag {
		case "-a":
			all = true
		case "-r":
			running = true
		case "-h":
			keep = true
		default:
			return r.badOption("disown", flag)
		}
	}
	jobs, exit := r.jobList(), exitStatus{}
	if specs := fp.args(); len(specs) > 0 {
		jobs, exit = r.findJobs("disown", specs)
	} else if !all && !running {
		if len(jobs) == 0 {
			r.errf("disown: current: no such job\n")
			return exitStatus{code: 1}
		}
		jobs = jobs[len(jobs)-1:]
	}
	for _, bg := range jobs {
		if status, _ := jobStatus(bg); running && status != "Running" {
			continue
		}
		if keep {
			bg.noHangup = true
		} else {
			bg.hidden = true
		}
	}
	return exit
}

func (r *Runner) killBuiltin(ctx context.Context, args []string) exitStatus {
	sig := syscall.SIGTERM
	if len(args) > 0 && len(args[0]) > 1 && args[0][0] == '-' {
		opt := args[0][1:]
		args = args[1:]
		switch opt {
		case "-":
			opt = "TERM"
		case "l", "L":
			return r.listSignals(args)
		case "s", "n":
			if len(args) == 0 {
				r.errf("kill: -%s: option requires an argument\n", opt)
				return exitStatus{code: 2}
			}
			opt, args = args[0], args[1:]
		}
		var ok bool
		if sig, ok = parseKillSignal(opt); !ok {
			r.errf("kill: %s: invalid signal specification\n", opt)
			return exitStatus{code: 1}
		}
	}
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) == 0 {
		r.usage("kill")
		return exitStatus{code: 2}
	}
	var exit exitStatus
	for _, arg := range args {
		if err := r.kill(ctx, arg, sig); err != nil {
			r.errf("kill: %v\n", err)
			exit.code = 1
		}
	}
	return exit
}

// listSignals implements kill -l.
func (r *Runner) listSignals(args []string) exitStatus {
	if len(args) == 0 {
		for i, sig := range allSignals() {
			sep := "\t"
			if (i+1)%5 == 0 {
				sep = "\n"
			}
			r.outf("%2d) SIG%s%s", int(sig), signalName(sig), sep)
		}
		r.out("\n")
		return exitStatus{}
	}
	var exit exitStatus
	for _, arg := range args {
		n, err := strconv.Atoi(arg)
		if err == nil && n > 128 {
			n -= 128 // kill -l $? after a signal
		}
		if err == nil && n == 0 {
			r.out("EXIT\n")
		} else if sig, ok := parseKillSignal(arg); err != nil && ok {
			r.outf("%d\n", int(sig))
		} else if sig, ok := parseKillSignal(strconv.Itoa(n)); err == nil && ok {
			r.outf("%s\n", signalName(sig))
		} else {
			r.errf("kill: %s: invalid signal specification\n", arg)
			exit.code = 1
		}
	}
	return exit
}

// kill sends a signal to a job, or to a process given by its ID, or to a
// process group given by its negated ID.
func (r *Runner) kill(ctx context.Context, arg string, sig syscall.Signal) error {
	bg, err := r.findJob(arg)
	pid, notPid := strconv.Atoi(arg)
	if pid < -1 && bg == nil {
		// The process group of a job may not be named after its $!.
		if job, _ := r.findJob(arg[1:]); job != nil && job.group != nil {
			bg = job
		}
	}
	switch {
	case bg != nil && bg.group != nil && !bg.group.done():
		if err := bg.group.signal(sig); err != nil {
			return err
		}
		if sig == syscall.SIGTERM || sig == syscall.SIGHUP {
			_ = bg.group.signal(syscall.SIGCONT) // like bash: a stopped job can't die
		}
		if !isDone(bg.done) && terminates(sig) && sig != 0 {
			// The job may be shell code too.
			bg.cancel(killSignal(sig))
		}
		return nil
	case bg != nil:
		if pid, notPid = strconv.Atoi(r.bgProcID(bg)); notPid != nil {
			return notPid
		}
	case strings.HasPrefix(arg, "%"):
		return err
	case notPid != nil:
		return fmt.Errorf("`%s': not a pid or valid job spec", arg)
	}
	if pid > 0 && signalShell(pid, sig) {
		return nil
	}
	self := pid == os.Getpid() || pid == 0 || pid == -os.Getpid()
	if self {
		needSignals()
	}
	before := signalsCaught.Load()
	if err := sendSignal(pid, sig); err != nil {
		return fmt.Errorf("(%d) - %s", pid, ErrText(err))
	}
	if self && sig != 0 && sig != syscall.SIGQUIT &&
		!r.awaitOwnSignal(sig, before) && !r.interactive && terminates(sig) && !signalIgnored(sig) && !SignalIgnored(sig) {
		// Without a trap, the signal ends a script: don't run the next
		// command meanwhile.
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
	return nil
}

// parseKillSignal parses a signal name or number for the kill builtin.
func parseKillSignal(s string) (syscall.Signal, bool) {
	if sig, ok := signalByName(s); ok {
		return sig, true
	}
	n, ok := parseSignal(s) // platforms without job control
	return syscall.Signal(n), ok
}

// terminates reports whether a signal's default action ends a process.
func terminates(sig syscall.Signal) bool {
	switch signalName(sig) {
	case "STOP", "TSTP", "TTIN", "TTOU", "CONT", "CHLD", "URG", "WINCH", "INFO", "IO":
		return false
	}
	return true
}

// updateMonitor applies set -m or +m in a script, where jobs then get process
// groups of their own, and can be continued with fg.
func (r *Runner) updateMonitor() {
	if r.interactive || r.jc != nil && !r.jc.script {
		return
	}
	if !r.opts[optMonitor] {
		r.jc = nil
	} else if r.jc == nil {
		r.jc = newScriptJobControl()
	}
}

// nextJobNum returns the number for a new job: one more than the highest
// current job, so numbering starts over once every job has finished.
func (r *Runner) nextJobNum() int {
	n := 0
	for _, bg := range r.jobList() {
		n = max(n, bg.num)
	}
	return n + 1
}

// finishForegroundJob is called at the end of [Runner.Run] with job
// control. A job stopped with Ctrl-Z or interrupted with Ctrl-C abandoned
// the rest of the statement; that is not a fatal error, only a status.
// A stopped job is added to the job table to be resumed later.
func (r *Runner) finishForegroundJob(ctx context.Context, g *jobGroup, node syntax.Node) {
	switch cause := context.Cause(ctx); {
	case errors.Is(cause, errJobStopped):
		r.exit = exitStatus{code: stopStatus, discarding: true}
	case errors.Is(cause, errJobInterrupted):
		r.exit = exitStatus{code: 130, discarding: true}
		r.notef("\n") // move past the ^C the terminal echoed
	}
	if !g.stoppedInForeground() || g.done() {
		return
	}
	bg, _ := newBgProc()
	bg.group = g
	bg.num = r.nextJobNum()
	bg.cancel = func(error) {}
	bg.reportedStop = true
	switch node := node.(type) {
	case *syntax.Stmt:
		bg.stmt = node
	case *syntax.File:
		if len(node.Stmts) > 0 {
			bg.stmt = node.Stmts[0]
		}
	}
	if bg.stmt == nil {
		bg.stmt = &syntax.Stmt{}
	}
	done, exit := bg.done, bg.exit
	go func() {
		for {
			changed := g.changedCh()
			if g.done() {
				break
			}
			<-changed
		}
		*exit = exitStatus{code: g.status()}
		close(done)
	}()
	r.bgProcs = append(r.bgProcs, bg)
	r.notef("\n[%d]+  %-24s%s\n", bg.num, "Stopped", jobText(&r.bgProcs[len(r.bgProcs)-1]))
}

func (r *Runner) fgBuiltin(ctx context.Context, args []string) exitStatus {
	if r.jc == nil {
		r.errf("fg: no job control\n")
		return exitStatus{code: 1}
	}
	spec := "%+"
	if len(args) > 0 {
		spec = args[0]
	}
	bg, err := r.findJob(spec)
	if err != nil {
		r.errf("fg: %v\n", err)
		return exitStatus{code: 1}
	}
	r.outf("%s\n", jobText(bg))
	g := bg.group
	if g == nil {
		var interrupted exitStatus
		if !waitDone(ctx, bg.done, &interrupted) {
			return exitStatus{code: 130}
		}
		bg.hidden = true
		return *bg.exit
	}
	g.foreground()
	defer r.jc.reclaim()
	for {
		changed := g.changedCh()
		if g.stoppedInForeground() {
			bg.reportedStop = true
			r.notef("\n[%d]+  %-24s%s\n", bg.num, "Stopped", jobText(bg))
			return exitStatus{code: stopStatus}
		}
		select {
		case <-bg.done:
			bg.hidden = true // like bash, a job finished in the foreground isn't reported
			if bg.exit.code == 130 {
				r.notef("\n") // move past the ^C the terminal echoed
			}
			return *bg.exit
		case <-changed:
		case <-ctx.Done():
			return exitStatus{code: 130}
		}
	}
}

func (r *Runner) bgBuiltin(args []string) exitStatus {
	if r.jc == nil {
		r.errf("bg: no job control\n")
		return exitStatus{code: 1}
	}
	if len(args) == 0 {
		args = []string{"%+"}
	}
	jobs, exit := r.findJobs("bg", args)
	for _, bg := range jobs {
		if bg.group == nil || !bg.group.isStopped() {
			r.errf("bg: job %d already in background\n", bg.num)
			continue
		}
		bg.group.background()
		bg.reportedStop = false
		r.outf("[%d]+ %s &\n", bg.num, jobText(bg))
	}
	return exit
}

// jobStatus describes a job for the jobs builtin and notifications.
func jobStatus(bg *bgProc) (status string, done bool) {
	if isDone(bg.done) {
		switch code := bg.exit.code; {
		case code == 0:
			return "Done", true
		case code > 128 && terminates(syscall.Signal(code-128)):
			if name := signalName(syscall.Signal(code - 128)); name == "INT" {
				return "Interrupt", true
			}
			return "Terminated", true
		default:
			return fmt.Sprintf("Exit %d", code), true
		}
	}
	if bg.group != nil && bg.group.isStopped() {
		return "Stopped", false
	}
	return "Running", false
}

// ReportJobs prints the jobs which finished or stopped since they were last
// reported, like bash does before showing a prompt. It only reports with
// job control enabled.
func (r *Runner) ReportJobs(w io.Writer) {
	if r.jc == nil {
		return
	}
	all := r.jobList()
	for _, bg := range all {
		status, done := jobStatus(bg)
		switch {
		case done:
			bg.hidden = true
		case status == "Stopped" && !bg.reportedStop:
			bg.reportedStop = true
		default:
			if status == "Running" {
				bg.reportedStop = false
			}
			continue
		}
		mark := " "
		if n := len(all); bg == all[n-1] {
			mark = "+"
		} else if n > 1 && bg == all[n-2] {
			mark = "-"
		}
		fmt.Fprintf(w, "[%d]%s  %-24s%s\n", bg.num, mark, status, jobText(bg))
	}
}

// StoppedJobs returns how many jobs are stopped.
func (r *Runner) StoppedJobs() int {
	n := 0
	for _, bg := range r.jobList() {
		if s, _ := jobStatus(bg); s == "Stopped" {
			n++
		}
	}
	return n
}

// HangupJobs sends SIGHUP to every job, and SIGCONT to stopped ones so
// that they can act on it, like bash does when an interactive shell exits.
func (r *Runner) HangupJobs() {
	for _, bg := range r.jobList() {
		if bg.group != nil && !bg.group.done() && !bg.noHangup {
			_ = bg.group.signal(syscall.SIGHUP)
			_ = bg.group.signal(syscall.SIGCONT)
		}
	}
}

// JobInfo describes a job, for completion.
type JobInfo struct {
	Num  int
	Text string
}

// Jobs lists the current jobs.
func (r *Runner) Jobs() []JobInfo {
	var out []JobInfo
	for _, bg := range r.jobList() {
		out = append(out, JobInfo{Num: bg.num, Text: jobText(bg)})
	}
	return out
}
