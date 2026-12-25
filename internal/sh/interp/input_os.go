//go:build !js

package interp

import "io"

// inputModeOf returns how to read lines from a file, given that others may
// read from it too.
func inputModeOf(f stdinFile) inputMode {
	if info, err := f.Stat(); err == nil && info.Mode().IsRegular() {
		return inputFile
	}
	return inputBytes
}

// seekBack gives back the last n bytes read from a regular file.
func seekBack(f stdinFile, n int) error {
	_, err := f.Seek(-int64(n), io.SeekCurrent)
	return err
}
