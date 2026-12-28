// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

//go:build !unix

package interp

type shellLimits struct{}

var startLimits *shellLimits

func (r *Runner) ulimitBuiltin(args []string) exitStatus {
	r.errf("ulimit: not supported on this system\n")
	return exitStatus{code: 1}
}
