// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

//go:build unix

package interp

import (
	"runtime"
	"testing"

	"golang.org/x/sys/unix"
)

func TestWaitState(t *testing.T) {
	t.Parallel()
	for _, sig := range []unix.Signal{unix.SIGSTOP, unix.SIGTSTP, unix.SIGTTIN, unix.SIGTTOU} {
		ws := unix.WaitStatus(int(sig)<<8 | 0x7f)
		stopped, continued, got := waitState(ws)
		if !stopped || continued || got != sig {
			t.Errorf("stop by %v: got stopped=%v continued=%v sig=%v", sig, stopped, continued, got)
		}
		if code := waitStatusCode(ws); code != 128+uint8(sig) {
			t.Errorf("stop by %v: status %d", sig, code)
		}
	}
	cont := unix.WaitStatus(0xffff) // Linux
	switch runtime.GOOS {
	case "darwin", "dragonfly", "freebsd", "netbsd", "openbsd":
		cont = unix.WaitStatus(int(unix.SIGCONT)<<8 | 0x7f)
	}
	if stopped, continued, _ := waitState(cont); stopped || !continued {
		t.Errorf("continue: got stopped=%v continued=%v", stopped, continued)
	}
	if stopped, continued, _ := waitState(unix.WaitStatus(3 << 8)); stopped || continued {
		t.Errorf("exit 3: got stopped=%v continued=%v", stopped, continued)
	}
}
