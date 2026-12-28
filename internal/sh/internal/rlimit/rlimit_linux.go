// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

//go:build amd64 || arm64

package rlimit

import (
	"runtime"
	"unsafe"
)

//go:linkname rawSyscall6 syscall.RawSyscall6
func rawSyscall6(trap, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2, errno uintptr)

func nofile() uint64 {
	const rlimitNofile = 7
	prlimit64 := uintptr(302)
	if runtime.GOARCH == "arm64" {
		prlimit64 = 261
	}
	var lim struct{ cur, max uint64 }
	if _, _, errno := rawSyscall6(prlimit64, 0, rlimitNofile, 0, uintptr(unsafe.Pointer(&lim)), 0, 0); errno != 0 {
		return 0
	}
	return lim.cur
}
