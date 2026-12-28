package term

import (
	"strings"
	"testing"
)

func TestKeyNames(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"\x00\x01\x1a\x1c\x1d\x1e\x1f", `[ctrl+space ctrl+a ctrl+z ctrl+\ ctrl+] ctrl+^ ctrl+_]`},
		{"\r\t\x7f", "[enter tab backspace]"},
		{"\x1bOA\x1bOD\x1bOH\x1bOF\x1bOP\x1bOS\x1bOM", "[up left home end f1 f4 enter]"},
		{"\x1b[A\x1b[H\x1b[Z\x1b[Q", "[up home shift+tab f2]"},
		{"\x1b[3~\x1b[5~\x1b[15~\x1b[24~", "[delete pgup f5 f12]"},
		{"\x1b[9~\x1b[99~\x1bOZ\x1b[Y", "[unknown unknown unknown unknown]"},
	} {
		var d Decoder
		if got := names(d.Feed([]byte(tc.in))); got != tc.want {
			t.Errorf("%q decodes to %s, want %s", tc.in, got, tc.want)
		}
	}
}

func TestControlCharacters(t *testing.T) {
	if got := Visible("a\x1b[31m\tb\x7f\u0085c"); got != "a^[[31m b^?\ufffdc" {
		t.Errorf("Visible = %q", got)
	}
	if got := Visible("日本 é"); got != "日本 é" {
		t.Errorf("Visible changed plain text to %q", got)
	}
	marked := MarkControls("a\x1bb\n\t\u0085")
	if strings.ContainsAny(marked, "\x1b\u0085") || len([]rune(marked)) != 6 {
		t.Errorf("MarkControls = %q", marked)
	}
	if got := Wrap(marked, 80); got != "a^[b\n        \ufffd" {
		t.Errorf("marked text wraps to %q", got)
	}
	if got := Wrap(MarkControls("abc\x01"), 4); got != "abc\n^A" {
		t.Errorf("a control character was split: %q", got)
	}
}

func TestWrapperCursor(t *testing.T) {
	for _, tc := range []struct {
		text  string
		mark  int
		width int
		x, y  int
		out   string
	}{
		{"abc", 1, 10, 1, 0, "abc"},
		{"abc", 3, 10, 3, 0, "abc "},
		{"abcd", 4, 4, 0, 1, "abcd\n "}, // a full row leaves no room for it
		{"abcdef", 4, 4, 0, 1, "abcd\nef"},
		{"ab日", 2, 3, 0, 1, "ab\n日"},      // the character it is on moves down
		{"\ta", 1, 20, 8, 0, "        a"}, // a tab is one character
		{"\x1b[1mab\x1b[0m", 1, 10, 1, 0, "\x1b[1mab\x1b[0m"},
		{MarkControls("\x01b"), 1, 10, 2, 0, "^Ab"},
	} {
		w := NewWrapper(tc.width)
		w.Mark(tc.mark)
		w.Write(tc.text)
		w.EndMark()
		if x, y := w.Cursor(); x != tc.x || y != tc.y || w.String() != tc.out {
			t.Errorf("%q at %d: cursor %d,%d in %q; want %d,%d in %q", tc.text, tc.mark, x, y, w.String(), tc.x, tc.y, tc.out)
		}
	}
}

func TestStyles(t *testing.T) {
	for s, want := range map[string]string{
		"plain":                        "",
		"\x1b[31mred":                  "\x1b[31m",
		"\x1b[31mred\x1b[0m off":       "",
		"\x1b[1mx\x1b[31my":            "\x1b[1m\x1b[31m",
		"\x1b[1mx\x1b[m\x1b[4mz\x1b[K": "\x1b[4m",
	} {
		if got := Styles(s); got != want {
			t.Errorf("Styles(%q) = %q, want %q", s, got, want)
		}
	}
}
