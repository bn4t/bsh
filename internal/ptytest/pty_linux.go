package ptytest

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

// unlock lets programs use the other end of f, returning its path.
func unlock(f *os.File) (string, error) {
	var n uint32
	if err := ioctl(f, syscall.TIOCGPTN, unsafe.Pointer(&n)); err != nil {
		return "", err
	}
	var locked int32
	if err := ioctl(f, syscall.TIOCSPTLCK, unsafe.Pointer(&locked)); err != nil {
		return "", err
	}
	return fmt.Sprintf("/dev/pts/%d", n), nil
}
