package editor

import (
	"unicode"
	"unicode/utf8"

	"github.com/bn4t/bsh/internal/term"
)

// Pure helpers over a rune buffer. Positions are rune offsets.

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || unicode.IsMark(r)
}

// joined reports whether buf[i] is part of the same character as the rune
// before it: an accent, or something that makes up an emoji.
func joined(buf []rune, i int) bool {
	const joiner = 0x200D
	flag := func(r rune) bool { return r >= 0x1F1E6 && r <= 0x1F1FF }
	r := buf[i]
	if r < 0x300 || buf[i-1] < 0x20 {
		return false
	}
	if flag(r) {
		n := 0 // two of them make a flag
		for i > n && flag(buf[i-n-1]) {
			n++
		}
		return n%2 == 1
	}
	return term.RuneWidth(r) == 0 || r >= 0x1F3FB && r <= 0x1F3FF || i > 1 && buf[i-1] == joiner
}

// charLeft returns the start of the character before pos.
func charLeft(buf []rune, pos int) int {
	for pos > 0 {
		pos--
		if pos == 0 || !joined(buf, pos) {
			break
		}
	}
	return pos
}

// charRight returns the end of the character at pos.
func charRight(buf []rune, pos int) int {
	if pos < len(buf) {
		pos++
	}
	for pos < len(buf) && joined(buf, pos) {
		pos++
	}
	return pos
}

// wordLeft returns the start of the word before pos (alnum words, like
// emacs/readline M-b).
func wordLeft(buf []rune, pos int) int {
	for pos > 0 && !isWordRune(buf[pos-1]) {
		pos--
	}
	for pos > 0 && isWordRune(buf[pos-1]) {
		pos--
	}
	return pos
}

// wordRight returns the end of the word after pos (M-f).
func wordRight(buf []rune, pos int) int {
	for pos < len(buf) && !isWordRune(buf[pos]) {
		pos++
	}
	for pos < len(buf) && isWordRune(buf[pos]) {
		pos++
	}
	return pos
}

// bigWordLeft returns the start of the whitespace-delimited word before pos
// (readline's C-w unix-word-rubout).
func bigWordLeft(buf []rune, pos int) int {
	for pos > 0 && unicode.IsSpace(buf[pos-1]) {
		pos--
	}
	for pos > 0 && !unicode.IsSpace(buf[pos-1]) {
		pos--
	}
	return pos
}

// lineBounds returns the start and end offsets of the logical line holding pos.
func lineBounds(buf []rune, pos int) (start, end int) {
	start = pos
	for start > 0 && buf[start-1] != '\n' {
		start--
	}
	end = pos
	for end < len(buf) && buf[end] != '\n' {
		end++
	}
	return start, end
}

// lineCol returns the line index and column of pos.
func lineCol(buf []rune, pos int) (line, col int) {
	start := 0
	for i := range pos {
		if buf[i] == '\n' {
			line++
			start = i + 1
		}
	}
	return line, pos - start
}

// countLines returns how many logical lines buf has.
func countLines(buf []rune) int {
	n := 1
	for _, r := range buf {
		if r == '\n' {
			n++
		}
	}
	return n
}

// posOf returns the offset of (line, col), clamping col to the line length.
func posOf(buf []rune, line, col int) int {
	l, start := 0, 0
	for i, r := range buf {
		if l == line {
			break
		}
		if r == '\n' {
			l++
			start = i + 1
		}
	}
	_, end := lineBounds(buf, start)
	if start+col > end {
		return end
	}
	pos := start + col
	for pos > start && pos < len(buf) && joined(buf, pos) {
		pos--
	}
	return pos
}

// commonPrefix returns the longest common prefix of ss.
func commonPrefix(ss []string) string {
	if len(ss) == 0 {
		return ""
	}
	p := ss[0]
	for _, s := range ss[1:] {
		n := 0
		for n < len(p) && n < len(s) && p[n] == s[n] {
			n++
		}
		p = p[:n]
	}
	for len(p) < len(ss[0]) && len(p) > 0 && !utf8.RuneStart(ss[0][len(p)]) {
		p = p[:len(p)-1] // don't split a character
	}
	return p
}
