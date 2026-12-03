// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp

import (
	"context"
	"reflect"
	"strconv"
	"strings"
)

// waitNext implements wait -n, which waits for the next of the given jobs
// (or of all jobs) to finish, and wait -p, which also stores which one did.
func (r *Runner) waitNext(ctx context.Context, specs []string, next bool, pidVar string) exitStatus {
	var jobs []*bgProc
	if len(specs) == 0 {
		for i := range r.bgProcs {
			if bg := &r.bgProcs[i]; !bg.hidden && !bg.procSubst {
				jobs = append(jobs, bg)
			}
		}
	} else {
		for _, spec := range specs {
			var bg *bgProc
			if strings.HasPrefix(spec, "%") {
				bg, _ = r.findJob(spec)
			} else {
				bg, _ = r.lookupBgProc(spec)
			}
			if bg != nil && !bg.hidden {
				jobs = append(jobs, bg)
			}
		}
	}
	if !next && len(jobs) > 1 {
		// wait -p without -n waits for all of them; the last one is stored.
		for _, bg := range jobs[:len(jobs)-1] {
			var exit exitStatus
			if !waitDone(ctx, bg.done, &exit) {
				return exit
			}
			bg.hidden = true
		}
		jobs = jobs[len(jobs)-1:]
	}
	if len(jobs) == 0 {
		return exitStatus{code: 127}
	}
	cases := []reflect.SelectCase{{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ctx.Done())}}
	var wake chan struct{}
	if r.sigs != nil {
		wake = r.sigs.wake
	}
	cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(wake)})
	for _, bg := range jobs {
		cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(bg.done)})
	}
	var chosen int
	for {
		if sig, ok := r.trappedSignal(); ok {
			return exitStatus{code: uint8(128 + int(sig))}
		}
		if chosen, _, _ = reflect.Select(cases); chosen != 1 {
			break
		}
	}
	if sig, ok := r.trappedSignal(); ok {
		return exitStatus{code: uint8(128 + int(sig))} // the signal came first
	}
	if chosen == 0 {
		var exit exitStatus
		exit.fatal(ctx.Err())
		return exit
	}
	bg := jobs[chosen-2]
	bg.hidden = true
	if pidVar != "" {
		r.setVarString(pidVar, r.bgProcID(bg))
	}
	return *bg.exit
}

// callerBuiltin implements caller, which reports where the current function
// was called from: "line file", or "line function file" for caller N.
func (r *Runner) callerBuiltin(args []string) exitStatus {
	n, withFunc := 0, false
	if len(args) > 0 {
		var err error
		if n, err = strconv.Atoi(args[0]); err != nil || n < 0 {
			r.errf("caller: %s: invalid number\n", args[0])
			return exitStatus{code: 2}
		}
		withFunc = true
	}
	depth := len(r.funcStack)
	if n >= depth {
		return exitStatus{code: 1}
	}
	line := r.funcLines[depth-1-n]
	caller := "main"
	if i := depth - 2 - n; i >= 0 {
		caller = r.funcStack[i]
	}
	file := r.mainFile
	if i := depth - 2 - n; i >= 0 {
		file = r.funcFiles[i]
	}
	if file == "" {
		file = "main"
	}
	if withFunc {
		r.outf("%d %s %s\n", line, caller, file)
	} else {
		r.outf("%d %s\n", line, file)
	}
	return exitStatus{}
}
