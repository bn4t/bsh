// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

//go:build unix

package interp

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/bn4t/bsh/internal/sh/internal/rlimit"
)

type rlimitInfo struct {
	flag     byte
	resource int
	unit     uint64 // bytes per unit shown, 1 for counts
	desc     string
}

var rlimits = []rlimitInfo{
	{'c', syscall.RLIMIT_CORE, 1024, "core file size              (blocks, -c)"},
	{'d', syscall.RLIMIT_DATA, 1024, "data seg size               (kbytes, -d)"},
	{'f', syscall.RLIMIT_FSIZE, 1024, "file size                   (blocks, -f)"},
	{'l', rlimitMemlock, 1024, "max locked memory           (kbytes, -l)"},
	{'m', rlimitRSS, 1024, "max memory size             (kbytes, -m)"},
	{'n', syscall.RLIMIT_NOFILE, 1, "open files                          (-n)"},
	{'p', -1, 512, "pipe size                (512 bytes, -p)"},
	{'s', syscall.RLIMIT_STACK, 1024, "stack size                  (kbytes, -s)"},
	{'t', syscall.RLIMIT_CPU, 1, "cpu time                   (seconds, -t)"},
	{'u', rlimitNproc, 1, "max user processes                  (-u)"},
	{'v', syscall.RLIMIT_AS, 1024, "virtual memory              (kbytes, -v)"},
}

// shellLimits are the resource limits which a shell's programs start with
// instead of those of the process. They are replaced rather than modified.
type shellLimits []shellLimit

type shellLimit struct {
	resource int
	syscall.Rlimit
}

// startLimits are the limits of a new shell. Go raises the one on open files for
// the process itself, which programs must not see; see package rlimit.
var startLimits = func() *shellLimits {
	var lim syscall.Rlimit
	if rlimit.Nofile == 0 || syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim) != nil || lim.Cur == rlimit.Nofile {
		return nil
	}
	lim.Cur = rlimit.Nofile
	return &shellLimits{{syscall.RLIMIT_NOFILE, lim}}
}()

func (l *shellLimits) get(resource int) (lim syscall.Rlimit, ok bool) {
	if l != nil {
		for _, l := range *l {
			if l.resource == resource {
				return l.Rlimit, true
			}
		}
	}
	return lim, false
}

// replace returns the limits with another one for a resource, or without one if
// lim is nil.
func (l *shellLimits) replace(resource int, lim *syscall.Rlimit) *shellLimits {
	if _, ok := l.get(resource); !ok && lim == nil {
		return l
	}
	var list shellLimits
	if l != nil {
		list = slices.DeleteFunc(slices.Clone(*l), func(l shellLimit) bool { return l.resource == resource })
	}
	if lim != nil {
		list = append(list, shellLimit{resource, *lim})
	}
	if len(list) == 0 {
		return nil
	}
	return &list
}

// startNofile reports whether the programs' limit on open files is the one
// which package os restores.
func (l *shellLimits) startNofile() bool {
	if !restoresNofile.Load() {
		return false
	}
	lim, ok := l.get(syscall.RLIMIT_NOFILE)
	return ok && lim == (*startLimits)[0].Rlimit
}

// restoresNofile is whether package os starts programs with the original limit
// on open files, which it does until the process sets its own.
var restoresNofile atomic.Bool

func init() { restoresNofile.Store(startLimits != nil) }

// setProcessLimit sets a limit of the process itself.
func setProcessLimit(resource int, lim *syscall.Rlimit) error {
	if resource == syscall.RLIMIT_NOFILE {
		restoresNofile.Store(false)
	}
	return syscall.Setrlimit(resource, lim)
}

// getLimit returns a limit of the programs which the shell starts.
func (r *Runner) getLimit(resource int) (lim syscall.Rlimit, err error) {
	if lim, ok := r.limits.get(resource); ok {
		return lim, nil
	}
	err = syscall.Getrlimit(resource, &lim)
	return lim, err
}

// setLimit sets a limit of the shell and the programs it starts. Only the main
// shell is a process of its own; for others it is just that of the programs.
func (r *Runner) setLimit(resource int, lim syscall.Rlimit) error {
	if resource < 0 {
		return syscall.EINVAL
	}
	if r.main {
		if err := inherited.exclusive(func() error { return setProcessLimit(resource, &lim) }); err != nil {
			return err
		}
		r.limits = r.limits.replace(resource, nil)
		return nil
	}
	old, err := r.getLimit(resource)
	switch {
	case err != nil:
		return err
	case lim.Cur > lim.Max:
		return syscall.EINVAL
	case lim.Max > old.Max && os.Geteuid() != 0:
		return syscall.EPERM
	}
	err = inherited.exclusive(func() error {
		var own syscall.Rlimit
		if err := syscall.Getrlimit(resource, &own); err != nil {
			return err
		}
		switch {
		case resource == syscall.RLIMIT_STACK:
			// MacOS doesn't let a process lower this one, so try that.
			if err := setrlimit(resource, &syscall.Rlimit{Cur: min(lim.Cur, own.Max), Max: own.Max}); err != nil {
				return err
			}
			return setrlimit(resource, &own)
		case resource == syscall.RLIMIT_NOFILE && !inheritsNofile && restoresNofile.Load():
			return setProcessLimit(resource, &own) // which only changes what package os does
		}
		return nil
	})
	if err != nil {
		return err
	}
	r.limits = r.limits.replace(resource, &lim)
	return nil
}

// ulimitBuiltin implements ulimit: show or set resource limits of the shell,
// which the programs it starts inherit.
func (r *Runner) ulimitBuiltin(args []string) exitStatus {
	defer r.holdOutput()()
	hard, soft, all := false, false, false
	type request struct {
		rlimitInfo
		value string
		set   bool
	}
	var which []request
	optsDone := false
	for _, arg := range args {
		if arg == "--" && !optsDone {
			optsDone = true
			continue
		}
		if optsDone || len(arg) < 2 || arg[0] != '-' {
			if len(which) == 0 {
				which = append(which, request{rlimitInfo: rlimits[2]}) // -f
			}
			last := &which[len(which)-1]
			if last.set {
				r.errf("ulimit: too many arguments\n")
				return exitStatus{code: 2}
			}
			last.value, last.set = arg, true
			continue
		}
		for i, c := range []byte(arg[1:]) {
			switch c {
			case 'H':
				hard = true
			case 'S':
				soft = true
			case 'a':
				all = true
			default:
				j := slices.IndexFunc(rlimits, func(l rlimitInfo) bool { return l.flag == c })
				if j < 0 && i > 0 && len(which) > 0 {
					// Like -c0, as the argument of an option may be attached.
					last := &which[len(which)-1]
					last.value, last.set = arg[i+1:], true
				} else if j < 0 {
					return r.badOption("ulimit", "-"+string(c))
				} else {
					which = append(which, request{rlimitInfo: rlimits[j]})
					continue
				}
			}
			if len(which) > 0 && which[len(which)-1].set {
				break
			}
		}
	}
	if all {
		which = nil
		for _, l := range rlimits {
			which = append(which, request{rlimitInfo: l})
		}
	}
	if len(which) == 0 {
		which = []request{{rlimitInfo: rlimits[2]}} // -f
	}
	for _, l := range which {
		lim := syscall.Rlimit{Cur: l.unit, Max: l.unit} // the size of a pipe
		var err error
		if l.resource >= 0 {
			lim, err = r.getLimit(l.resource)
		}
		if err != nil {
			r.errf("ulimit: %s: cannot get limit: %s\n", l.name(), ErrText(err))
			return exitStatus{code: 1}
		}
		if !l.set {
			v := lim.Cur
			if hard && !soft {
				v = lim.Max
			}
			if len(which) > 1 {
				r.out(l.desc + " ")
			}
			if v == rlimInfinity {
				r.out("unlimited\n")
			} else {
				r.out(strconv.FormatUint(v/l.unit, 10) + "\n")
			}
			continue
		}
		var v uint64
		switch l.value {
		case "unlimited":
			v = rlimInfinity
		case "hard":
			v = lim.Max
		case "soft":
			v = lim.Cur
		default:
			n, err := strconv.ParseUint(l.value, 10, 64)
			if err != nil {
				r.errf("ulimit: %s: invalid number\n", l.value)
				return exitStatus{code: 1}
			}
			if v = n * l.unit; v/l.unit != n {
				r.errf("ulimit: %s: limit: Result too large\n", l.value)
				return exitStatus{code: 1}
			}
		}
		if hard || !soft {
			lim.Max = v
		}
		if soft || !hard {
			lim.Cur = v
		}
		if err := r.setLimit(l.resource, lim); err != nil {
			r.errf("ulimit: %s: cannot modify limit: %s\n", l.name(), ErrText(err))
			return exitStatus{code: 1}
		}
	}
	return exitStatus{}
}

// name returns the description without the units.
func (l rlimitInfo) name() string {
	name, _, _ := strings.Cut(l.desc, "(")
	return strings.TrimSpace(name)
}
