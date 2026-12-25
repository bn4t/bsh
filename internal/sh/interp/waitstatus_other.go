// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

//go:build unix && !(darwin || dragonfly || freebsd || netbsd || openbsd)

package interp

import (
	"syscall"
)

// waitState decodes a wait4 status into whether the process stopped or was
// continued, and the stop signal.
func waitState(ws syscall.WaitStatus) (stopped, continued bool, sig syscall.Signal) {
	if ws.Stopped() {
		return true, false, ws.StopSignal()
	}
	return false, ws.Continued(), 0
}
