// Package term is bsh's own terminal layer: raw mode, terminal size, key
// decoding, styles and display widths. It uses system calls directly.
package term

import (
	"syscall"
	"time"
	"unsafe"
)

// State is a saved terminal mode.
type State struct{ t syscall.Termios }

func ioctl(fd int, req uintptr, arg unsafe.Pointer) error {
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, uintptr(arg)); errno != 0 {
		return errno
	}
	return nil
}

func getTermios(fd int) (*syscall.Termios, error) {
	var t syscall.Termios
	if err := ioctl(fd, ioctlGetTermios, unsafe.Pointer(&t)); err != nil {
		return nil, err
	}
	return &t, nil
}

func setTermios(fd int, t *syscall.Termios) error {
	return ioctl(fd, ioctlSetTermios, unsafe.Pointer(t))
}

// SetForeground makes a process group the terminal's foreground job.
func SetForeground(fd, pgid int) error {
	pid := int32(pgid)
	return ioctl(fd, syscall.TIOCSPGRP, unsafe.Pointer(&pid))
}

// PollFd is a file descriptor for [Poll] to wait for, like C's struct pollfd.
type PollFd struct {
	Fd      int32
	Events  int16
	Revents int16
}

// PollIn is the event of input being available.
const PollIn = 0x1

// IsTerminal reports whether fd refers to a terminal.
func IsTerminal[FD ~int | ~uintptr](fd FD) bool {
	_, err := getTermios(int(fd))
	return err == nil
}

// GetState returns the current terminal mode.
func GetState(fd uintptr) (*State, error) {
	t, err := getTermios(int(fd))
	if err != nil {
		return nil, err
	}
	return &State{*t}, nil
}

// Restore sets a terminal mode saved earlier. Pending input is kept.
func Restore(fd uintptr, s *State) error {
	return setTermios(int(fd), &s.t)
}

// MakeRaw puts the terminal in the mode a line editor needs and returns the
// previous mode. Unlike a fully raw mode, output processing stays on, so
// that a newline printed by anything else still starts a new line.
func MakeRaw(fd uintptr) (*State, error) {
	old, err := GetState(fd)
	if err != nil {
		return nil, err
	}
	t := old.t
	t.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP | syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON
	t.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	t.Cflag &^= syscall.CSIZE | syscall.PARENB
	t.Cflag |= syscall.CS8
	t.Cc[syscall.VMIN] = 1
	t.Cc[syscall.VTIME] = 0
	if err := setTermios(int(fd), &t); err != nil {
		return nil, err
	}
	return old, nil
}

// GetSize returns the terminal's width and height in cells.
func GetSize(fd uintptr) (width, height int, err error) {
	var ws struct{ rows, cols, xpixel, ypixel uint16 }
	if err := ioctl(int(fd), syscall.TIOCGWINSZ, unsafe.Pointer(&ws)); err != nil {
		return 0, 0, err
	}
	return int(ws.cols), int(ws.rows), nil
}

// SetReadMode puts the terminal in the mode for the read builtin, returning the
// previous one: without echo for a silent one, and by character if it doesn't
// end with the line. Ctrl-C and the like work as usual.
func SetReadMode(fd uintptr, silent, chars bool) (*State, error) {
	old, err := GetState(fd)
	if err != nil {
		return nil, err
	}
	t := old.t
	t.Lflag |= syscall.ICANON | syscall.ISIG
	t.Iflag |= syscall.ICRNL
	if silent {
		t.Lflag &^= syscall.ECHO
	}
	if chars {
		t.Lflag &^= syscall.ICANON
		t.Cc[syscall.VMIN] = 1
		t.Cc[syscall.VTIME] = 0
	}
	if err := setTermios(int(fd), &t); err != nil {
		return nil, err
	}
	return old, nil
}

// ReadsLines reports whether reading from the terminal returns no more than
// a line at a time.
func ReadsLines(fd uintptr) bool {
	t, err := getTermios(int(fd))
	return err == nil && t.Lflag&syscall.ICANON != 0
}

// WaitInput waits for up to timeout milliseconds, or forever if it's negative,
// until any of up to two files can be read from, which includes their end. If it
// can't tell, it reports true, as reading will then return an error.
func WaitInput(timeout int, files ...uintptr) bool {
	var mem [2]PollFd
	fds := mem[:len(files)]
	for i, fd := range files {
		fds[i] = PollFd{Fd: int32(fd), Events: PollIn}
	}
	var start time.Time
	if timeout > 0 {
		start = time.Now()
	}
	for left := timeout; ; {
		n, err := Poll(fds, left)
		if err != syscall.EINTR {
			return n != 0 || err != nil
		}
		if timeout > 0 {
			left = max(timeout-int(time.Since(start).Milliseconds()), 0)
		}
	}
}

// InputSize returns how many bytes can be read from fd without waiting, or 0
// if that isn't known.
func InputSize(fd uintptr) int {
	var n int32
	if ioctl(int(fd), ioctlInputSize, unsafe.Pointer(&n)) != nil {
		return 0
	}
	return int(n)
}
