package shell

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The commands of a script on standard input share it, so that whatever they
// read has to start at the line after the one which runs them.
func TestScriptReader(t *testing.T) {
	long := strings.Repeat("x", 100_000) + "\n"
	text := "one\n\nthree\n" + long + "last"
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	go func() {
		io.WriteString(pw, text)
		pw.Close()
	}()
	path := filepath.Join(t.TempDir(), "script")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	defer func(stdin *os.File) { os.Stdin = stdin }(os.Stdin)
	for name, f := range map[string]*os.File{"pipe": pr, "file": file} {
		os.Stdin = f
		l := newScriptReader(f, func([]byte) {})
		buf := make([]byte, 4096)
		line := func() string {
			var sb strings.Builder
			for !strings.HasSuffix(sb.String(), "\n") {
				n, err := l.Read(buf)
				sb.Write(buf[:n])
				if err == io.EOF {
					break
				} else if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
			}
			return sb.String()
		}
		if got := line(); got != "one\n" {
			t.Errorf("%s: first line is %q", name, got)
		}
		// Another program reads the empty line and the start of the next.
		other := make([]byte, 3)
		if _, err := io.ReadFull(f, other); err != nil || string(other) != "\nth" {
			t.Errorf("%s: the rest starts with %q, %v", name, other, err)
		}
		if got := line(); got != "ree\n" {
			t.Errorf("%s: third line is %q", name, got)
		}
		if got := line(); got != long {
			t.Errorf("%s: long line has %d bytes", name, len(got))
		}
		if got := line(); got != "last" {
			t.Errorf("%s: last line is %q", name, got)
		}
		if n, err := l.Read(buf); n != 0 || err != io.EOF {
			t.Errorf("%s: got %d, %v at the end", name, n, err)
		}
	}
}
