//go:build unix

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bn4t/bsh/internal/term"
)

// shortPrompt keeps lines from being wrapped, as they are with a long directory.
const shortPrompt = "PS1=❯ "

// canonical waits until the terminal gives input to programs by line, or not,
// which is when a program or the line editor reads it.
func (s *session) canonical(want bool) {
	s.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if term.ReadsLines(s.pty.Fd()) == want {
			return
		}
	}
	s.t.Fatalf("the terminal never reads by line: %v", want)
}

// output returns everything the shell wrote so far.
func (s *session) output() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.out.String()
}

// The read builtin at a terminal, with input that ends in all kinds of ways.
func TestReadFromTerminal(t *testing.T) {
	if testing.Short() {
		t.Skip("starts interactive shells on a pty")
	}
	s := startSession(t, shortPrompt)
	const show = "echo \"=[$x] $?=\"\r"
	for _, tc := range []struct{ cmd, input, want string }{
		{"read x", "abc\r", "=[abc] 0="},
		{"read -s x", "secret\r", "=[secret] 0="},
		{"read x", "\x03", "=[old] 130="}, // interrupted, which leaves x alone
		{"read x", "ab\x04\x04", "=[ab] 1="},
		{"read x", "\x04", "=[] 1="},
		{"read -t 0.1 x", "", "=[] 142="},
		{"mapfile x", "a\r\x03", "=[a\n] 130="},
	} {
		s.canonical(false)
		s.send("x=old; " + tc.cmd + "\r")
		s.canonical(true)
		time.Sleep(50 * time.Millisecond)
		for _, c := range tc.input {
			if c < ' ' {
				time.Sleep(50 * time.Millisecond) // until the rest was read
			}
			s.send(string(c))
		}
		s.canonical(false)
		s.send(show)
		s.expect("$?=\"")
		s.expect(tc.want)
	}

	// These don't wait for the end of the line, and leave the rest to others.
	for _, tc := range []struct{ cmd, input, want string }{
		{"read -n 1 x", "y", "=[y] 0="},
		{"read -s -n 2 x", "yz", "=[yz] 0="},
		{"read -d q x", "aq", "=[a] 0="},
		{"read -n 1 x", "\x03", "=[] 130="},
	} {
		s.canonical(false)
		s.send("x=; echo go; " + tc.cmd + "\r")
		s.expect("\ngo")
		time.Sleep(200 * time.Millisecond)
		s.send(tc.input)
		time.Sleep(50 * time.Millisecond)
		s.send(show)
		s.expect("$?=\"")
		s.expect(tc.want)
	}

	// The terminal is as before, whatever ended a script.
	for i, tc := range []struct{ cmd, input string }{
		{"read -s x", "\x03"},
		{"read -n 1 x", "y"},
		{"read -s x", "x\r"},
	} {
		s.canonical(false)
		s.send(fmt.Sprintf("%s -c 'echo start$((%d+1)); %s'\r", os.Args[0], i, tc.cmd))
		s.expect(fmt.Sprintf("start%d", i+1))
		time.Sleep(100 * time.Millisecond)
		s.send(tc.input)
		s.expect("❯")
		s.canonical(false)
		s.send("cat\r")
		s.waitForeground("cat")
		s.send("echoed\r")
		s.expect("echoed\nechoed")
		s.send("\x04")
		s.expect("❯")
	}
}

// Without a terminal that can show the line editor, lines are read plainly.
func TestDumbTerminal(t *testing.T) {
	if testing.Short() {
		t.Skip("starts interactive shells on a pty")
	}
	s := startSession(t, "TERM=dumb")
	s.send("echo a b\r")
	s.expect("echo a b\na b\n")
	s.send("if true; then\r")
	s.send("echo multi; fi\r")
	s.expect("multi\n")
	s.send("not run\x03")
	s.expect("^C")
	s.expect("❯")
	s.send("echo status $?\r")
	s.expect("status 130\n")
	s.send("cat\r")
	s.waitForeground("cat")
	s.send("line\r")
	s.expect("line\nline\n")
	s.send("\x04")
	s.send("exit 3\r")
	if err := s.cmd.Wait(); err == nil || s.cmd.ProcessState.ExitCode() != 3 {
		t.Errorf("ended with %v", err)
	}
	if out := s.output(); strings.Contains(out, "\x1b") {
		t.Errorf("escape sequences in %q", out)
	}
}

// What $? is, and what happens to the rest of the line, after different ends.
func TestStatusAtPrompt(t *testing.T) {
	if testing.Short() {
		t.Skip("starts interactive shells on a pty")
	}
	s := startSession(t, shortPrompt)
	status := func(want int) {
		t.Helper()
		s.send("echo \"<$?>\"\r")
		s.expect(fmt.Sprintf("\n<%d>", want))
	}
	s.send("echo a )\r") // as the very first command
	s.expect("bsh: ")
	status(2)
	s.send("abc\x03")
	s.expect("^C")
	status(130)
	s.send("while :; do :; done; echo no\r")
	time.Sleep(300 * time.Millisecond)
	s.send("\x03")
	status(130)
	s.send("sleep 20\r")
	s.waitForeground("sleep")
	s.send("\x1c")
	status(128 + int(syscall.SIGQUIT))
}

func TestIgnoreEOF(t *testing.T) {
	if testing.Short() {
		t.Skip("starts interactive shells on a pty")
	}
	for _, env := range []string{"TERM=xterm", "TERM=dumb"} {
		s := startSession(t, shortPrompt, env)
		s.send("IGNOREEOF=1\r")
		s.expect("❯")
		time.Sleep(100 * time.Millisecond)
		s.send("\x04")
		s.expect(`Use "exit" to leave the shell.`)
		s.send("echo still here\r")
		s.expect("\nstill here")
		time.Sleep(100 * time.Millisecond)
		s.send("\x04")
		s.expect(`Use "exit" to leave the shell.`)
		s.send("\x04")
		s.expect("exit")
		if err := s.cmd.Wait(); err != nil {
			t.Errorf("%s: %v", env, err)
		}
	}
}

// A history that can't be stored is no reason to be without one.
func TestUnusableHistory(t *testing.T) {
	if testing.Short() {
		t.Skip("starts interactive shells on a pty")
	}
	garbage := filepath.Join(t.TempDir(), "garbage")
	if err := os.WriteFile(garbage, []byte("something else"), 0o600); err != nil {
		t.Fatal(err)
	}
	for path, warned := range map[string]bool{garbage: true, "/dev/null/x": true, os.DevNull: false} {
		s := startSession(t, shortPrompt, "BSH_HISTFILE="+path)
		if got := strings.Contains(s.output(), "bsh: history won't be saved: "); got != warned {
			t.Errorf("%s: warned: %v", path, got)
		}
		s.send("echo first\r")
		s.expect("\nfirst")
		s.send("!!; echo $((40+2))\r")
		s.expect("\nfirst")
		s.expect("42")
	}
	if data, _ := os.ReadFile(garbage); string(data) != "something else" {
		t.Errorf("the file became %q", data)
	}
}

// History expansion shows what it runs, and :p only that.
func TestHistoryExpansionAtPrompt(t *testing.T) {
	if testing.Short() {
		t.Skip("starts interactive shells on a pty")
	}
	s := startSession(t, shortPrompt)
	s.send("echo one two\r")
	s.expect("\none two")
	s.send("echo !$ !!:1\r")
	s.expect("\necho two one\ntwo one")
	s.send("!echo:p\r")
	s.expect("\necho two one")
	s.send("echo next\r")
	s.expect("❯ echo next\nnext") // rather than another "two one"
	s.send("!nosuch\r")
	s.expect("!nosuch: event not found")
	s.send("shopt -s histverify\r")
	s.send("!!; echo '!!'\r")
	s.expect("shopt -s histverify; echo '!!'") // to be edited
	s.send("\x15echo done\r")
	s.expect("\ndone")
}

func TestVerbatimInsert(t *testing.T) {
	if testing.Short() {
		t.Skip("starts interactive shells on a pty")
	}
	s := startSession(t, shortPrompt)
	s.send("x='a\x16\tb\x16\x1bc\x16\x03d'\r")
	s.expect("b^[c^Cd") // as shown while typing
	s.send("printf '%q\\n' \"$x\"\r")
	s.expect(`$'a\tb\Ec\003d'`)
}
