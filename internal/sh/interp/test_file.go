// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp

import (
	"context"
	"io/fs"
	"os"

	"github.com/bn4t/bsh/internal/sh/internal"
	"github.com/bn4t/bsh/internal/sh/syntax"
	"github.com/bn4t/bsh/internal/term"
)

// fileTest evaluates a unary test operator on a file, such as -f.
func (r *Runner) fileTest(ctx context.Context, op syntax.UnTestOperator, name string) bool {
	if res, ok := r.quickFileTest(op, name); ok {
		return res
	}
	access := AccessMode(0)
	switch op {
	case syntax.TsRead:
		access = AccessRead
	case syntax.TsWrite:
		access = AccessWrite
	case syntax.TsExec:
		access = AccessExec
	}
	if access != 0 {
		if _, ok := devFD(name); !ok {
			ctx := r.handlerCtx(ctx, handlerKindAccess, todoPos)
			return name != "" && r.accessHandler(ctx, r.testPath(name), access) == nil
		}
	}
	info, err := r.testStat(ctx, name, op != syntax.TsSmbLink)
	if err != nil {
		return false
	}
	mode := info.Mode()
	switch op {
	case syntax.TsExists:
		return true
	case syntax.TsRegFile:
		return mode.IsRegular()
	case syntax.TsDirect:
		return mode.IsDir()
	case syntax.TsCharSp:
		return mode&os.ModeCharDevice != 0
	case syntax.TsBlckSp:
		return mode&os.ModeDevice != 0 && mode&os.ModeCharDevice == 0
	case syntax.TsNmPipe:
		return mode&os.ModeNamedPipe != 0
	case syntax.TsSocket:
		return mode&os.ModeSocket != 0
	case syntax.TsSmbLink:
		return mode&os.ModeSymlink != 0
	case syntax.TsSticky:
		return mode&os.ModeSticky != 0
	case syntax.TsUIDSet:
		return mode&os.ModeSetuid != 0
	case syntax.TsGIDSet:
		return mode&os.ModeSetgid != 0
	case syntax.TsNoEmpty:
		return info.Size() > 0
	case syntax.TsModif:
		return info.ModTime().After(getAtime(info))
	case syntax.TsRead, syntax.TsWrite, syntax.TsExec:
		// An open file, whose path isn't known.
		return mode.Perm()&fs.FileMode(access*0o111) != 0
	case syntax.TsUsrOwn, syntax.TsGrpOwn:
		return r.unTestOwnOrGrp(op, info)
	default:
		// Should only happen if we forgot a case above.
		panic("unexpected unary test op: " + op.String())
	}
}

// quickFileTest is [Runner.fileTest] for most tests, with as few system calls
// and allocations as possible. It reports false as ok for others.
func (r *Runner) quickFileTest(op syntax.UnTestOperator, name string) (res, ok bool) {
	if !r.defaultFiles {
		return false, false
	}
	if name == "" {
		return false, true
	}
	if _, ok := devFD(name); ok {
		return false, false
	}
	return osFileTest(op, r.testPath(name))
}

// compareFiles evaluates -nt, -ot and -ef.
func (r *Runner) compareFiles(ctx context.Context, op syntax.BinTestOperator, x, y string) bool {
	if op == syntax.TsOlder {
		x, y = y, x // the mirror of -nt
	}
	info, err := r.testStat(ctx, x, true)
	if err != nil {
		return false
	}
	info2, err := r.testStat(ctx, y, true)
	if op == syntax.TsDevIno {
		return err == nil && os.SameFile(info, info2)
	}
	// A file which exists is newer than one which doesn't.
	return err != nil || info.ModTime().After(info2.ModTime())
}

func (r *Runner) testStat(ctx context.Context, name string, follow bool) (fs.FileInfo, error) {
	if name == "" {
		return nil, fs.ErrNotExist
	}
	if fd, ok := devFD(name); ok && follow {
		return r.statFD(fd)
	}
	if r.defaultFiles { // ctx may be nil
		if follow {
			return os.Stat(r.testPath(name))
		}
		return os.Lstat(r.testPath(name))
	}
	return r.statHandler(r.handlerCtx(ctx, handlerKindStat, todoPos), r.testPath(name), follow)
}

// testPath returns the path of a file to test. It isn't cleaned, as whether
// paths like file/, nodir/.. or link/.. exist is for the system to decide.
func (r *Runner) testPath(name string) string {
	if os.PathSeparator != '/' {
		return r.absPath(name)
	}
	if name[0] == '/' {
		return name
	}
	return r.Dir + internal.PathsFor(r.Dir).Separator() + name
}

// fdFile returns the file or stream behind a descriptor, or nil.
func (r *Runner) fdFile(n int) any {
	fd, ok := r.getFD(n)
	switch {
	case !ok:
		return nil
	case fd.r != nil:
		return fd.r
	}
	return fd.w
}

// statFD returns information on what a descriptor refers to.
func (r *Runner) statFD(n int) (fs.FileInfo, error) {
	switch f := r.fdFile(n).(type) {
	case nil:
		return nil, fs.ErrNotExist
	case interface{ Stat() (fs.FileInfo, error) }:
		return f.Stat()
	}
	return pipeInfo{}, nil
}

// pipeInfo describes a stream which isn't a file, like the output of a command
// substitution, for which other shells use a pipe.
type pipeInfo struct{ fs.FileInfo }

func (pipeInfo) Mode() fs.FileMode { return os.ModeNamedPipe | 0o600 }
func (pipeInfo) Size() int64       { return 0 }

// isTerminal implements -t.
func (r *Runner) isTerminal(fd int64) bool {
	if fd < 0 || fd > maxFD {
		return false
	}
	f := r.fdFile(int(fd))
	if f, ok := f.(*os.File); ok {
		// Getting the descriptor of other files affects reading from them.
		if info, err := f.Stat(); err != nil || info.Mode()&os.ModeCharDevice == 0 {
			return false
		}
	}
	if f, ok := f.(interface{ Fd() uintptr }); ok {
		// Support [os.File.Fd] methods such as the one on [*os.File].
		return term.IsTerminal(int(f.Fd()))
	}
	return false
}
