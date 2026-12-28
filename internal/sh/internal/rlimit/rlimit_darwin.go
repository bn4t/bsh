// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package rlimit

import "unsafe"

//go:cgo_import_dynamic libc_getrlimit getrlimit "/usr/lib/libSystem.B.dylib"

var libc_getrlimit_addr uintptr

//go:linkname syscall6 syscall.syscall6
func syscall6(fn, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2, errno uintptr)

func nofile() uint64 {
	const rlimitNofile = 8
	var lim struct{ cur, max uint64 }
	if _, _, errno := syscall6(libc_getrlimit_addr, rlimitNofile, uintptr(unsafe.Pointer(&lim)), 0, 0, 0, 0); errno != 0 {
		return 0
	}
	return lim.cur
}
