// Copyright (c) 2017, Andrey Nering <andrey.nering@gmail.com>
// See LICENSE for licensing information

//go:build unix

package interp

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"syscall"
	"unsafe"

	"github.com/bn4t/bsh/internal/sh/syntax"
)

func mkfifo(path string, mode uint32) error {
	// Not with the umask of a shell which starts a program.
	inherited.enter(inheritedAttrs{umask: 0o077})
	defer inherited.leave()
	return syscall.Mkfifo(path, mode)
}

// defaultAccess is similar to checking the permission bits from [io/fs.FileInfo],
// but it also takes into account the current user's role.
func defaultAccess(ctx context.Context, path string, mode AccessMode) error {
	return syscall.Access(path, uint32(mode))
}

// osFileTest implements [Runner.quickFileTest].
func osFileTest(op syntax.UnTestOperator, path string) (res, ok bool) {
	switch op {
	case syntax.TsRead:
		return syscall.Access(path, uint32(AccessRead)) == nil, true
	case syntax.TsWrite:
		return syscall.Access(path, uint32(AccessWrite)) == nil, true
	case syntax.TsExec:
		return syscall.Access(path, uint32(AccessExec)) == nil, true
	case syntax.TsModif:
		return false, false // the times' fields differ between systems
	}
	stat := syscall.Stat
	if op == syntax.TsSmbLink {
		stat = syscall.Lstat
	}
	var st syscall.Stat_t
	err := stat(path, &st)
	for err == syscall.EINTR {
		err = stat(path, &st) // like the os package
	}
	if err != nil {
		return false, true
	}
	mode := uint32(st.Mode)
	switch op {
	case syntax.TsExists:
		return true, true
	case syntax.TsRegFile:
		return mode&syscall.S_IFMT == syscall.S_IFREG, true
	case syntax.TsDirect:
		return mode&syscall.S_IFMT == syscall.S_IFDIR, true
	case syntax.TsCharSp:
		return mode&syscall.S_IFMT == syscall.S_IFCHR, true
	case syntax.TsBlckSp:
		return mode&syscall.S_IFMT == syscall.S_IFBLK, true
	case syntax.TsNmPipe:
		return mode&syscall.S_IFMT == syscall.S_IFIFO, true
	case syntax.TsSocket:
		return mode&syscall.S_IFMT == syscall.S_IFSOCK, true
	case syntax.TsSmbLink:
		return mode&syscall.S_IFMT == syscall.S_IFLNK, true
	case syntax.TsSticky:
		return mode&syscall.S_ISVTX != 0, true
	case syntax.TsUIDSet:
		return mode&syscall.S_ISUID != 0, true
	case syntax.TsGIDSet:
		return mode&syscall.S_ISGID != 0, true
	case syntax.TsNoEmpty:
		return st.Size > 0, true
	case syntax.TsUsrOwn:
		return int64(st.Uid) == int64(syscall.Geteuid()), true
	case syntax.TsGrpOwn:
		return int64(st.Gid) == int64(syscall.Getegid()), true
	}
	return false, false
}

// unTestOwnOrGrp implements the -O and -G unary tests, reporting false if
// the owner isn't known.
func (r *Runner) unTestOwnOrGrp(op syntax.UnTestOperator, info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	if op == syntax.TsUsrOwn {
		return int64(st.Uid) == int64(syscall.Geteuid())
	}
	return int64(st.Gid) == int64(syscall.Getegid())
}

// docFile returns a file to read a here-document from, for programs. It is a
// pipe, which holds all of it already unless it is large; written reports that.
func docFile(doc string) (f stdinFile, written bool, err error) {
	var p [2]int
	syscall.ForkLock.RLock()
	err = syscall.Pipe(p[:])
	if err == nil {
		syscall.CloseOnExec(p[0])
		syscall.CloseOnExec(p[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, false, os.NewSyscallError("pipe", err)
	}
	pr := os.NewFile(uintptr(p[0]), "here-document")
	syscall.SetNonblock(p[1], true)
	n := 0
	if doc != "" {
		n, _ = syscall.Write(p[1], unsafe.Slice(unsafe.StringData(doc), len(doc)))
	}
	if n == len(doc) {
		syscall.Close(p[1])
		return pr, true, nil
	}
	// The rest has to wait until something reads what is there.
	pw := os.NewFile(uintptr(p[1]), "here-document")
	go func() {
		io.WriteString(pw, doc[max(n, 0):])
		pw.Close()
	}()
	return pr, false, nil
}

type waitStatus = syscall.WaitStatus

// isENOEXEC reports whether the kernel refused to execute a file
// with ENOEXEC, e.g. a script without a shebang line.
func isENOEXEC(err error) bool { return errors.Is(err, syscall.ENOEXEC) }
