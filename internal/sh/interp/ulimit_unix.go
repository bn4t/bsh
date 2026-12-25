// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

//go:build unix

package interp

import (
	"strconv"

	"syscall"
)

type rlimitInfo struct {
	flag     byte
	resource int
	unit     uint64 // bytes per unit shown, 1 for counts
	desc     string
}

var rlimits = []rlimitInfo{
	{'c', syscall.RLIMIT_CORE, 512, "core file size              (blocks, -c)"},
	{'d', syscall.RLIMIT_DATA, 1024, "data seg size               (kbytes, -d)"},
	{'f', syscall.RLIMIT_FSIZE, 512, "file size                   (blocks, -f)"},
	{'l', rlimitMemlock, 1024, "max locked memory           (kbytes, -l)"},
	{'m', rlimitRSS, 1024, "max memory size             (kbytes, -m)"},
	{'n', syscall.RLIMIT_NOFILE, 1, "open files                          (-n)"},
	{'s', syscall.RLIMIT_STACK, 1024, "stack size                  (kbytes, -s)"},
	{'t', syscall.RLIMIT_CPU, 1, "cpu time                   (seconds, -t)"},
	{'u', rlimitNproc, 1, "max user processes                  (-u)"},
	{'v', syscall.RLIMIT_AS, 1024, "virtual memory              (kbytes, -v)"},
}

// ulimitBuiltin implements ulimit: show or set resource limits of the shell,
// which the programs it starts inherit.
func (r *Runner) ulimitBuiltin(args []string) exitStatus {
	hard, soft, all := false, false, false
	var which []rlimitInfo
	value := ""
	for _, arg := range args {
		if len(arg) > 1 && arg[0] == '-' {
			for _, c := range []byte(arg[1:]) {
				switch c {
				case 'H':
					hard = true
				case 'S':
					soft = true
				case 'a':
					all = true
				default:
					found := false
					for _, l := range rlimits {
						if l.flag == c {
							which = append(which, l)
							found = true
						}
					}
					if !found {
						r.errf("ulimit: -%c: invalid option\n", c)
						return exitStatus{code: 2}
					}
				}
			}
			continue
		}
		value = arg
	}
	if all {
		which = rlimits
	}
	if len(which) == 0 {
		which = []rlimitInfo{rlimits[2]} // -f
	}
	show := func(v uint64, unit uint64) string {
		if v == rlimInfinity {
			return "unlimited"
		}
		return strconv.FormatUint(v/unit, 10)
	}
	if value == "" {
		for _, l := range which {
			var lim syscall.Rlimit
			if err := syscall.Getrlimit(l.resource, &lim); err != nil {
				r.errf("ulimit: %v\n", err)
				return exitStatus{code: 1}
			}
			v := lim.Cur
			if hard {
				v = lim.Max
			}
			if len(which) > 1 {
				r.outf("%s %s\n", l.desc, show(v, l.unit))
			} else {
				r.outf("%s\n", show(v, l.unit))
			}
		}
		return exitStatus{}
	}
	if !hard && !soft {
		hard, soft = true, true
	}
	for _, l := range which {
		var lim syscall.Rlimit
		if err := syscall.Getrlimit(l.resource, &lim); err != nil {
			r.errf("ulimit: %v\n", err)
			return exitStatus{code: 1}
		}
		var v uint64
		switch value {
		case "unlimited":
			v = rlimInfinity
		case "hard":
			v = lim.Max
		case "soft":
			v = lim.Cur
		default:
			n, err := strconv.ParseUint(value, 10, 64)
			if err != nil {
				r.errf("ulimit: %s: invalid number\n", value)
				return exitStatus{code: 1}
			}
			v = n * l.unit
		}
		if hard {
			lim.Max = v
		}
		if soft {
			lim.Cur = v
		}
		if err := syscall.Setrlimit(l.resource, &lim); err != nil {
			r.errf("ulimit: %s: cannot modify limit: %v\n", l.desc[:27], err)
			return exitStatus{code: 1}
		}
	}
	return exitStatus{}
}
