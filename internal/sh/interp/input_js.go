//go:build js

package interp

// inputModeOf always reads a byte at a time, as js/wasm has no files to seek in.
func inputModeOf(stdinFile) inputMode { return inputBytes }

func seekBack(stdinFile, int) error { return nil }
