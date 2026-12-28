// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp

import (
	"os"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"unsafe"
)

// On macOS, programs are started with posix_spawn, which takes about half as
// long as the fork and exec that [os.StartProcess] uses: a fork has to set up
// a copy of the shell's memory, and gets slower the more of it there is.
//
// As in package syscall, libc is called via trampolines in assembly.

//go:cgo_import_dynamic libc_posix_spawn posix_spawn "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawn_file_actions_init posix_spawn_file_actions_init "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawn_file_actions_destroy posix_spawn_file_actions_destroy "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawn_file_actions_adddup2 posix_spawn_file_actions_adddup2 "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawn_file_actions_addinherit_np posix_spawn_file_actions_addinherit_np "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawn_file_actions_addclose posix_spawn_file_actions_addclose "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawn_file_actions_addchdir_np posix_spawn_file_actions_addchdir_np "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawn_file_actions_addfchdir_np posix_spawn_file_actions_addfchdir_np "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawnattr_init posix_spawnattr_init "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawnattr_destroy posix_spawnattr_destroy "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawnattr_setflags posix_spawnattr_setflags "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawnattr_setpgroup posix_spawnattr_setpgroup "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawnattr_setsigdefault posix_spawnattr_setsigdefault "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_setrlimit setrlimit "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_sigaction sigaction "/usr/lib/libSystem.B.dylib"

var (
	libc_posix_spawn_addr,
	libc_posix_spawn_file_actions_init_addr,
	libc_posix_spawn_file_actions_destroy_addr,
	libc_posix_spawn_file_actions_adddup2_addr,
	libc_posix_spawn_file_actions_addinherit_np_addr,
	libc_posix_spawn_file_actions_addclose_addr,
	libc_posix_spawn_file_actions_addchdir_np_addr,
	libc_posix_spawn_file_actions_addfchdir_np_addr,
	libc_posix_spawnattr_init_addr,
	libc_posix_spawnattr_destroy_addr,
	libc_posix_spawnattr_setflags_addr,
	libc_posix_spawnattr_setpgroup_addr,
	libc_posix_spawnattr_setsigdefault_addr,
	libc_setrlimit_addr,
	libc_sigaction_addr uintptr
)

//go:linkname syscall_syscall6 syscall.syscall6
func syscall_syscall6(fn, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err syscall.Errno)

const (
	spawnSetpgroup      = 0x0002
	spawnSetSigDefault  = 0x0004
	spawnStartSuspended = 0x0080
	spawnCloexecDefault = 0x4000
)

// spawnCall is a call of posix_spawn.
type spawnCall struct {
	actions uintptr // a posix_spawn_file_actions_t
	attrs   uintptr // a posix_spawnattr_t
	sigs    uint32  // a sigset_t
	pid     int32
	err     error // the first one
}

// newSpawnCall allocates a call on the heap, whose memory never moves, unlike
// the stack, as libc is given its address as an integer.
//
//go:noinline
func newSpawnCall() *spawnCall {
	c := new(spawnCall)
	c.do(libc_posix_spawn_file_actions_init_addr, c.actionsAddr())
	if c.err == nil {
		c.do(libc_posix_spawnattr_init_addr, c.attrsAddr())
	}
	return c
}

func (c *spawnCall) actionsAddr() uintptr { return uintptr(unsafe.Pointer(&c.actions)) }
func (c *spawnCall) attrsAddr() uintptr   { return uintptr(unsafe.Pointer(&c.attrs)) }

// do calls a function of the posix_spawn family, which return an error
// number, unless an earlier call failed. The caller keeps alive whatever the
// arguments point to.
func (c *spawnCall) do(fn uintptr, args ...uintptr) {
	if c.err != nil {
		return
	}
	var a [6]uintptr
	copy(a[:], args)
	if r, _, _ := syscall_syscall6(fn, a[0], a[1], a[2], a[3], a[4], a[5]); int32(r) != 0 {
		c.err = syscall.Errno(uint32(r))
	}
}

// free releases what libc allocated.
func (c *spawnCall) free() {
	c.err = nil
	if c.actions != 0 {
		c.do(libc_posix_spawn_file_actions_destroy_addr, c.actionsAddr())
	}
	if c.attrs != 0 {
		c.do(libc_posix_spawnattr_destroy_addr, c.attrsAddr())
	}
	runtime.KeepAlive(c)
}

// startProcess starts a program, whose path is relative to attr.dir.
func startProcess(path string, args []string, attr *procAttr) (*os.Process, error) {
	strs, err := cStrings([]string{path, attr.dir}, args, attr.env)
	if err != nil {
		return nil, err
	}
	argv := strs[3:] // after the path, the directory and a nil
	envv := argv[len(args)+1:]

	c := newSpawnCall()
	defer c.free()
	// Only inherit the descriptors given below. Without a flag for this,
	// starting a program must wait for any other goroutine which is between
	// opening a pipe and marking it as close-on-exec.
	flags := uintptr(spawnCloexecDefault)
	if attr.pgid >= 0 {
		flags |= spawnSetpgroup
		c.do(libc_posix_spawnattr_setpgroup_addr, c.attrsAddr(), uintptr(attr.pgid))
	}
	if attr.defaults != 0 {
		flags |= spawnSetSigDefault
		c.sigs = uint32(attr.defaults >> 1) // whose first bit is signal 1
		c.do(libc_posix_spawnattr_setsigdefault_addr, c.attrsAddr(), uintptr(unsafe.Pointer(&c.sigs)))
	}
	if attr.foreground != nil {
		flags |= spawnStartSuspended
	}
	c.do(libc_posix_spawnattr_setflags_addr, c.attrsAddr(), flags)
	if attr.dirFile != nil {
		c.do(libc_posix_spawn_file_actions_addfchdir_np_addr, c.actionsAddr(), attr.dirFile.Fd())
	} else if attr.dir != "" {
		c.do(libc_posix_spawn_file_actions_addchdir_np_addr, c.actionsAddr(), uintptr(unsafe.Pointer(strs[1])))
	}
	c.addFiles(attr.files)
	c.do(libc_posix_spawn_addr, uintptr(unsafe.Pointer(&c.pid)), uintptr(unsafe.Pointer(strs[0])),
		c.actionsAddr(), c.attrsAddr(), uintptr(unsafe.Pointer(&argv[0])), uintptr(unsafe.Pointer(&envv[0])))
	runtime.KeepAlive(strs)
	runtime.KeepAlive(attr) // with its files
	if c.err != nil {
		return nil, c.err
	}
	pid := int(c.pid)
	if attr.foreground != nil {
		// It only runs once its process group owns the terminal, which
		// takes until the group exists.
		attr.foreground(pid)
		_ = syscall.Kill(pid, syscall.SIGCONT)
	}
	return os.FindProcess(pid) // which never fails
}

// addFiles makes files[i] the program's descriptor i.
func (c *spawnCall) addFiles(files []*os.File) {
	actions := c.actionsAddr()
	fds := make([]int, len(files))
	for i, f := range files {
		fds[i] = -1
		if f != nil {
			fds[i] = int(f.Fd()) // -1 if it was closed
		}
	}
	// First move those which would be overwritten before they are used out
	// of the way.
	var moved []int
	next := len(fds)
	for i, fd := range fds {
		if fd < 0 || fd >= i {
			continue
		}
		for slices.Contains(fds, next) {
			next++
		}
		c.do(libc_posix_spawn_file_actions_adddup2_addr, actions, uintptr(fd), uintptr(next))
		fds[i] = next
		moved = append(moved, next)
		next++
	}
	for i, fd := range fds {
		switch {
		case fd == i: // where dup2 would do nothing
			c.do(libc_posix_spawn_file_actions_addinherit_np_addr, actions, uintptr(fd))
		case fd >= 0:
			c.do(libc_posix_spawn_file_actions_adddup2_addr, actions, uintptr(fd), uintptr(i))
		}
	}
	for _, fd := range moved {
		c.do(libc_posix_spawn_file_actions_addclose_addr, actions, uintptr(fd))
	}
}

// cStrings converts lists of strings to C's, each ending with a nil pointer.
// Like in [newSpawnCall], the memory never moves.
//
//go:noinline
func cStrings(lists ...[]string) ([]*byte, error) {
	size, n := 0, 0
	for _, list := range lists {
		for _, s := range list {
			if strings.IndexByte(s, 0) >= 0 {
				return nil, syscall.EINVAL
			}
			size += len(s) + 1
		}
		n += len(list) + 1
	}
	buf := make([]byte, 0, size) // which is all of them
	ptrs := make([]*byte, 0, n)
	for _, list := range lists {
		for _, s := range list {
			start := len(buf)
			buf = append(append(buf, s...), 0)
			ptrs = append(ptrs, &buf[start])
		}
		ptrs = append(ptrs, nil)
	}
	return ptrs, nil
}

// inheritsNofile is set as programs inherit the limit on open files which Go
// raised for the shell itself, unless started by package os.
const inheritsNofile = true

// setrlimit sets a limit while programs start. Unlike [syscall.Setrlimit], it
// does not keep [os.StartProcess] from restoring the original one on open files.
func setrlimit(resource int, lim *syscall.Rlimit) error {
	if r, _, errno := syscall_syscall6(libc_setrlimit_addr, uintptr(resource), uintptr(unsafe.Pointer(lim)), 0, 0, 0, 0); int32(r) != 0 {
		return errno
	}
	return nil
}

// sigaction is a signal's action, as libc's struct sigaction.
type sigaction struct {
	handler uintptr
	mask    uint32
	flags   int32
}

// setSigaction calls sigaction, which package os/signal doesn't offer.
func setSigaction(sig syscall.Signal, action, old *sigaction) bool {
	r, _, _ := syscall_syscall6(libc_sigaction_addr, uintptr(sig), uintptr(unsafe.Pointer(action)), uintptr(unsafe.Pointer(old)), 0, 0, 0)
	return int32(r) == 0
}

// canIgnoreInPrograms is set if programs can be started with signals ignored
// which the shell itself does not ignore.
const canIgnoreInPrograms = true
