package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/bn4t/bsh/internal/sh/interp"
)

// OpenScript opens a script given on the command line, which may also be in
// $PATH. If it can't be run, it returns the exit status for that.
func OpenScript(name string) (f *os.File, status int, err error) {
	f, err = os.Open(name)
	if errors.Is(err, os.ErrNotExist) && !strings.Contains(name, "/") {
		for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
			path := filepath.Join(dir, name)
			if fi, statErr := os.Stat(path); statErr == nil && fi.Mode().IsRegular() {
				f, err = os.Open(path)
				break
			}
		}
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, 127, scriptError(name, err)
	} else if err != nil {
		return nil, 126, scriptError(name, err)
	}
	info, err := f.Stat()
	if err == nil && info.IsDir() {
		err = syscall.EISDIR
	}
	if err == nil && info.Mode().IsRegular() {
		var sample [80]byte
		n, _ := f.ReadAt(sample[:], 0)
		if line, _, _ := bytes.Cut(sample[:n], []byte("\n")); bytes.HasPrefix(line, []byte("\x7fELF")) || bytes.IndexByte(line, 0) >= 0 {
			err = errors.New("cannot execute binary file")
		}
	}
	if err != nil {
		f.Close()
		return nil, 126, scriptError(name, err)
	}
	return f, 0, nil
}

func scriptError(name string, err error) error {
	return fmt.Errorf("%s: %s", name, interp.ErrText(err))
}

// scriptReader reads a script line by line.
//
// If the commands of the script have the same input, like those of a script on
// standard input, it leaves the input where the line ends, so that they can
// read what follows. That takes reading single bytes, unless it is a file.
type scriptReader struct {
	r      io.Reader
	shared *os.File // r, if the commands have it too
	seek   bool     // whether shared can go back
	buf    []byte   // what was read but not returned yet
	mem    []byte   // where buf is
	pos    int64    // with seek: where buf starts in the file
	err    error
	echo   func(line []byte) // for set -v
}

func newScriptReader(r io.Reader, echo func(line []byte)) *scriptReader {
	s := &scriptReader{r: r, echo: echo}
	f, ok := r.(*os.File)
	if !ok {
		return s
	}
	in, err1 := os.Stdin.Stat()
	info, err2 := f.Stat()
	if f == os.Stdin || err1 == nil && err2 == nil && !info.Mode().IsRegular() && os.SameFile(in, info) {
		s.shared = f
		if s.seek = err2 == nil && info.Mode().IsRegular(); s.seek {
			s.pos, err1 = f.Seek(0, io.SeekCurrent)
			s.seek = err1 == nil
		}
	}
	return s
}

func (s *scriptReader) Read(p []byte) (n int, err error) {
	switch {
	case s.shared != nil && !s.seek:
		for n < len(p) && (n == 0 || p[n-1] != '\n') && s.err == nil {
			var k int
			k, s.err = s.shared.Read(p[n : n+1])
			n += k
		}
	default:
		if s.seek {
			// A command may have read some of it.
			if pos, err := s.shared.Seek(0, io.SeekCurrent); err == nil && pos != s.pos {
				s.pos, s.buf, s.err = pos, nil, nil
			}
		}
		if len(s.buf) == 0 && s.err == nil {
			if s.mem == nil {
				s.mem = make([]byte, 32<<10)
			}
			n, s.err = s.r.Read(s.mem)
			s.buf = s.mem[:n]
		}
		line := s.buf
		if i := bytes.IndexByte(line, '\n'); i >= 0 {
			line = line[:i+1]
		}
		n = copy(p, line)
		s.buf = s.buf[n:]
		if s.seek {
			s.pos += int64(n)
			if _, err := s.shared.Seek(s.pos, io.SeekStart); err != nil {
				return n, err
			}
		}
	}
	if n > 0 {
		s.echo(p[:n])
		return n, nil
	}
	return 0, s.err
}

// Done reports whether there is nothing left to read, as far as is known.
func (s *scriptReader) Done() bool {
	r, ok := s.r.(interface{ Len() int })
	return ok && r.Len() == 0 && len(s.buf) == 0
}

// scriptReader returns a reader for a script, which prints its lines while the
// verbose option is on.
func (sh *Shell) scriptReader(r io.Reader) io.Reader {
	return newScriptReader(r, func(line []byte) {
		if sh.runner.Option("verbose") {
			os.Stderr.Write(line)
			if !bytes.HasSuffix(line, []byte("\n")) {
				fmt.Fprintln(os.Stderr)
			}
		}
	})
}

// ListOptions prints the shell's options, for an -o, +o, -O or +O on the
// command line without the name of one.
func (sh *Shell) ListOptions(flag string) {
	list := map[string]string{"-o": "set -o", "+o": "set +o", "-O": "shopt", "+O": "shopt -p"}[flag]
	sh.runInteractive(context.Background(), list, "")
}
