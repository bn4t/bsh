// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp

import (
	"os"
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

// startProcess starts a program, whose path is relative to attr.dir. Package
// os is fast on Linux, where it uses vfork.
func startProcess(path string, args []string, attr *procAttr) (*os.Process, error) {
	return forkProcess(path, args, attr)
}

// inheritsNofile is false as package os already gives programs the original
// limit on open files.
const inheritsNofile = false

// setrlimit sets a limit while programs start.
func setrlimit(resource int, lim *syscall.Rlimit) error { return setProcessLimit(resource, lim) }

// sigaction is a signal's action, as the kernel's struct sigaction.
type sigaction struct {
	handler uintptr
	rest    [7]uintptr // as much as any architecture needs
}

// setSigaction calls sigaction, which package os/signal doesn't offer.
func setSigaction(sig syscall.Signal, action, old *sigaction) bool {
	if strings.HasPrefix(runtime.GOARCH, "mips") {
		return false // which has it in another order
	}
	const sigsetSize = 8
	_, _, errno := syscall.RawSyscall6(syscall.SYS_RT_SIGACTION, uintptr(sig),
		uintptr(unsafe.Pointer(action)), uintptr(unsafe.Pointer(old)), sigsetSize, 0, 0)
	return errno == 0
}

// canIgnoreInPrograms is set if programs can be started with signals ignored
// which the shell itself does not ignore.
const canIgnoreInPrograms = true
