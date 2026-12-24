//go:build js

package interp

// readAhead reads a byte at a time, as js/wasm has no files to seek in.
type readAhead struct{ buf [1]byte }

func (ra *readAhead) buffer(stdinFile) []byte { return ra.buf[:] }

func (ra *readAhead) unread(int) error { return nil }
