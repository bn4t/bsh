//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package term

import (
	"syscall"
	"unsafe"
)

const (
	ioctlGetTermios = syscall.TIOCGETA
	ioctlSetTermios = syscall.TIOCSETA
)

// Poll waits for up to timeout milliseconds, or forever if it's negative, for
// events on any of fds, returning how many have any.
func Poll(fds []PollFd, timeout int) (int, error) {
	n, _, errno := syscall.Syscall(syscall.SYS_POLL, uintptr(unsafe.Pointer(&fds[0])), uintptr(len(fds)), uintptr(timeout))
	if errno != 0 {
		return 0, errno
	}
	return int(n), nil
}
