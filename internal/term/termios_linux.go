//go:build linux

package term

import (
	"syscall"
	"unsafe"
)

const (
	ioctlGetTermios = syscall.TCGETS
	ioctlSetTermios = syscall.TCSETS
	ioctlInputSize  = syscall.TIOCINQ
)

// Poll waits for up to timeout milliseconds, or forever if it's negative, for
// input on any of fds, returning how many have any.
func Poll(fds []PollFd, timeout int) (int, error) {
	// Newer architectures don't have the poll system call.
	var ts *syscall.Timespec
	if timeout >= 0 {
		t := syscall.NsecToTimespec(int64(timeout) * 1e6)
		ts = &t
	}
	n, _, errno := syscall.Syscall6(syscall.SYS_PPOLL, uintptr(unsafe.Pointer(&fds[0])), uintptr(len(fds)),
		uintptr(unsafe.Pointer(ts)), 0, 0, 0)
	if errno != 0 {
		return 0, errno
	}
	return int(n), nil
}
