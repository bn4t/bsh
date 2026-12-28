//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package term

import (
	"syscall"
	"unsafe"
)

const (
	ioctlGetTermios = syscall.TIOCGETA
	ioctlSetTermios = syscall.TIOCSETA
	ioctlInputSize  = 0x4004667f // FIONREAD
)

// Poll waits for up to timeout milliseconds, or forever if it's negative, for
// input on any of fds, returning how many have any.
func Poll(fds []PollFd, timeout int) (int, error) {
	// macOS' poll doesn't support /dev/tty, and doesn't notice when a named
	// pipe has no writer anymore. Its select does.
	var set syscall.FdSet
	bits := unsafe.Slice((*byte)(unsafe.Pointer(&set)), unsafe.Sizeof(set))
	size := 0
	for _, fd := range fds {
		if fd.Fd < 0 || int(fd.Fd)/8 >= len(bits) {
			return poll(fds, timeout)
		}
		bits[fd.Fd/8] |= 1 << (fd.Fd % 8)
		size = max(size, int(fd.Fd)+1)
	}
	var limit *syscall.Timeval
	if timeout >= 0 {
		t := syscall.NsecToTimeval(int64(timeout) * 1e6)
		limit = &t
	}
	if err := syscall.Select(size, &set, nil, nil, limit); err != nil {
		return 0, err
	}
	n := 0
	for i, fd := range fds {
		fds[i].Revents = 0
		if bits[fd.Fd/8]&(1<<(fd.Fd%8)) != 0 {
			fds[i].Revents = PollIn
			n++
		}
	}
	return n, nil
}

func poll(fds []PollFd, timeout int) (int, error) {
	n, _, errno := syscall.Syscall(syscall.SYS_POLL, uintptr(unsafe.Pointer(&fds[0])), uintptr(len(fds)), uintptr(timeout))
	if errno != 0 {
		return 0, errno
	}
	return int(n), nil
}
