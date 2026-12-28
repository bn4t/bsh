package term

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// wide lists the ranges of runes that take two cells: East Asian Wide and
// Fullwidth characters, and emoji shown in emoji presentation.
var wide = [][2]rune{
	{0x1100, 0x115F}, {0x231A, 0x231B}, {0x2329, 0x232A}, {0x23E9, 0x23EC},
	{0x23F0, 0x23F0}, {0x23F3, 0x23F3}, {0x25FD, 0x25FE}, {0x2614, 0x2615},
	{0x2648, 0x2653}, {0x267F, 0x267F}, {0x2693, 0x2693}, {0x26A1, 0x26A1},
	{0x26AA, 0x26AB}, {0x26BD, 0x26BE}, {0x26C4, 0x26C5}, {0x26CE, 0x26CE},
	{0x26D4, 0x26D4}, {0x26EA, 0x26EA}, {0x26F2, 0x26F3}, {0x26F5, 0x26F5},
	{0x26FA, 0x26FA}, {0x26FD, 0x26FD}, {0x2705, 0x2705}, {0x270A, 0x270B},
	{0x2728, 0x2728}, {0x274C, 0x274C}, {0x274E, 0x274E}, {0x2753, 0x2755},
	{0x2757, 0x2757}, {0x2795, 0x2797}, {0x27B0, 0x27B0}, {0x27BF, 0x27BF},
	{0x2B1B, 0x2B1C}, {0x2B50, 0x2B50}, {0x2B55, 0x2B55}, {0x2E80, 0x303E},
	{0x3041, 0x33FF}, {0x3400, 0x4DBF}, {0x4E00, 0x9FFF}, {0xA000, 0xA4CF},
	{0xA960, 0xA97F}, {0xAC00, 0xD7A3}, {0xF900, 0xFAFF}, {0xFE10, 0xFE19},
	{0xFE30, 0xFE6F}, {0xFF00, 0xFF60}, {0xFFE0, 0xFFE6}, {0x16FE0, 0x16FE4},
	{0x17000, 0x18AFF}, {0x1B000, 0x1B2FF}, {0x1F004, 0x1F004}, {0x1F0CF, 0x1F0CF},
	{0x1F18E, 0x1F18E}, {0x1F191, 0x1F19A}, {0x1F200, 0x1F202}, {0x1F210, 0x1F23B},
	{0x1F240, 0x1F248}, {0x1F250, 0x1F251}, {0x1F260, 0x1F265}, {0x1F300, 0x1F320},
	{0x1F32D, 0x1F335}, {0x1F337, 0x1F37C}, {0x1F37E, 0x1F393}, {0x1F3A0, 0x1F3CA},
	{0x1F3CF, 0x1F3D3}, {0x1F3E0, 0x1F3F0}, {0x1F3F4, 0x1F3F4}, {0x1F3F8, 0x1F43E},
	{0x1F440, 0x1F440}, {0x1F442, 0x1F4FC}, {0x1F4FF, 0x1F53D}, {0x1F54B, 0x1F54E},
	{0x1F550, 0x1F567}, {0x1F57A, 0x1F57A}, {0x1F595, 0x1F596}, {0x1F5A4, 0x1F5A4},
	{0x1F5FB, 0x1F64F}, {0x1F680, 0x1F6C5}, {0x1F6CC, 0x1F6CC}, {0x1F6D0, 0x1F6D2},
	{0x1F6D5, 0x1F6D7}, {0x1F6DC, 0x1F6DF}, {0x1F6EB, 0x1F6EC}, {0x1F6F4, 0x1F6FC},
	{0x1F7E0, 0x1F7EB}, {0x1F7F0, 0x1F7F0}, {0x1F90C, 0x1F93A}, {0x1F93C, 0x1F945},
	{0x1F947, 0x1F9FF}, {0x1FA70, 0x1FAFF}, {0x20000, 0x2FFFD}, {0x30000, 0x3FFFD},
}

// RuneWidth returns the number of cells r takes: 0, 1 or 2.
func RuneWidth(r rune) int {
	switch {
	case r < 0x20 || r == 0x7f:
		return 0
	case r < 0x300:
		return 1
	case r == 0x200D || (r >= 0xFE00 && r <= 0xFE0F) || (r >= 0x1160 && r <= 0x11FF):
		return 0 // zero width joiner, variation selectors, Hangul medial vowels
	case unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf):
		return 0
	}
	lo, hi := 0, len(wide)
	for lo < hi {
		m := (lo + hi) / 2
		switch {
		case r < wide[m][0]:
			hi = m
		case r > wide[m][1]:
			lo = m + 1
		default:
			return 2
		}
	}
	return 1
}

// escapeLen returns the length of the escape sequence at the start of s, or
// 0 if s doesn't start with one.
func escapeLen(s string) int {
	if len(s) < 2 || s[0] != 0x1b {
		return 0
	}
	switch s[1] {
	case '[': // CSI: parameters and intermediates, then a final byte
		for i := 2; i < len(s); i++ {
			if s[i] >= 0x40 && s[i] <= 0x7e {
				return i + 1
			}
		}
		return len(s)
	case ']', 'P', '_': // OSC, DCS, APC: until BEL or ST
		for i := 2; i < len(s); i++ {
			if s[i] == 0x07 {
				return i + 1
			}
			if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
				return i + 2
			}
		}
		return len(s)
	default:
		return 2
	}
}

// StringWidth returns the number of cells s takes, ignoring escape sequences.
func StringWidth(s string) int {
	w := 0
	for i := 0; i < len(s); {
		if n := escapeLen(s[i:]); n > 0 {
			i += n
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		w += RuneWidth(r)
		i += size
	}
	return w
}

// Strip removes escape sequences from s.
func Strip(s string) string {
	if !strings.Contains(s, "\x1b") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		if n := escapeLen(s[i:]); n > 0 {
			i += n
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func isControl(r rune) bool { return r < 0x20 || r >= 0x7f && r < 0xa0 }

// Visible returns s with control characters shown like ^A, so that a file name
// or the like can't do anything to the terminal, and with spaces for tabs.
func Visible(s string) string {
	if strings.IndexFunc(s, isControl) < 0 {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\t':
			b.WriteByte(' ')
		case r < 0x20, r == 0x7f:
			b.WriteByte('^')
			b.WriteByte(byte(r) ^ 0x40)
		case isControl(r):
			b.WriteRune(utf8.RuneError)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Truncate shortens s to at most width cells, ending it with tail if it had
// to be cut. Escape sequences are kept, and styles are reset after a cut.
func Truncate(s string, width int, tail string) string {
	if StringWidth(s) <= width {
		return s
	}
	limit := width - StringWidth(tail)
	var b strings.Builder
	w := 0
	for i := 0; i < len(s); {
		if n := escapeLen(s[i:]); n > 0 {
			b.WriteString(s[i : i+n])
			i += n
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		rw := RuneWidth(r)
		if w+rw > limit {
			break
		}
		b.WriteString(s[i : i+size])
		w += rw
		i += size
	}
	if strings.Contains(s, "\x1b[") {
		b.WriteString("\x1b[0m")
	}
	b.WriteString(tail)
	return b.String()
}

// Wrap breaks each line of s into rows of at most width cells, the way a
// terminal wraps output, so that every row of the result is one screen row.
func Wrap(s string, width int) string {
	if width <= 0 {
		return s
	}
	w := NewWrapper(width)
	w.Write(s)
	return w.String()
}

// Control characters which should be shown like ^A, rather than being sent to
// the terminal, are marked by moving them to the end of the private use area.
// Unlike "^A", that keeps the number of runes.
const (
	markedControl    = 0x10FF00
	markedControlEnd = markedControl + 0xA0
)

// MarkControls marks the control characters in s, other than newlines and tabs,
// for a [Wrapper].
func MarkControls(s string) string {
	marked := func(r rune) bool { return isControl(r) && r != '\n' && r != '\t' }
	if strings.IndexFunc(s, marked) < 0 {
		return s
	}
	return strings.Map(func(r rune) rune {
		if marked(r) {
			return markedControl + r
		}
		return r
	}, s)
}

// Wrapper lays out text in rows of a terminal. It also finds out where on the
// screen a position in the text is, for the cursor.
type Wrapper struct {
	b     strings.Builder
	width int
	x, y  int // where the next character goes

	left   int // characters until the mark, or -1 if there is none
	mx, my int // where the mark is
}

func NewWrapper(width int) *Wrapper { return &Wrapper{width: max(width, 1), left: -1} }

// Mark sets the mark at n characters after what was written so far, not
// counting escape sequences.
func (w *Wrapper) Mark(n int) { w.left = n }

// EndMark makes room for the cursor if the mark is at the end.
func (w *Wrapper) EndMark() {
	if w.left == 0 {
		w.Write(" ")
	}
}

// Cursor returns where the mark is.
func (w *Wrapper) Cursor() (x, y int) { return w.mx, w.my }

func (w *Wrapper) String() string { return w.b.String() }

// Write adds text, with rows separated by newlines. Tabs become spaces.
func (w *Wrapper) Write(s string) {
	for i := 0; i < len(s); {
		c := s[i]
		if c >= 0x20 && c < 0x7f && w.left != 0 {
			// Copy as much plain text at once as fits in the row.
			if w.x >= w.width {
				w.newline()
			}
			end := i + 1
			limit := min(len(s), i+w.width-w.x)
			if w.left > 0 {
				limit = min(limit, i+w.left)
			}
			for end < limit && s[end] >= 0x20 && s[end] < 0x7f {
				end++
			}
			if w.left > 0 {
				w.left -= end - i
			}
			w.b.WriteString(s[i:end])
			w.x += end - i
			i = end
			continue
		}
		if n := escapeLen(s[i:]); n > 0 {
			w.b.WriteString(s[i : i+n])
			i += n
			continue
		}
		if c == '\n' {
			w.newline()
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == '\t':
			w.put(" ", 1)
			for w.x%8 != 0 && w.x < w.width {
				w.b.WriteByte(' ')
				w.x++
			}
		case r >= markedControl && r < markedControlEnd:
			shown := Visible(string(r - markedControl))
			w.put(shown, StringWidth(shown))
		default:
			w.put(s[i:i+size], RuneWidth(r))
		}
		i += size
	}
}

// put adds a character.
func (w *Wrapper) put(s string, width int) {
	if w.x+width > w.width {
		w.newline()
	}
	if w.left == 0 {
		w.mx, w.my = w.x, w.y
	}
	if w.left >= 0 {
		w.left--
	}
	w.b.WriteString(s)
	w.x += width
}

func (w *Wrapper) newline() {
	w.b.WriteByte('\n')
	w.x, w.y = 0, w.y+1
}

// Styles returns the style that is in effect at the end of s, as the escape
// sequences which set it.
func Styles(s string) string {
	style := ""
	for {
		i := strings.Index(s, "\x1b[")
		if i < 0 {
			return style
		}
		n := escapeLen(s[i:])
		if seq := s[i : i+n]; seq == "\x1b[0m" || seq == "\x1b[m" {
			style = ""
		} else if strings.HasSuffix(seq, "m") {
			style += seq
		}
		s = s[i+n:]
	}
}
