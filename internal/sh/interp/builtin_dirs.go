// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// physicalDir returns the current directory without any symbolic links.
func (r *Runner) physicalDir() (string, error) {
	return filepath.EvalSymlinks(r.Dir)
}

// pwdBuiltin implements pwd [-LP].
func (r *Runner) pwdBuiltin(args []string) exitStatus {
	physical := r.opts[optPhysical]
	fp := flagParser{remaining: args}
	for fp.more() {
		switch flag := fp.flag(); flag {
		case "-L":
			physical = false
		case "-P":
			physical = true
		default:
			return r.badOption("pwd", flag)
		}
	}
	dir := r.Dir
	if physical {
		var err error
		if dir, err = r.physicalDir(); err != nil {
			r.errf("pwd: error retrieving current directory: %s\n", ErrText(err))
			return exitStatus{code: 1}
		}
	}
	r.out(dir + "\n")
	return exitStatus{}
}

// cdBuiltin implements cd [-L|[-P [-e]]] [-@] [dir], also for pushd, which
// name tells.
func (r *Runner) cdBuiltin(ctx context.Context, name string, args []string) (exit exitStatus) {
	physical := r.opts[optPhysical]
	for len(args) > 0 && len(args[0]) > 1 && args[0][0] == '-' {
		flags := args[0][1:]
		args = args[1:]
		if flags == "-" {
			break
		}
		for _, flag := range []byte(flags) {
			switch flag {
			case 'L':
				physical = false
			case 'P':
				physical = true
			case 'e', '@':
			default:
				return r.badOption("cd", "-"+string(flag))
			}
		}
	}
	fail := func(format string, args ...any) exitStatus {
		r.errf(name+": "+format+"\n", args...)
		return exitStatus{code: 1}
	}
	path, show := "", ""
	switch len(args) {
	case 0:
		home := r.lookupVar("HOME")
		if !home.IsSet() {
			return fail("HOME not set")
		}
		if path = home.String(); path == "" {
			return exit
		}
	case 1:
		path = args[0]
		if path == "-" {
			old := r.lookupVar("OLDPWD")
			if !old.IsSet() {
				return fail("OLDPWD not set")
			}
			if path = old.String(); path == "" {
				r.out("\n")
				return exit
			}
			show = path
		} else if found, ok := r.searchCDPath(ctx, path); ok {
			path = found
			if !filepath.IsAbs(found) {
				found = r.absPath(found)
			}
			show = found // like bash, show where CDPATH led
		}
	default:
		fail("too many arguments")
		if exit.code = 1; name == "cd" {
			exit.code = 2
		}
		return exit
	}
	dir, err := r.checkDir(ctx, path, physical)
	if err != nil {
		vr := r.lookupVar(path)
		if len(args) == 0 || !r.shopt("cdable_vars") || !vr.IsSet() || vr.String() == "" {
			return fail("%v", err)
		}
		if dir, err = r.checkDir(ctx, vr.String(), physical); err != nil {
			return fail("%v", err)
		}
		show = dir
	}
	if show != "" {
		r.out(show + "\n")
	}
	exit.oneIf(r.setDir(dir) != nil)
	return exit
}

// searchCDPath looks a relative directory up in CDPATH, like bash. It
// reports false if CDPATH doesn't apply or has no match, or if the match is
// due to an empty element.
func (r *Runner) searchCDPath(ctx context.Context, path string) (string, bool) {
	cdpath := r.envGet("CDPATH")
	if cdpath == "" || filepath.IsAbs(path) || path == "." || path == ".." ||
		strings.HasPrefix(path, "./") || strings.HasPrefix(path, "../") {
		return "", false
	}
	for base := range strings.SplitSeq(cdpath, ":") {
		cand := path
		if base != "" {
			cand = filepath.Join(base, path)
		}
		if _, err := r.checkDir(ctx, cand, false); err == nil {
			return cand, base != ""
		}
	}
	return "", false
}

// checkDir resolves path to an absolute directory which can be changed to.
func (r *Runner) checkDir(ctx context.Context, path string, physical bool) (string, error) {
	if path == "" {
		return "", errors.New("null directory")
	}
	// Worded like bash's errors, which name the path first.
	notFound := func() (string, error) {
		return "", fmt.Errorf("%s: No such file or directory", path)
	}
	apath := r.absPath(path)
	switch {
	case physical:
		// Here .. is the parent of where a symbolic link leads to.
		full := path
		if !filepath.IsAbs(path) {
			dir, err := r.physicalDir()
			if err != nil {
				return notFound()
			}
			full = dir + "/" + path
		}
		if real, err := filepath.EvalSymlinks(full); err == nil {
			apath = real
		} else {
			apath = full // which fails below
		}
	case path == ".":
		return apath, nil // even if it was removed
	default:
		// a/.. is only valid if there is an a, though the kernel isn't asked.
		for i := 1; i < len(path); i++ {
			if strings.HasPrefix(path[i:], "/..") && (i+3 == len(path) || path[i+3] == '/') {
				if info, err := r.stat(ctx, r.absPath(path[:i])); err != nil || !info.IsDir() {
					return notFound()
				}
			}
		}
	}
	if info, err := r.stat(ctx, apath); err != nil {
		return notFound()
	} else if !info.IsDir() {
		return "", fmt.Errorf("%s: Not a directory", path)
	}
	if r.access(ctx, apath, AccessExec) != nil {
		return "", fmt.Errorf("%s: Permission denied", path)
	}
	return apath, nil
}

// setDir changes the current directory, along with PWD and OLDPWD. It only
// fails if one of them can't be set.
func (r *Runner) setDir(path string) error {
	old := r.Dir
	r.Dir = path
	r.dirStack[len(r.dirStack)-1] = path
	err := r.setVarString("OLDPWD", old)
	if err2 := r.setVarString("PWD", path); err2 != nil {
		err = err2
	}
	return err
}

// stackIndex parses an operand of pushd, popd and dirs like +N or -N, which
// counts the directory stack from either end. It returns the index in
// r.dirStack, or else the exit status.
func (r *Runner) stackIndex(name, arg string) (int, exitStatus, bool) {
	n, err := strconv.Atoi(arg[1:])
	if err != nil && arg[0] == '-' {
		return 0, r.badOption(name, arg), false
	} else if err != nil {
		r.errf("%s: %s: invalid number\n", name, arg)
		r.usage(name)
		return 0, exitStatus{code: 2}, false
	}
	if arg[0] == '+' { // from the top, which is the last one
		n = len(r.dirStack) - 1 - n
	}
	if n < 0 || n >= len(r.dirStack) {
		if len(r.dirStack) == 1 && name != "dirs" {
			r.errf("%s: directory stack empty\n", name)
		} else {
			r.errf("%s: %s: directory stack index out of range\n", name, arg)
		}
		return 0, exitStatus{code: 1}, false
	}
	return n, exitStatus{}, true
}

// tildeDir abbreviates the home directory as ~, as bash lists directories.
func (r *Runner) tildeDir(dir string) string {
	home := r.envGet("HOME")
	if rest, ok := strings.CutPrefix(dir, home); ok && len(home) > 1 && (rest == "" || rest[0] == '/') {
		return "~" + rest
	}
	return dir
}

// dirsBuiltin implements dirs [-clpv] [+N] [-N].
func (r *Runner) dirsBuiltin(args []string) exitStatus {
	defer r.holdOutput()()
	long, perLine, numbered, clearAll := false, false, false, false
	index := -1
args:
	for _, arg := range args {
		switch arg {
		case "--":
			break args
		case "-l":
			long = true
		case "-c":
			clearAll = true
		case "-v":
			perLine, numbered = true, true
		case "-p":
			perLine = true
		default:
			if arg == "" || arg[0] != '+' && arg[0] != '-' {
				return r.badOption("dirs", arg)
			}
			n, exit, ok := r.stackIndex("dirs", arg)
			if !ok {
				return exit
			}
			index = n
		}
	}
	if clearAll {
		r.dirStack = append(r.dirBootstrap[:0], r.Dir)
		return exitStatus{}
	}
	top := len(r.dirStack) - 1
	show := func(i int) {
		if numbered {
			r.outf("%2d  ", top-i)
		}
		if dir := r.dirStack[i]; long {
			r.out(dir)
		} else {
			r.out(r.tildeDir(dir))
		}
	}
	if index >= 0 {
		show(index)
	} else {
		for i := top; i >= 0; i-- {
			if perLine && i < top {
				r.out("\n")
			} else if i < top {
				r.out(" ")
			}
			show(i)
		}
	}
	r.out("\n")
	return exitStatus{}
}

// pushdBuiltin implements pushd [-n] [+N | -N | dir].
func (r *Runner) pushdBuiltin(ctx context.Context, args []string) exitStatus {
	top := len(r.dirStack) - 1
	if len(args) == 0 {
		if top == 0 {
			r.errf("pushd: no other directory\n")
			return exitStatus{code: 1}
		}
		old := r.Dir
		if exit := r.changeDir(ctx, "pushd", r.dirStack[top-1]); exit.code != 0 {
			return exit
		}
		r.dirStack[top-1] = old
		return r.dirsBuiltin(nil)
	}
	change := true
	index := -1
flags:
	for len(args) > 0 {
		arg := args[0]
		switch {
		case arg == "-n":
			change = false
		case arg == "--":
			args = args[1:]
			break flags
		case arg == "" || arg == "-" || arg[0] != '-' && arg[0] != '+':
			break flags
		default:
			n, exit, ok := r.stackIndex("pushd", arg)
			if !ok {
				return exit
			}
			index = n
		}
		args = args[1:]
	}
	switch {
	case index >= 0:
		// Rotate the stack, so that the directory at index gets to the top.
		stack := slices.Concat(r.dirStack[index+1:], r.dirStack[:index+1])
		if !change {
			r.dirStack = stack
			r.dirStack[top] = r.Dir
			return exitStatus{}
		}
		if exit := r.changeDir(ctx, "pushd", stack[top]); exit.code != 0 {
			return exit
		}
		r.dirStack = stack
	case len(args) == 0:
		return exitStatus{}
	case !change:
		r.dirStack = slices.Insert(r.dirStack, top, args[0])
	default:
		old := r.Dir
		if exit := r.cdBuiltin(ctx, "pushd", append([]string{"--"}, args...)); exit.code != 0 {
			return exit
		}
		r.dirStack = slices.Insert(r.dirStack, top, old)
	}
	return r.dirsBuiltin(nil)
}

// popdBuiltin implements popd [-n] [+N | -N].
func (r *Runner) popdBuiltin(ctx context.Context, args []string) exitStatus {
	change := true
	top := len(r.dirStack) - 1
	index := top
flags:
	for _, arg := range args {
		switch {
		case arg == "-n":
			change = false
		case arg == "--":
			break flags
		case arg == "" || arg[0] != '-' && arg[0] != '+':
			r.errf("popd: %s: invalid argument\n", arg)
			r.usage("popd")
			return exitStatus{code: 2}
		default:
			n, exit, ok := r.stackIndex("popd", arg)
			if !ok {
				return exit
			}
			index = n
		}
	}
	if top == 0 {
		r.errf("popd: directory stack empty\n")
		return exitStatus{code: 1}
	}
	if index == top {
		if index--; change {
			if exit := r.changeDir(ctx, "popd", r.dirStack[index]); exit.code != 0 {
				return exit
			}
		}
	}
	r.dirStack = slices.Delete(r.dirStack, index, index+1)
	return r.dirsBuiltin(nil)
}

// changeDir changes to a directory of the stack.
func (r *Runner) changeDir(ctx context.Context, cmd, path string) (exit exitStatus) {
	dir, err := r.checkDir(ctx, path, false)
	if err != nil {
		r.errf("%s: %v\n", cmd, err)
		exit.code = 1
		return exit
	}
	exit.oneIf(r.setDir(dir) != nil)
	return exit
}

// usage prints how to use a builtin, after an error.
func (r *Runner) usage(name string) {
	r.flushHeld()
	r.notef("%s: usage: %s\n", name, helpTable[name].synopsis)
}

// badOption reports an invalid option of a builtin.
func (r *Runner) badOption(name, flag string) exitStatus {
	r.errf("%s: %s: invalid option\n", name, flag)
	r.usage(name)
	return exitStatus{code: 2}
}
