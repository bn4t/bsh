//go:build unix

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestStdinScript runs scripts given on standard input, which their commands
// read from as well. The output is that of Bash 5.3.
func TestStdinScript(t *testing.T) {
	big := "x='" + strings.Repeat("some words of a longer text\n", 5000) + "'\necho ${#x}\n"
	for _, test := range []struct{ in, want string }{
		{"echo a\nread x\nb c\necho \"<$x>\"\n", "a\n<b c>\n"},
		{"echo a; cat\nb\necho c", "a\nb\necho c"},
		{"while read x; do echo \"<$x>\"; done; echo end\n1\n2\n", "<1>\n<2>\nend\n"},
		{"(read x; echo $x)\nsub\nhead -n 0\necho after\n", "sub\nafter\n"},
		{"shopt -s expand_aliases\nalias a='echo alias'\na b\n", "alias b\n"},
		{"echo a\nif; then\necho b\n", "a\nexit status 2"},
		{"echo a\nexit 3\nif; then\n", "a\nexit status 3"},
		{"cat <<A; read x; echo $x\nbody\nA\nnext\necho end", "body\nnext\nend\n"},
		{big, "140000\n"},
	} {
		path := filepath.Join(t.TempDir(), "script")
		if err := os.WriteFile(path, []byte(test.in), 0o600); err != nil {
			t.Fatal(err)
		}
		file, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		for _, pipe := range []bool{false, true} {
			if pipe && strings.Contains(test.in, "head") {
				continue // which may read ahead
			}
			cmd := exec.Command(os.Args[0], "--norc", "--nohistory")
			cmd.Env = append(os.Environ(), "BSH_TEST_MAIN=1")
			if cmd.Stdin = file; pipe {
				cmd.Stdin = strings.NewReader(test.in)
			}
			out, err := cmd.Output()
			got := string(out)
			if err != nil {
				got += err.Error()
			}
			if got != test.want {
				t.Errorf("wrong output for %.100q (pipe: %v):\nwant: %q\ngot:  %q", test.in, pipe, test.want, got)
			}
		}
	}
}
