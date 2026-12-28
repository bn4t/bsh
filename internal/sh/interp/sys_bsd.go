// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package interp

import "syscall"

const (
	rlimInfinity = syscall.RLIM_INFINITY

	// These are missing from package syscall.
	rlimitRSS     = 5
	rlimitMemlock = 6
	rlimitNproc   = 7
)

// osRelease returns the version to show in OSTYPE, if any.
func osRelease() string {
	release, _ := syscall.Sysctl("kern.osrelease")
	return release
}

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
	syscall.SIGEMT:    "SIGEMT",
	syscall.SIGINFO:   "SIGINFO",
}

func dup2(from, to int) error { return syscall.Dup2(from, to) }
