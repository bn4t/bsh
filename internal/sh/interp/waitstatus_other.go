// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

//go:build unix && !(darwin || dragonfly || freebsd || netbsd || openbsd)

package interp

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// waitState decodes a wait4 status into whether the process stopped or was
// continued, and the stop signal.
func waitState(ws unix.WaitStatus) (stopped, continued bool, sig syscall.Signal) {
	if ws.Stopped() {
		return true, false, ws.StopSignal()
	}
	return false, ws.Continued(), 0
}
