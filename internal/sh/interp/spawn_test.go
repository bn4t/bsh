// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

//go:build unix

package interp

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/bn4t/bsh/internal/sh/internal/qt"
)

// spawnTest runs a script with sh, and returns its output and exit status.
func spawnTest(t *testing.T, script string, attr *procAttr) (string, int) {
	t.Helper()
	pr, pw, err := os.Pipe()
	qt.Assert(t, qt.IsNil(err))
	defer pr.Close()
	if len(attr.files) == 0 {
		attr.files = []*os.File{nil, nil, nil}
	}
	attr.files[1] = pw
	p, err := startProcess("/bin/sh", []string{"sh", "-c", script}, attr)
	pw.Close()
	qt.Assert(t, qt.IsNil(err))
	out, err := io.ReadAll(pr)
	qt.Assert(t, qt.IsNil(err))
	state, err := p.Wait()
	qt.Assert(t, qt.IsNil(err))
	return string(out), state.ExitCode()
}

func TestStartProcessFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	open := func(name string) *os.File {
		path := filepath.Join(dir, name)
		qt.Assert(t, qt.IsNil(os.WriteFile(path, []byte(name), 0o666)))
		f, err := os.Open(path)
		qt.Assert(t, qt.IsNil(err))
		t.Cleanup(func() { f.Close() })
		return f
	}
	a, b := open("a"), open("b")
	show := `for fd in 0 3 4 5 6; do cat <&$fd 2>/dev/null || printf -; done`

	out, _ := spawnTest(t, show, &procAttr{pgid: -1, files: []*os.File{a, nil, nil, b}})
	qt.Check(t, qt.Equals(out, "ab---"))

	// Files whose descriptors are among those which the program gets, in
	// another order and more than once.
	const n = 48
	var files [n]*os.File
	for i := 3; i < n; i++ {
		if i%5 != 0 {
			files[i] = open(fmt.Sprint("f", i))
		}
	}
	swapped := make([]*os.File, n)
	want, script := "", ""
	for i := 3; i < n; i++ {
		script += fmt.Sprintf(`x=$(cat /dev/fd/%d 2>/dev/null) && echo -n "%d=$x "; `, i, i)
		if f := files[n+2-i]; f != nil {
			swapped[i] = f
			want += fmt.Sprintf("%d=%s ", i, filepath.Base(f.Name()))
		}
	}
	bash, err := exec.LookPath("bash") // sh may only support one digit
	if err != nil {
		t.Skip("bash is not installed")
	}
	out, _ = spawnTest(t, `exec `+bash+` -c '`+script+`'`, &procAttr{pgid: -1, files: swapped})
	qt.Check(t, qt.Equals(out, want))
}

func TestStartProcessAttrs(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	qt.Assert(t, qt.IsNil(err))
	out, code := spawnTest(t, `pwd; echo "$A-$HOME"; exit 3`, &procAttr{pgid: -1, dir: dir, env: []string{"A=x y"}})
	qt.Check(t, qt.Equals(out, dir+"\nx y-\n"))
	qt.Check(t, qt.Equals(code, 3))

	d, err := os.Open(dir)
	qt.Assert(t, qt.IsNil(err))
	defer d.Close()
	out, _ = spawnTest(t, `pwd -P`, &procAttr{pgid: -1, dir: "/nonexistent", dirFile: d, env: []string{"PATH=/bin"}})
	qt.Check(t, qt.Equals(out, dir+"\n"))

	// A process group of its own, which others can join.
	pr, pw, err := os.Pipe()
	qt.Assert(t, qt.IsNil(err))
	leader, err := startProcess("/bin/cat", []string{"cat"}, &procAttr{pgid: 0, files: []*os.File{pr, pw, nil}})
	pr.Close()
	qt.Assert(t, qt.IsNil(err))
	member, err := startProcess("/bin/sleep", []string{"sleep", "10"}, &procAttr{pgid: leader.Pid, files: []*os.File{nil, nil, nil}})
	qt.Assert(t, qt.IsNil(err))
	pgid, err := syscall.Getpgid(member.Pid)
	qt.Check(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(pgid, leader.Pid))
	qt.Check(t, qt.IsNil(syscall.Kill(-leader.Pid, syscall.SIGKILL)))
	pw.Close()
	for _, p := range []*os.Process{leader, member} {
		state, err := p.Wait()
		qt.Check(t, qt.IsNil(err))
		qt.Check(t, qt.Equals(state.Sys().(syscall.WaitStatus).Signal(), syscall.SIGKILL))
	}
	_, err = startProcess("/bin/sleep", []string{"sleep", "10"}, &procAttr{pgid: leader.Pid, files: []*os.File{nil, nil, nil}})
	qt.Check(t, qt.ErrorIs(err, syscall.EPERM)) // the group is gone

	// The terminal is handed over before the program runs.
	ran := filepath.Join(dir, "ran")
	handed := 0
	attr := &procAttr{pgid: 0, files: []*os.File{nil, nil, nil}}
	attr.foreground = func(pgid int) {
		handed = pgid
		_, err := os.Stat(ran)
		qt.Check(t, qt.ErrorIs(err, os.ErrNotExist))
	}
	if canIgnoreInPrograms && inheritsNofile { // with posix_spawn
		p, err := startProcess("/usr/bin/touch", []string{"touch", ran}, attr)
		qt.Assert(t, qt.IsNil(err))
		p.Wait()
		qt.Check(t, qt.Equals(handed, p.Pid))
		_, err = os.Stat(ran)
		qt.Check(t, qt.IsNil(err))
	}
}

func TestStartProcessErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	text := filepath.Join(dir, "text")
	qt.Assert(t, qt.IsNil(os.WriteFile(text, []byte("echo hi\n"), 0o777)))
	plain := filepath.Join(dir, "plain")
	qt.Assert(t, qt.IsNil(os.WriteFile(plain, nil, 0o666)))
	for _, test := range []struct {
		path, arg, dir string
		want           error
	}{
		{filepath.Join(dir, "none"), "", "", syscall.ENOENT},
		{plain, "", "", syscall.EACCES},
		{text, "", "", syscall.ENOEXEC},
		{"/bin/sh", "", filepath.Join(dir, "none"), syscall.ENOENT},
		{"/bin/sh", "a\x00b", "", syscall.EINVAL},
		{"/bin/sh", strings.Repeat("x", 16<<20), "", syscall.E2BIG},
	} {
		_, err := startProcess(test.path, []string{"x", test.arg}, &procAttr{pgid: -1, dir: test.dir, files: []*os.File{nil, nil, nil}})
		qt.Check(t, qt.ErrorIs(err, test.want))
	}
}

// TestStartProcessConcurrent checks that programs only get the files meant for
// them, as a pipe's reader sees its end once all copies of the other are closed.
func TestStartProcessConcurrent(t *testing.T) {
	t.Parallel()
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			// The first program ends long after the second one.
			inR, inW, err := os.Pipe()
			if err != nil {
				t.Error(err)
				return
			}
			cat, err := startProcess("/bin/cat", []string{"cat"}, &procAttr{pgid: -1, files: []*os.File{inR, os.Stderr, nil}})
			inR.Close()
			if err != nil {
				t.Error(err)
				return
			}
			outR, outW, err := os.Pipe()
			if err != nil {
				t.Error(err)
				return
			}
			echo, err := startProcess("/bin/echo", []string{"echo", fmt.Sprint(i)}, &procAttr{pgid: -1, files: []*os.File{nil, outW, nil}})
			outW.Close()
			if err != nil {
				t.Error(err)
				return
			}
			out, _ := io.ReadAll(outR)
			outR.Close()
			if string(out) != fmt.Sprintln(i) {
				t.Errorf("got %q", out)
			}
			echo.Wait()
			inW.Close()
			cat.Wait()
		})
	}
	wg.Wait()
}

// TestStartProgramSignals isn't parallel as it changes the process's signals.
func TestStartProgramSignals(t *testing.T) {
	if !canIgnoreInPrograms {
		t.Skip("not supported on this platform")
	}
	r, err := New()
	qt.Assert(t, qt.IsNil(err))
	r.Reset()
	run := func() bool {
		p, err := r.startProgram("/bin/sh", []string{"sh", "-c", "kill -USR2 $$"}, &procAttr{pgid: -1, files: []*os.File{nil, nil, nil}})
		qt.Assert(t, qt.IsNil(err))
		state, err := p.Wait()
		qt.Assert(t, qt.IsNil(err))
		return state.Success()
	}
	qt.Check(t, qt.IsFalse(run()))
	r.ignores = sigBit(syscall.SIGUSR2)
	qt.Check(t, qt.IsTrue(run()))
	r.ignores = 0
	qt.Check(t, qt.IsFalse(run()))

	// The shell's own handler still works afterwards.
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGUSR2)
	defer signal.Stop(ch)
	r.ignores = sigBit(syscall.SIGUSR2)
	qt.Check(t, qt.IsTrue(run()))
	qt.Assert(t, qt.IsNil(syscall.Kill(os.Getpid(), syscall.SIGUSR2)))
	<-ch
}
