//go:build unix

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// command returns bsh with arguments, to run in dir with an environment that
// doesn't depend on that of the tests.
func command(t *testing.T, dir string, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Args[0] = "bsh"
	cmd.Dir = dir
	cmd.Env = []string{
		"BSH_TEST_MAIN=1", "PATH=" + os.Getenv("PATH"), "HOME=" + dir, "TMPDIR=" + os.TempDir(),
		"XDG_CONFIG_HOME=" + dir, "XDG_DATA_HOME=" + dir, "BSH_HISTFILE=" + filepath.Join(dir, "history.log"),
	}
	return cmd
}

// output runs a command and returns its output, both kinds of it, followed by
// the exit status if that isn't 0.
func output(t *testing.T, cmd *exec.Cmd) string {
	t.Helper()
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	timer := time.AfterFunc(20*time.Second, func() { cmd.Process.Kill() })
	defer timer.Stop()
	err := cmd.Wait()
	if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		fmt.Fprintf(&out, "signal %d", int(status.Signal()))
	} else if err != nil {
		fmt.Fprintf(&out, "status %d", cmd.ProcessState.ExitCode())
	}
	return out.String()
}

func write(t *testing.T, path, text string, mode os.FileMode) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
	return path
}

// The expected output is that of bash 5.3, but for what it calls itself.
func TestOptions(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "s"), `echo "$0:$*:$-"`+"\n", 0o644)
	os.Mkdir(filepath.Join(dir, "bsh"), 0o755)
	write(t, filepath.Join(dir, "bsh", "bshrc"), "echo rc\n", 0o644)
	write(t, filepath.Join(dir, "rc"), "echo own rc\n", 0o644)
	write(t, filepath.Join(dir, ".bash_profile"), "echo profile\n", 0o644)
	const show = `echo "$0:$*:$-"`
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"-c", show}, "bsh::hBc\n"},
		{[]string{"-c", show, "name", "a", "b c"}, "name:a b c:hBc\n"},
		{[]string{"-c", show, "-x", "--"}, "-x:--:hBc\n"},
		{[]string{"-ec", "false; echo no"}, "status 1"},
		{[]string{"-ce", "false; echo no"}, "status 1"},
		{[]string{"-c", "-e", "false; echo no"}, "status 1"},
		{[]string{"-e", "+e", "-c", "false; echo yes"}, "yes\n"},
		{[]string{"-euo", "pipefail", "-c", "false | true; echo no"}, "status 1"},
		{[]string{"-uc", "true $x; echo no"}, "bsh: line 1: x: unbound variable\nstatus 1"}, // 127 in bash
		{[]string{"-o", "pipefail", "-c", "false | true"}, "status 1"},
		{[]string{"-o", "pipefail", "+o", "pipefail", "-c", "false | true"}, ""},
		{[]string{"-xc", "echo a"}, "+ echo a\na\n"},
		{[]string{"-x", "+x", "-c", "echo a"}, "a\n"},
		{[]string{"-vc", "echo a"}, "echo a\na\n"},
		{[]string{"-O", "nullglob", "-c", "echo zz*"}, "\n"},
		{[]string{"-O", "nullglob", "+O", "nullglob", "-c", "echo zz*"}, "zz*\n"},
		{[]string{"-n", "-c", "echo a"}, ""},
		{[]string{"-n", "-c", "echo a; fi"}, "bsh: -c: line 1: `fi` can only be used to end an `if`\nstatus 2"},
		{[]string{"--norc", "--noprofile", "--posix", "-c", "echo a"}, "a\n"},
		{[]string{"s", "-e", "x"}, "s:-e x:hB\n"},
		{[]string{"-e", "s"}, "s::ehB\n"},
		{[]string{"--", "s", "a"}, "s:a:hB\n"},
		{[]string{"-", "s", "a"}, "s:a:hB\n"},
		{[]string{"-c", "--", show, "n"}, "n::hBc\n"},
		{[]string{"-c"}, "bsh: -c: option requires an argument\nstatus 2"},
		{[]string{"--noprofile", "-lc", "echo a"}, "a\n"},
		{[]string{"-ic", "echo a"}, "rc\na\n"},
		{[]string{"--rcfile", "rc", "-ic", "echo a"}, "own rc\na\n"},
		{[]string{"--norc", "-ic", "echo a"}, "a\n"},
		{[]string{"--norc", "-i", "s", "a"}, "s:a:hiB\n"},
		{[]string{"--rcfile"}, "bsh: --rcfile: option requires an argument\nstatus 2"},
	} {
		if got := output(t, command(t, dir, tc.args...)); got != tc.want {
			t.Errorf("bsh %q: got %q, want %q", tc.args, got, tc.want)
		}
	}
	for _, args := range [][]string{{"-Z"}, {"-eZ", "s"}, {"--nosuch"}, {"+q"}} {
		if got := output(t, command(t, dir, args...)); !strings.Contains(got, ": invalid option\n") || !strings.HasSuffix(got, "status 2") {
			t.Errorf("bsh %q: got %q", args, got)
		}
	}
	// A login shell reads the profile, also for a command.
	for _, args := range [][]string{{"-lc", "echo a"}, {"--login", "-c", "echo a"}, {"-l", "-c", "echo a"}} {
		if got := output(t, command(t, dir, args...)); !strings.HasSuffix(got, "profile\na\n") {
			t.Errorf("bsh %q: got %q", args, got)
		}
	}
	// Options without a name list them.
	for _, tc := range [][2]string{{"-o", "pipefail       \toff\n"}, {"+o", "set +o pipefail\n"}, {"+O", "shopt -u nullglob\n"}} {
		if got := output(t, command(t, dir, tc[0])); !strings.Contains(got, tc[1]) {
			t.Errorf("bsh %s lacks %q: %q", tc[0], tc[1], got)
		}
	}
}

func TestScriptFiles(t *testing.T) {
	dir := t.TempDir()
	os.Mkdir(filepath.Join(dir, "sub"), 0o755)
	os.Mkdir(filepath.Join(dir, "bin"), 0o755)
	write(t, filepath.Join(dir, "elf"), "\x7fELF\x02\x01\x01", 0o755)
	write(t, filepath.Join(dir, "nul"), "\xcf\xfa\x00\x01\n", 0o755)
	write(t, filepath.Join(dir, "text-then-nul"), "echo text\nexit\n\x00\x00\x00", 0o644)
	write(t, filepath.Join(dir, "secret"), "echo secret\n", 0)
	write(t, filepath.Join(dir, "bin", "onpath"), "echo on path\n", 0o644)
	write(t, filepath.Join(dir, "empty"), "", 0o644)
	for script, want := range map[string]string{
		"sub":           "bsh: sub: Is a directory\nstatus 126",
		"elf":           "bsh: elf: cannot execute binary file\nstatus 126",
		"nul":           "bsh: nul: cannot execute binary file\nstatus 126",
		"text-then-nul": "text\n",
		"missing":       "bsh: missing: No such file or directory\nstatus 127",
		"./missing":     "bsh: ./missing: No such file or directory\nstatus 127",
		"empty/x":       "bsh: empty/x: Not a directory\nstatus 126",
		"secret":        "bsh: secret: Permission denied\nstatus 126",
		"onpath":        "on path\n",
		"empty":         "",
	} {
		if script == "secret" && os.Getuid() == 0 {
			continue
		}
		cmd := command(t, dir, script)
		cmd.Env = append(cmd.Env, "PATH="+filepath.Join(dir, "bin")+":"+os.Getenv("PATH"))
		if got := output(t, cmd); got != want {
			t.Errorf("%s: got %q, want %q", script, got, want)
		}
	}
}

// The commands of a script read what follows them if the script is their input
// too, and nothing after an exit is looked at.
func TestScriptOnStdin(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct{ script, want string }{
		{"read x\nfirst\necho \"got $x\"\n", "got first\n"},
		{"cat\nrest of\nthe input", "rest of\nthe input"},
		{"head -c 6 >/dev/null; cat\n12345\necho no\n", "echo no\n"}, // head may only read these
		{"while read -r x; do echo \"<$x>\"; done\na\nb\n", "<a>\n<b>\n"},
		{"f() {\n  read x; echo \"f $x\"\n}\nf\nline\necho end\n", "f line\nend\n"},
		{"cat <<E\nhere\nE\necho after\n", "here\nafter\n"},
		{"echo a\nexit 3\n)garbage(\x00\xff", "a\nstatus 3"},
		{"echo a\nif )\necho no\n", "a\nbsh: line 2: `)` can only be used to close a subshell\nstatus 2"},
		{"echo a; if )\necho no\n", "bsh: line 1: `)` can only be used to close a subshell\nstatus 2"},
		{"echo no newline", "no newline\n"},
		{"trap 'echo bye' EXIT\necho a\n)\n", "a\nbsh: line 3: `)` can only be used to close a subshell\nbye\nstatus 2"},
		{"set -e\nfalse\necho no\n", "status 1"},
		{"shopt -s extglob\necho +(a|b)\n", "+(a|b)\n"},
		{"echo $LINENO\n\necho $LINENO\n", "1\n3\n"},
	} {
		if strings.HasPrefix(tc.script, "head") {
			// Not all versions of head read just what they need from a pipe.
			tc.script = strings.Replace(tc.script, "head -c 6", "dd bs=6 count=1 2>/dev/null", 1)
		}
		path := write(t, filepath.Join(dir, "in"), tc.script, 0o644)
		file, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		cmd := command(t, dir)
		cmd.Stdin = file
		if got := output(t, cmd); got != tc.want {
			t.Errorf("%q from a file: got %q, want %q", tc.script, got, tc.want)
		}
		file.Close()

		cmd = command(t, dir, "-s", "arg")
		cmd.Stdin = strings.NewReader(tc.script) // copied to a pipe
		if got := output(t, cmd); got != tc.want {
			t.Errorf("%q from a pipe: got %q, want %q", tc.script, got, tc.want)
		}

		if !strings.Contains(tc.script, "read") && !strings.Contains(tc.script, "dd") && !strings.HasPrefix(tc.script, "cat\n") {
			want := strings.ReplaceAll(tc.want, "bsh: line", "./in: line")
			if got := output(t, command(t, dir, "./in")); got != want {
				t.Errorf("%q as a script: got %q, want %q", tc.script, got, want)
			}
		}
	}
}

// A command runs as soon as its line was read, not once the input ends.
func TestScriptIsRunWhileRead(t *testing.T) {
	cmd := command(t, t.TempDir())
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	for i := range 3 {
		line := fmt.Sprintf("line %d\n", i)
		io.WriteString(in, "echo "+line)
		got := make([]byte, len(line))
		if _, err := io.ReadFull(out, got); err != nil || string(got) != line {
			t.Fatalf("got %q, %v; want %q", got, err, line)
		}
	}
	in.Close()
	if err := cmd.Wait(); err != nil {
		t.Error(err)
	}
}

func TestStartupFiles(t *testing.T) {
	for _, tc := range []struct{ name, rc, want string }{
		{"return", "echo a\nreturn\necho b\n", "a\n[]\n"},
		{"PS1 tells that it is interactive", `[ -z "$PS1" ] && return` + "\nx=set\n", "[set]\n"},
		{"syntax error", "x=set\necho a\n)\necho b\n", "a\nFILE: line 3: `)` can only be used to close a subshell\n[set]\n"},
		{"BASH_SOURCE", `x=${BASH_SOURCE[0]}` + "\n", "[FILE]\n"},
		{"arguments", "set -- a b\nx=$#\n", "[2]\n"},
		{"failed expansion", "x=1\ny=${z?bad}\nx=2\n", "bsh: z: bad\n[2]\n"},
		{"exit", "echo a\nexit 4\n", "a\nstatus 4"},
	} {
		dir := t.TempDir()
		rc := write(t, filepath.Join(dir, "rc"), tc.rc, 0o644)
		want := strings.ReplaceAll(tc.want, "FILE", rc)
		if got := output(t, command(t, dir, "--rcfile", rc, "-ic", `echo "[$x]"`)); got != want {
			t.Errorf("%s: got %q, want %q", tc.name, got, want)
		}
	}
}

// The system's profile must not replace bsh's own prompt with one for bash, as
// macOS's does if there is a PS1.
func TestLoginPrompt(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("depends on the system's /etc/profile")
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, ".profile"), `echo "profile [$PS1]"`+"\n", 0o644)
	const want = `profile [\s-\v\$ ]` + "\n" + `[\s-\v\$ ]` + "\n"
	if got := output(t, command(t, dir, "-lic", `echo "[$PS1]"`)); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestEnvironment(t *testing.T) {
	dir := t.TempDir()
	env := write(t, filepath.Join(dir, "env"), "echo env $1\n", 0o644)
	script := write(t, filepath.Join(dir, "script"), "echo script\n", 0o644)
	for _, tc := range []struct {
		env  []string
		args []string
		want string
	}{
		{[]string{"BASH_ENV=" + env}, []string{"-c", "echo c", "n", "arg"}, "env arg\nc\n"},
		{[]string{"BASH_ENV=$HOME/env"}, []string{script}, "env\nscript\n"},
		{[]string{"BASH_ENV=" + env}, []string{"--norc", "-ic", "echo c"}, "c\n"},
		{[]string{"BASH_ENV=/nonexistent"}, []string{"-c", "echo c"}, "c\n"},
		{[]string{"PS1=x", "PS2=y"}, []string{"-c", `echo "[$PS1$PS2]"`}, "[]\n"},
		{[]string{"SHLVL=3"}, []string{"-c", "echo $SHLVL"}, "4\n"},
		{[]string{"SHLVL=x"}, []string{"-c", "echo $SHLVL"}, "1\n"},
		{[]string{"SHLVL=-5"}, []string{"-c", "echo $SHLVL"}, "1\n"},
	} {
		cmd := command(t, dir, tc.args...)
		cmd.Env = append(cmd.Env, tc.env...)
		if got := output(t, cmd); got != tc.want {
			t.Errorf("%s bsh %q: got %q, want %q", tc.env, tc.args, got, tc.want)
		}
	}
	// Without PATH, there is a default one.
	cmd := command(t, dir, "-c", "ls -d /; env")
	cmd.Env = []string{"BSH_TEST_MAIN=1"}
	if got := output(t, cmd); !strings.HasPrefix(got, "/\n") || strings.Contains(got, "PATH=") {
		t.Errorf("without PATH: %q", got)
	}
}

// A limit for read must also work for input which isn't from the shell itself.
func TestReadTimeout(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	io.WriteString(w, "part")
	cmd := command(t, t.TempDir(), "-c", `read -t 0; echo $?
		read -t 0.2 x; echo "$? $x"
		read -t 0; echo $?
		trap 'echo trapped' USR1; (sleep 0.2; kill -USR1 $$) &
		read -t 0.5 x; echo "$? $x"`)
	cmd.Stdin = r
	start := time.Now()
	if got, want := output(t, cmd), "0\n142 part\n1\ntrapped\n142 \n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Errorf("took %v", d)
	}
}

// startScript starts a script in its own process group and waits until it says
// that it is ready. rest returns the output after that, once it has ended.
func startScript(t *testing.T, script string) (cmd *exec.Cmd, rest func() string) {
	t.Helper()
	cmd = command(t, t.TempDir(), "-c", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	timer := time.AfterFunc(20*time.Second, func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	t.Cleanup(func() {
		timer.Stop()
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // also if the test failed
		r.Close()
	})
	if _, err := io.ReadFull(r, make([]byte, len("ready\n"))); err != nil {
		t.Fatal(err)
	}
	out := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		out <- string(b)
	}()
	return cmd, func() string {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // what the script left behind
		return <-out
	}
}

// How a script ends when it gets a signal, like bash 5.3 does.
func TestSignals(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for processes")
	}
	const child = `sh -c 'trap "echo handled; exit 3" INT; echo ready; while :; do sleep 0.05; done'`
	for _, tc := range []struct {
		name, script string
		sig          syscall.Signal
		group        bool
		out          string
		died         bool // of the signal
	}{
		{"int ends the program and the script", "echo ready; sleep 9; echo no", syscall.SIGINT, true, "", true},
		{"a program handles int", child + "; echo after $?", syscall.SIGINT, true, "handled\nafter 3\n", false},
		{"int while busy", "echo ready; while :; do :; done", syscall.SIGINT, true, "", true},
		{"int with an EXIT trap", "trap 'echo bye' EXIT; echo ready; sleep 9; echo no", syscall.SIGINT, true, "bye\n", true},
		{"term with an EXIT trap", "trap 'echo bye' EXIT; echo ready; while :; do :; done", syscall.SIGTERM, false, "bye\n", true},
		{"hup with an EXIT trap", "trap 'echo bye' EXIT; echo ready; while :; do :; done", syscall.SIGHUP, false, "bye\n", true},
		{"term", "echo ready; while :; do :; done", syscall.SIGTERM, false, "", true},
		{"trapped int", "trap 'echo got; exit 5' INT; echo ready; while :; do :; done", syscall.SIGINT, true, "got\n", false},
		{"int in a subshell", "(echo ready; sleep 9; echo no); echo no", syscall.SIGINT, true, "", true},
		{"int while waiting for a job", "sleep 9 & echo ready; wait; echo no", syscall.SIGINT, true, "", true},
		{"int in a pipeline", "{ echo ready; sleep 9; } | cat; echo no", syscall.SIGINT, true, "", true},
	} {
		if tc.sig == syscall.SIGINT && signal.Ignored(tc.sig) {
			continue // as when the tests run in the background, so the scripts ignore it too
		}
		cmd, rest := startScript(t, tc.script)
		time.Sleep(100 * time.Millisecond) // until the program runs
		pid := cmd.Process.Pid
		if tc.group {
			pid = -pid
		}
		if err := syscall.Kill(pid, tc.sig); err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
		var exit *exec.ExitError
		err := cmd.Wait()
		died := errors.As(err, &exit) && exit.Sys().(syscall.WaitStatus).Signaled() && exit.Sys().(syscall.WaitStatus).Signal() == tc.sig
		if out := rest(); died != tc.died || out != tc.out {
			t.Errorf("%s: %v with output %q; want it to die of the signal: %v, with %q", tc.name, err, out, tc.died, tc.out)
		}
	}
}

// Sourced files run line by line, too.
func TestSource(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "bad"), "echo one\nx=2\nif )\necho no\n", 0o644)
	write(t, filepath.Join(dir, "early"), "echo early $1\nreturn 3\n)\n", 0o644)
	write(t, filepath.Join(dir, "alias"), "shopt -s expand_aliases\nalias hi='echo aliased'\nhi there\n", 0o644)
	write(t, filepath.Join(dir, "reads"), "read x; echo \"[$x]\"\n"+strings.Repeat("n=$((n+1))\n", 5000)+"echo $n\n", 0o644)
	write(t, filepath.Join(dir, "self"), "echo 'echo no' >self\n"+strings.Repeat("n=$((n+1))\n", 5000)+"echo $n\n", 0o644)
	const err = "./bad: line 3: `)` can only be used to close a subshell\n"
	for _, tc := range []struct{ script, want string }{
		{"source ./bad; echo $? $x", "one\n" + err + "2 2\n"},
		{". ./early arg; echo $?", "early arg\n3\n"},
		{". ./alias", "aliased there\n"},
		{"f() { . ./early $1; }; for i in 1 2 3 4 5 6 7 8; do f $i; done; echo $?", "early 1\nearly 2\nearly 3\nearly 4\nearly 5\nearly 6\nearly 7\nearly 8\n3\n"},
		{"source <(echo 'echo sub; false'); echo $?", "sub\n1\n"},
		{"false; source /dev/null; echo $?", "0\n"},
		{"set -e; source ./bad; echo no", "one\n" + err + "status 2"},
		// The file is read as a whole before any of it runs.
		{". /dev/stdin <reads", "[]\n5000\n"},
		{"cat reads | . /dev/stdin", "[]\n5000\n"},
		{". ./self; . ./self", "5000\nno\n"},
		{". /; echo $?", "bsh: line 1: .: /: is a directory\n1\n"},
	} {
		if got := output(t, command(t, dir, "-c", tc.script)); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.script, got, tc.want)
		}
	}
}

// Loops that read lines from what the shell was given, whether compiled or not.
func TestReadLoops(t *testing.T) {
	var in, want strings.Builder
	for i := range 500 {
		fmt.Fprintf(&in, "line %d\n", i)
		fmt.Fprintf(&want, "%d\n", i)
	}
	dir := t.TempDir()
	path := write(t, filepath.Join(dir, "in"), in.String()+"rest", 0o644)
	for _, script := range []string{
		`while read -r a b; do echo "$b"; done; echo "end $a"`,
		`for ((i=0;i<500;i++)); do read -r a b; echo "$b"; done; echo "end $(cat)"`,
		`f() { read -r a b; echo "$b"; }; for ((i=0;i<500;i++)); do f; done; read -t 5 a; echo "end $a"`,
		`while read -t 5 a b; do echo "$b"; done; echo "end $a"`,
	} {
		file, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		cmd := command(t, dir, "-c", script)
		cmd.Stdin = file
		if got := output(t, cmd); got != want.String()+"end rest\n" {
			t.Errorf("%s from a file: got %q", script, got)
		}
		file.Close()
		cmd = command(t, dir, "-c", script)
		cmd.Stdin = strings.NewReader(in.String() + "rest")
		if got := output(t, cmd); got != want.String()+"end rest\n" {
			t.Errorf("%s from a pipe: got %q", script, got)
		}
	}
}
