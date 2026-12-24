//go:build !js

package interp

import (
	"io"
	"os"
)

// readAhead lets [Runner.readLine] read more than a byte at a time from
// regular files, as it can seek back to what it didn't use. Anything else
// using the file, such as a program run in a loop reading lines from it, then
// continues right after the line, like when reading each byte on its own.
type readAhead struct {
	file    *os.File // the last file which was read from
	regular bool     // whether it can be read ahead
	buf     []byte
}

// readAheadSize is how much to read at once: longer than most lines, but not
// so long that copying it takes longer than the system call.
const readAheadSize = 1 << 10

// buffer returns a buffer to read from f into, which has room for a single
// byte unless f can be read ahead.
func (ra *readAhead) buffer(f *os.File) []byte {
	if ra.file != f {
		info, err := f.Stat()
		ra.file, ra.regular = f, err == nil && info.Mode().IsRegular()
	}
	if ra.buf == nil {
		ra.buf = make([]byte, readAheadSize)
	}
	if !ra.regular {
		return ra.buf[:1]
	}
	return ra.buf
}

// unread gives back the last n bytes read.
func (ra *readAhead) unread(n int) error {
	if n == 0 {
		return nil
	}
	_, err := ra.file.Seek(-int64(n), io.SeekCurrent)
	return err
}
