// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

//go:build unix && !darwin && !linux

package interp

import (
	"os"
	"syscall"
)

// startProcess starts a program, whose path is relative to attr.dir. Package
// os is fast where it can use vfork, like on Linux.
func startProcess(path string, args []string, attr *procAttr) (*os.Process, error) {
	return forkProcess(path, args, attr)
}

// inheritsNofile is false as package os already gives programs the original
// limit on open files.
const inheritsNofile = false

// setrlimit sets a limit while programs start.
func setrlimit(resource int, lim *syscall.Rlimit) error { return setProcessLimit(resource, lim) }

type sigaction struct{ handler uintptr }

func setSigaction(sig syscall.Signal, action, old *sigaction) bool { return false }

// canIgnoreInPrograms is set if programs can be started with signals ignored
// which the shell itself does not ignore.
const canIgnoreInPrograms = false
