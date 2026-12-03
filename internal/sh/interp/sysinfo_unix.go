// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

//go:build unix

package interp

import (
	"runtime"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// osType returns bash's OSTYPE, like "darwin27.2.0" or "linux-gnu".
func osType() string {
	if runtime.GOOS == "linux" {
		return "linux-gnu"
	}
	var u unix.Utsname
	if err := unix.Uname(&u); err == nil {
		return runtime.GOOS + unix.ByteSliceToString(u.Release[:])
	}
	return runtime.GOOS
}

// cpuTimes returns the user and system CPU time of the shell and of its
// finished children, for the times builtin.
func cpuTimes() (selfUser, selfSys, childUser, childSys time.Duration) {
	var self, children syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &self)
	_ = syscall.Getrusage(syscall.RUSAGE_CHILDREN, &children)
	tv := func(t syscall.Timeval) time.Duration { return time.Duration(t.Nano()) }
	return tv(self.Utime), tv(self.Stime), tv(children.Utime), tv(children.Stime)
}
