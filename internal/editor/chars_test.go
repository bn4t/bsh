package editor

import (
	"strings"
	"testing"

	"github.com/bn4t/bsh/internal/term"
)

// Keys work on characters as they are seen, not on code points.
func TestWholeCharacters(t *testing.T) {
	for _, char := range []string{
		"e\u0301", // a letter and an accent
		"👍🏽",      // with a skin tone
		"👩‍💻",     // joined
		"❤️",      // with a variation selector
		"🇨🇭",      // a flag
	} {
		text := "a" + char + "b"
		m := newModel(Config{})
		m.update(term.Paste(text))
		typeKeys(m, "ctrl+b", "backspace")
		if got := m.text(); got != "ab" {
			t.Errorf("%q: backspace leaves %q", char, got)
		}
		m = newModel(Config{})
		m.update(term.Paste(text))
		typeKeys(m, "ctrl+a", "ctrl+f", "ctrl+d")
		if got := m.text(); got != "ab" {
			t.Errorf("%q: delete leaves %q", char, got)
		}
		m = newModel(Config{})
		m.update(term.Paste(text))
		typeKeys(m, "ctrl+a", "right", "right", "x", "ctrl+b", "ctrl+b", "y")
		if got := m.text(); got != "ay"+char+"xb" {
			t.Errorf("%q: moving around it gives %q", char, got)
		}
	}
	// Two flags are two characters.
	m := newModel(Config{})
	m.update(term.Paste("🇨🇭🇩🇪"))
	typeKeys(m, "backspace")
	if got := m.text(); got != "🇨🇭" {
		t.Errorf("backspace after two flags leaves %q", got)
	}
	// Words may contain accents which are characters of their own.
	m = newModel(Config{})
	m.update(term.Paste("x caf" + "e\u0301s"))
	typeKeys(m, "alt+backspace")
	if got := m.text(); got != "x " {
		t.Errorf("alt+backspace leaves %q", got)
	}
}

// Moving to a shorter or longer line must not end within a character.
func TestVerticalMoveKeepsCharacters(t *testing.T) {
	m := newModel(Config{})
	m.update(term.Paste("ae\u0301b\nxxx"))
	typeKeys(m, "ctrl+b", "up", "z") // column 2 is between e and its accent
	if got := m.text(); got != "aze\u0301b\nxxx" {
		t.Errorf("got %q", got)
	}
}

// Like in Emacs and bash, killing repeatedly collects the text.
func TestConsecutiveKills(t *testing.T) {
	for _, tc := range []struct {
		keys []string
		want string
	}{
		{[]string{"ctrl+w", "ctrl+w", "ctrl+y"}, "one two three four"},
		{[]string{"ctrl+w", "ctrl+w", "ctrl+a", "ctrl+y"}, "three fourone two "},
		{[]string{"ctrl+a", "alt+d", "alt+d", "ctrl+e", "ctrl+y"}, " three fourone two"},
		{[]string{"ctrl+w", "ctrl+b", "ctrl+w", "ctrl+y"}, "one two three "}, // moving in between
		{[]string{"alt+b", "ctrl+w", "ctrl+k", "ctrl+y", "ctrl+y"}, "one two three fourthree four"},
	} {
		m := newModel(Config{})
		m.update(term.Paste("one two three four"))
		typeKeys(m, tc.keys...)
		if got := m.text(); got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.keys, got, tc.want)
		}
	}
}

func screen(m *model) (rows []string, cx, cy int) {
	frame, cx, cy := m.view(false)
	return strings.Split(term.Strip(frame), "\n"), cx, cy
}

// Control characters are shown rather than sent to the terminal.
func TestControlCharactersAreShown(t *testing.T) {
	m := newModel(Config{Prompt: "$ ", Highlight: func(s string) string { return s }})
	m.update(resizeMsg{40, 10})
	m.update(term.Paste("a\x1b[31mb\x07\tc"))
	rows, cx, cy := screen(m)
	if rows[0] != "$ a^[[31mb^G    c " || cx != 17 || cy != 0 {
		t.Errorf("%q, cursor at %d,%d", rows, cx, cy)
	}
	if frame, _, _ := m.view(false); strings.Contains(frame, "\x07") {
		t.Errorf("frame has a control character: %q", frame)
	}
}

// Input which is taller than the screen shows the rows around the cursor.
func TestTallInput(t *testing.T) {
	m := newModel(Config{Prompt: "$ ", ContPrompt: "> "})
	m.update(resizeMsg{20, 5})
	m.update(term.Paste(strings.Repeat("line\n", 30) + "end"))
	rows, cx, cy := screen(m)
	if len(rows) != 5 || rows[4] != "> end " || cx != 5 || cy != 4 {
		t.Errorf("at the end: %q, cursor at %d,%d", rows, cx, cy)
	}
	for range 40 {
		m.update(key("ctrl+p"))
	}
	m.pos = 0
	rows, _, cy = screen(m)
	if len(rows) != 5 || rows[0] != "$ line" || cy != 0 {
		t.Errorf("at the start: %q, cursor in row %d", rows, cy)
	}
	// Once accepted, everything stays in the scrollback.
	if frame, _, _ := m.view(true); strings.Count(frame, "\n") != 30 {
		t.Errorf("final view has %d rows", strings.Count(frame, "\n")+1)
	}
}

// Rows that the text fills exactly leave the cursor on the next one.
func TestCursorAfterFullRow(t *testing.T) {
	m := newModel(Config{Prompt: "$ "})
	m.update(resizeMsg{10, 10})
	m.update(term.Paste("12345678"))
	if rows, cx, cy := screen(m); len(rows) != 2 || cx != 0 || cy != 1 {
		t.Errorf("%q, cursor at %d,%d", rows, cx, cy)
	}
	m.update(term.Paste("日"))
	typeKeys(m, "ctrl+b")
	if rows, cx, cy := screen(m); cx != 0 || cy != 1 || rows[1] != "日" {
		t.Errorf("%q, cursor at %d,%d", rows, cx, cy)
	}
}
