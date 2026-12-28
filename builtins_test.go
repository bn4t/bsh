//go:build unix

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestProcessBuiltins runs builtins which change the process, or read its
// state, in a bsh of their own.
func TestProcessBuiltins(t *testing.T) {
	dir := t.TempDir()
	// As a program which finds itself as "bash" to get exported functions.
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(self, filepath.Join(dir, "bash")); err != nil {
		t.Fatal(err)
	}
	tests := []struct{ name, in, want string }{
		{
			"exported functions",
			`f() { echo "in f $1"; }; export -f f; bash --norc --nohistory -c 'f x; f y'`,
			"in f x\nin f y\n",
		},
		{
			"inherited umask",
			`umask 027; bash --norc --nohistory -c 'umask; umask -S; >new; ls -l new | cut -c1-10'; (umask 0; sh -c umask); sh -c umask`,
			"0027\nu=rwx,g=rx,o=\n-rw-r-----\n0000\n0027\n",
		},
		{
			"umask of another subshell",
			`umask 022; (umask 077; for i in {1..100}; do sh -c :; done) &
			for i in {1..2000}; do echo x >f$i; done; wait; ls -l | grep -c '^-rw-r--r--'`,
			"2000\n",
		},
		{
			"files created with a umask",
			`umask 027; ln -s target link; echo a >link; cat target; echo b >target; echo c >>target; cat target; ls -l target | cut -c1-10
			set -C; echo x >target; echo $?; echo y >new; echo z >|new; cat new; set +C; echo q >nodir/x; echo $?; ln -s loop loop; echo q >loop; echo $?
			exec 5<>rw; echo hi >&5; cat rw; ls -l rw | cut -c1-10; mkfifo p; echo fifo >p & cat p; wait`,
			"a\nb\nc\n-rw-r-----\n1\nz\n1\n1\nhi\n-rw-r-----\nfifo\n",
		},
		{
			"open files",
			`ulimit -Sn 100; bash --norc --nohistory -c 'ulimit -n'; sh -c 'ulimit -n'; ulimit -n`,
			"100\n100\n100\n",
		},
		{
			"limits of a subshell",
			`ulimit -n 200; (ulimit -n 100; ulimit -n; sh -c 'ulimit -n'); ulimit -n; sh -c 'ulimit -n'
			(ulimit -t 50; ulimit -t; sh -c 'ulimit -t'); ulimit -t; sh -c 'ulimit -t'; echo $(ulimit -n 50; sh -c 'ulimit -n')
			(ulimit -n 100; ulimit -n 150 2>/dev/null; echo $?; (ulimit -n 90; sh -c 'ulimit -n'); sh -c 'ulimit -n')`,
			"100\n100\n200\n200\n50\n50\nunlimited\nunlimited\n50\n1\n90\n100\n",
		},
		{
			"arguments of ulimit",
			`ulimit -n abc 2>/dev/null; echo $?; ulimit -Z 2>/dev/null; echo $?; ulimit -Sn 100; ulimit -Sn; ulimit -n 99; ulimit -Hn; ulimit -c 0; ulimit -c; ulimit -t -c | tr -s ' '; ulimit -Sf 1; ulimit -f; printf '%1000s' x | cat >f; wc -c <f | tr -d ' '`,
			"1\n2\n100\n99\n0\ncpu time (seconds, -t) unlimited\ncore file size (blocks, -c) 0\n1\n1000\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cmd := exec.Command(self, "--norc", "--nohistory", "-c", test.in)
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(), "BSH_TEST_MAIN=1", "PATH="+dir+":"+os.Getenv("PATH"))
			out, err := cmd.Output()
			if err != nil {
				t.Errorf("%v", err)
			}
			if string(out) != test.want {
				t.Errorf("wrong output in %q:\nwant: %q\ngot:  %q", test.in, test.want, out)
			}
		})
	}
}
