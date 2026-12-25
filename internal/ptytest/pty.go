//go:build darwin || linux

// Package ptytest runs programs in a pseudo-terminal, for tests.
package ptytest

import (
	"os"
	"os/exec"
	"syscall"
	"unsafe"
)

func ioctl(f *os.File, req uintptr, arg unsafe.Pointer) error {
	c, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var errno syscall.Errno
	if err := c.Control(func(fd uintptr) {
		_, _, errno = syscall.Syscall(syscall.SYS_IOCTL, fd, req, uintptr(arg))
	}); err != nil {
		return err
	}
	if errno != 0 {
		return errno
	}
	return nil
}

// Open returns both ends of a new pseudo-terminal: the one that a terminal
// emulator uses, and the one that programs use.
func Open() (primary, secondary *os.File, err error) {
	primary, err = os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		return nil, nil, err
	}
	name, err := unlock(primary)
	if err == nil {
		secondary, err = os.OpenFile(name, os.O_RDWR|syscall.O_NOCTTY, 0)
	}
	if err != nil {
		primary.Close()
		return nil, nil, err
	}
	return primary, secondary, nil
}

// SetSize sets the size of a terminal in cells.
func SetSize(f *os.File, rows, cols int) error {
	size := [4]uint16{uint16(rows), uint16(cols)}
	return ioctl(f, syscall.TIOCSWINSZ, unsafe.Pointer(&size))
}

// Start starts a command in a new session with a pseudo-terminal, returning
// the end that a terminal emulator uses.
func Start(cmd *exec.Cmd, rows, cols int) (*os.File, error) {
	primary, secondary, err := Open()
	if err != nil {
		return nil, err
	}
	defer secondary.Close()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = secondary, secondary, secondary
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err = SetSize(primary, rows, cols); err == nil {
		err = cmd.Start()
	}
	if err != nil {
		primary.Close()
		return nil, err
	}
	return primary, nil
}
