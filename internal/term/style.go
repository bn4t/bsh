package term

import "strings"

// Style is a set of SGR parameters, like "1;34" for bold blue.
type Style string

// Common styles.
const (
	Bold    Style = "1"
	Dim     Style = "2"
	Reverse Style = "7"
	Red     Style = "31"
	Green   Style = "32"
	Yellow  Style = "33"
	Blue    Style = "34"
	Magenta Style = "35"
	Cyan    Style = "36"
	White   Style = "37"
	Gray    Style = "90"
)

// With combines two styles.
func (s Style) With(o Style) Style {
	if s == "" {
		return o
	}
	if o == "" {
		return s
	}
	return s + ";" + o
}

// Render wraps text in the style. Each line is styled on its own, so the
// result can be wrapped or split by lines safely.
func (s Style) Render(text string) string {
	if s == "" || text == "" {
		return text
	}
	if !strings.Contains(text, "\n") {
		return "\x1b[" + string(s) + "m" + text + "\x1b[0m"
	}
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		if l != "" {
			lines[i] = "\x1b[" + string(s) + "m" + l + "\x1b[0m"
		}
	}
	return strings.Join(lines, "\n")
}
