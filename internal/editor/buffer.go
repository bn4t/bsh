package editor

import "unicode"

// Pure helpers over a rune buffer. Positions are rune offsets.

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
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
	return start + col
}

// commonPrefix returns the longest common prefix of ss.
func commonPrefix(ss []string) string {
	if len(ss) == 0 {
		return ""
	}
	p := []rune(ss[0])
	for _, s := range ss[1:] {
		r := []rune(s)
		n := 0
		for n < len(p) && n < len(r) && p[n] == r[n] {
			n++
		}
		p = p[:n]
	}
	return string(p)
}
