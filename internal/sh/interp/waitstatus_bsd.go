// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package interp

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// waitState decodes a wait4 status into whether the process stopped or was
// continued, and the stop signal.
//
// Go's WaitStatus methods get this wrong on BSD systems: they take a stop by
// SIGSTOP for a continue, as they test the stop signal against SIGSTOP where
// <sys/wait.h> tests it against SIGCONT (WIFCONTINUED reports 0x13 << 8 | 0x7f).
func waitState(ws unix.WaitStatus) (stopped, continued bool, sig syscall.Signal) {
	if ws&0x7f != 0x7f {
		return false, false, 0
	}
	sig = syscall.Signal(ws >> 8 & 0xff)
	if sig == unix.SIGCONT {
		return false, true, 0
	}
	return true, false, sig
}
