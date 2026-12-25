package ptytest

import (
	"bytes"
	"os"
	"syscall"
	"unsafe"
)

// unlock lets programs use the other end of f, returning its path.
func unlock(f *os.File) (string, error) {
	var name [128]byte
	if err := ioctl(f, syscall.TIOCPTYGNAME, unsafe.Pointer(&name)); err != nil {
		return "", err
	}
	if err := ioctl(f, syscall.TIOCPTYGRANT, nil); err != nil {
		return "", err
	}
	if err := ioctl(f, syscall.TIOCPTYUNLK, nil); err != nil {
		return "", err
	}
	path, _, _ := bytes.Cut(name[:], []byte{0})
	return string(path), nil
}
