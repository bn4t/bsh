//go:build js

package interp

import "context"

// inputModeOf always reads a byte at a time, as js/wasm has no files to seek in.
func inputModeOf(stdinFile) inputMode { return inputBytes }

func seekBack(stdinFile, int) error { return nil }

// inputReady and waitInput can't tell whether reading would block.
func inputReady(stdinFile, int) bool { return true }

func inputSize(stdinFile) int { return 0 }

func readsLines(stdinFile) bool { return false }

func setReadMode(stdinFile, bool, bool) (restore func()) { return func() {} }

func waitInput(context.Context, stdinFile) error { return nil }
