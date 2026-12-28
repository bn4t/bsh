//go:build unix

package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bn4t/bsh/internal/ptytest"
)

// TestMain lets the tests run the test binary itself as bsh.
func TestMain(m *testing.M) {
	if os.Getenv("BSH_TEST_MAIN") == "1" {
		main()
	}
	os.Exit(m.Run())
}

// session drives an interactive bsh on a pseudo-terminal.
type session struct {
	t    *testing.T
	pty  *os.File
	cmd  *exec.Cmd
	mu   sync.Mutex
	out  bytes.Buffer
	seen int // offset up to which output was matched
}

var ansiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b[()][0-9A-Za-z]|\x1b[=>]|\r`)

// startSession starts bsh with more environment variables, if any.
func startSession(t *testing.T, env ...string) *session {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "--norc")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"BSH_TEST_MAIN=1",
		"BSH_HISTFILE="+filepath.Join(dir, "history.db"),
		"TERM=xterm-256color",
		"BSH_TERM_INTEGRATION=0",
		"PROMPT_COMMAND=",
	)
	cmd.Env = append(cmd.Env, env...)
	f, err := ptytest.Start(cmd, 30, 100)
	if err != nil {
		t.Fatal(err)
	}
	s := &session{t: t, pty: f, cmd: cmd}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := f.Read(buf)
			s.mu.Lock()
			s.out.Write(buf[:n])
			s.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		f.Close()
	})
	s.expect("❯")
	return s
}

func (s *session) send(keys string) {
	s.t.Helper()
	if _, err := s.pty.WriteString(keys); err != nil {
		s.t.Fatal(err)
	}
}

// expect waits until text appears in the output after what was matched last.
func (s *session) expect(text string) {
	s.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		out := ansiRe.ReplaceAllString(s.out.String(), "")
		s.mu.Unlock()
		if i := strings.Index(out[min(s.seen, len(out)):], text); i >= 0 {
			s.seen += i + len(text)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.t.Fatalf("timed out waiting for %q; output:\n%s", text, ansiRe.ReplaceAllString(s.out.String(), ""))
}

// waitForeground waits until a process named name owns the terminal, so
// that keys like Ctrl-Z reach it rather than the line editor.
func (s *session) waitForeground(name string) {
	s.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		out, _ := exec.Command("ps", "-A", "-o", "ppid=,pgid=,tpgid=,comm=").Output()
		for _, line := range strings.Split(string(out), "\n") {
			f := strings.Fields(line)
			if len(f) == 4 && f[0] == fmt.Sprint(s.cmd.Process.Pid) && f[1] == f[2] && filepath.Base(f[3]) == name {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	s.t.Fatalf("%s never got the terminal", name)
}

func TestJobControl(t *testing.T) {
	if testing.Short() {
		t.Skip("starts interactive shells on a pty")
	}
	s := startSession(t)

	// Ctrl-Z stops a foreground job and abandons the rest of the line.
	s.send("sleep 30; echo not-reached\r")
	s.waitForeground("sleep")
	s.send("\x1a")
	s.expect("[1]+  Stopped                 sleep 30")
	s.send("echo status=$?\r")
	s.expect(fmt.Sprintf("status=%d", 128+syscall.SIGTSTP))

	// bg continues it in the background, jobs shows it running.
	s.send("bg\r")
	s.expect("[1]+ sleep 30 &")
	s.send("jobs\r")
	s.expect("[1]+  Running")

	// fg brings it back; Ctrl-C interrupts it and the shell survives.
	s.send("fg\r")
	s.expect("sleep 30")
	s.waitForeground("sleep")
	s.send("\x03")
	s.send("echo status=$?\r")
	s.expect("status=130")

	// Background jobs report their pid and completion.
	s.send("sleep 0.2 &\r")
	s.expect("[1] ")
	time.Sleep(500 * time.Millisecond)
	s.send("echo tick\r")
	s.expect("[1]+  Done                    sleep 0.2")

	// A background job reading the terminal is stopped, and kill ends it.
	s.send("cat &\r")
	time.Sleep(300 * time.Millisecond)
	s.send("echo tock\r")
	s.expect("[1]+  Stopped                 cat")
	s.send("kill %1\r")
	time.Sleep(300 * time.Millisecond)
	s.send("echo tack\r")
	s.expect("[1]+  Terminated              cat")

	// Exiting with stopped jobs warns once, then exits.
	s.send("sleep 30\r")
	s.waitForeground("sleep")
	s.send("\x1a")
	s.expect("Stopped")
	s.send("exit\r")
	s.expect("There are stopped jobs.")
	s.send("exit\r")
	done := make(chan error, 1)
	go func() { done <- s.cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("shell did not exit")
	}
}

// Terminals like Ghostty erase a marked prompt when they resize and expect
// the shell to draw it again; a new tab is resized just after it starts.
func TestResizeRedrawsPrompt(t *testing.T) {
	if testing.Short() {
		t.Skip("starts interactive shells on a pty")
	}
	s := startSession(t)
	s.send("cd /\r") // a short prompt, so the line doesn't wrap
	s.expect("/ ❯")
	s.send("echo typed")
	s.expect("echo typed")
	// Resizing the pty sends SIGWINCH to the shell; no key is pressed.
	if err := ptytest.SetSize(s.pty, 40, 120); err != nil {
		t.Fatal(err)
	}
	s.expect("❯ echo typed")
}
