package internal

import (
	"unicode/utf8"
	"unsafe"
)

// CharIndex counts and slices the characters of strings. It remembers the
// last long string, so that a loop over its characters, using their positions,
// doesn't go over the entire string each time.
type CharIndex struct {
	str   string
	ascii bool
	count int
	offs  []int // of every charStep-th character, unless ascii
}

const (
	charStep = 64
	// longString is the size from which on it is worth remembering a string.
	longString = 128
)

// ASCII reports whether a string only has characters of a single byte.
func (c *CharIndex) ASCII(str string) bool {
	if len(str) < longString {
		return isASCII(str)
	}
	c.load(str)
	return c.ascii
}

// Count returns the number of characters in a string, where each byte which
// isn't part of valid UTF-8 counts as one.
func (c *CharIndex) Count(str string) int {
	if len(str) < longString {
		return utf8.RuneCountInString(str)
	}
	c.load(str)
	if c.ascii {
		return len(str)
	}
	return c.count
}

// Slice returns the characters of a string from one position up to another,
// which must not be beyond its end.
func (c *CharIndex) Slice(str string, from, to int) string {
	if c.ASCII(str) {
		return str[from:to]
	}
	start, pos := 0, 0
	if len(str) >= longString {
		start, pos = c.offs[from/charStep], from/charStep*charStep
	}
	start += charsSize(str[start:], from-pos)
	end, pos := start, from
	if len(str) >= longString && to/charStep > from/charStep {
		end, pos = c.offs[to/charStep], to/charStep*charStep
	}
	end += charsSize(str[end:], to-pos)
	return str[start:end]
}

// charsSize returns the size of the first n characters of a string.
func charsSize(str string, n int) int {
	size := 0
	for ; n > 0; n-- {
		_, w := utf8.DecodeRuneInString(str[size:])
		size += w
	}
	return size
}

func (c *CharIndex) load(str string) {
	base, start := uintptr(unsafe.Pointer(unsafe.StringData(c.str))), uintptr(unsafe.Pointer(unsafe.StringData(str)))
	if start == base && len(str) == len(c.str) {
		return
	}
	if c.ascii && start >= base && start+uintptr(len(str)) <= base+uintptr(len(c.str)) {
		return // a part of it, such as after s=${s:1}
	}
	c.str, c.ascii, c.count, c.offs = str, isASCII(str), 0, c.offs[:0]
	if c.ascii {
		return
	}
	for i := range str {
		if c.count%charStep == 0 {
			c.offs = append(c.offs, i)
		}
		c.count++
	}
	if c.count%charStep == 0 {
		c.offs = append(c.offs, len(str))
	}
}

func isASCII(s string) bool {
	for len(s) >= 8 {
		if (s[0]|s[1]|s[2]|s[3]|s[4]|s[5]|s[6]|s[7])&utf8.RuneSelf != 0 {
			return false
		}
		s = s[8:]
	}
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}
