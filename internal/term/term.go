// Package term is bsh's own terminal layer: raw mode, terminal size, key
// decoding, styles and display widths. It uses system calls directly.
package term

import (
	"io"
	"syscall"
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

// ReadPassword reads a line from the terminal without echoing it, for
// read -s. The trailing newline is not included.
func ReadPassword[FD ~int | ~uintptr](fd FD) ([]byte, error) {
	old, err := GetState(uintptr(fd))
	if err != nil {
		return nil, err
	}
	t := old.t
	t.Lflag &^= syscall.ECHO
	t.Lflag |= syscall.ICANON | syscall.ISIG
	t.Iflag |= syscall.ICRNL
	if err := setTermios(int(fd), &t); err != nil {
		return nil, err
	}
	defer Restore(uintptr(fd), old)
	var line []byte
	var b [1]byte
	for {
		n, err := syscall.Read(int(fd), b[:])
		if n == 1 {
			if b[0] == '\n' {
				return line, nil
			}
			line = append(line, b[0])
			continue
		}
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return line, err
		}
		if len(line) == 0 {
			return nil, io.EOF
		}
		return line, nil
	}
}
