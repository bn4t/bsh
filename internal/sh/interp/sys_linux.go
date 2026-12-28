// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp

import (
	"runtime"
	"strings"
	"syscall"
)

const rlimInfinity = ^uint64(0)

// These are missing from package syscall.
var rlimitRSS, rlimitNproc, rlimitMemlock = func() (rss, nproc, memlock int) {
	if strings.HasPrefix(runtime.GOARCH, "mips") {
		return 7, 8, 9
	}
	return 5, 6, 8
}()

// osRelease returns the version to show in OSTYPE, if any.
func osRelease() string { return "" }

var sigNames = map[syscall.Signal]string{
	syscall.SIGHUP:    "SIGHUP",
	syscall.SIGINT:    "SIGINT",
	syscall.SIGQUIT:   "SIGQUIT",
	syscall.SIGILL:    "SIGILL",
	syscall.SIGTRAP:   "SIGTRAP",
	syscall.SIGABRT:   "SIGABRT",
	syscall.SIGBUS:    "SIGBUS",
	syscall.SIGFPE:    "SIGFPE",
	syscall.SIGKILL:   "SIGKILL",
	syscall.SIGUSR1:   "SIGUSR1",
	syscall.SIGSEGV:   "SIGSEGV",
	syscall.SIGUSR2:   "SIGUSR2",
	syscall.SIGPIPE:   "SIGPIPE",
	syscall.SIGALRM:   "SIGALRM",
	syscall.SIGTERM:   "SIGTERM",
	syscall.SIGCHLD:   "SIGCHLD",
	syscall.SIGCONT:   "SIGCONT",
	syscall.SIGSTOP:   "SIGSTOP",
	syscall.SIGTSTP:   "SIGTSTP",
	syscall.SIGTTIN:   "SIGTTIN",
	syscall.SIGTTOU:   "SIGTTOU",
	syscall.SIGURG:    "SIGURG",
	syscall.SIGXCPU:   "SIGXCPU",
	syscall.SIGXFSZ:   "SIGXFSZ",
	syscall.SIGVTALRM: "SIGVTALRM",
	syscall.SIGPROF:   "SIGPROF",
	syscall.SIGWINCH:  "SIGWINCH",
	syscall.SIGIO:     "SIGIO",
	syscall.SIGSYS:    "SIGSYS",
	syscall.SIGSTKFLT: "SIGSTKFLT",
	syscall.SIGPWR:    "SIGPWR",
}

func dup2(from, to int) error { return syscall.Dup3(from, to, 0) }
