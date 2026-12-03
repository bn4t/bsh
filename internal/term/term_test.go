package term

import (
	"fmt"
	"testing"
)

func names(evs []any) string {
	var s []string
	for _, e := range evs {
		switch e := e.(type) {
		case Key:
			s = append(s, e.Name)
		case Paste:
			s = append(s, fmt.Sprintf("paste(%q)", string(e)))
		}
	}
	return fmt.Sprint(s)
}

func TestDecoder(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"ab", "[a b]"},
		{"\r\n\t\x7f\x08", "[enter ctrl+j tab backspace ctrl+h]"},
		{"\x01\x05\x17", "[ctrl+a ctrl+e ctrl+w]"},
		{"\x1b[A\x1b[B\x1b[C\x1b[D", "[up down right left]"},
		{"\x1bOA\x1bOH", "[up home]"},
		{"\x1b[1;5C\x1b[1;3D\x1b[1;2A", "[ctrl+right alt+left shift+up]"},
		{"\x1b[3~\x1b[5~\x1b[6~\x1b[1~\x1b[4~\x1b[3;5~", "[delete pgup pgdown home end ctrl+delete]"},
		{"\x1b[Z", "[shift+tab]"},
		{"\x1bf\x1bb\x1b\r\x1b\x7f", "[alt+f alt+b alt+enter alt+backspace]"},
		{"é😀 ", "[é 😀 space]"},
		{"\x1b[200~line1\r\nline2\x1b[201~x", `[paste("line1\nline2") x]`},
		{"\x1b[13;2u", "[shift+enter]"},
		{"\x1b\x15", "[esc ctrl+u]"},
	} {
		var d Decoder
		got := names(append(d.Feed([]byte(tc.in)), d.Flush()...))
		if got != tc.want {
			t.Errorf("%q: got %s, want %s", tc.in, got, tc.want)
		}
	}
}

func TestDecoderSplitInput(t *testing.T) {
	var d Decoder
	// An escape sequence split across reads is joined.
	if evs := d.Feed([]byte("\x1b")); len(evs) != 0 || !d.Pending() {
		t.Fatalf("lone escape decoded early: %s", names(evs))
	}
	if got := names(d.Feed([]byte("[A"))); got != "[up]" {
		t.Fatalf("got %s", got)
	}
	// A lone escape is the escape key once no more input comes.
	d.Feed([]byte("\x1b"))
	if got := names(d.Flush()); got != "[esc]" {
		t.Fatalf("got %s", got)
	}
	// A paste split anywhere, even inside its end marker.
	d.Feed([]byte("\x1b[200~ab"))
	d.Feed([]byte("c\x1b[20"))
	if got := names(d.Feed([]byte("1~"))); got != `[paste("abc")]` {
		t.Fatalf("got %s", got)
	}
	// Multi-byte UTF-8 split across reads.
	d.Feed([]byte{0xc3})
	if got := names(d.Feed([]byte{0xa9})); got != "[é]" {
		t.Fatalf("got %s", got)
	}
}

func TestWidth(t *testing.T) {
	for _, tc := range []struct {
		s string
		w int
	}{
		{"abc", 3},
		{"\x1b[1;34mabc\x1b[0m", 3},
		{"日本", 4},
		{"😀", 2},
		{"é", 1}, // combining accent
		{"\x1b]8;;http://x\x07link\x1b]8;;\x07", 4},
	} {
		if got := StringWidth(tc.s); got != tc.w {
			t.Errorf("StringWidth(%q) = %d, want %d", tc.s, got, tc.w)
		}
	}
}

func TestWrapAndTruncate(t *testing.T) {
	if got := Wrap("abcdef\ngh", 4); got != "abcd\nef\ngh" {
		t.Errorf("Wrap = %q", got)
	}
	if got := Wrap("ab日本", 3); got != "ab\n日\n本" {
		t.Errorf("Wrap wide = %q", got)
	}
	if got := Wrap("\x1b[31mabcdef\x1b[0m", 3); got != "\x1b[31mabc\ndef\x1b[0m" {
		t.Errorf("Wrap styled = %q", got)
	}
	if got := Truncate("abcdef", 4, "…"); got != "abc…" {
		t.Errorf("Truncate = %q", got)
	}
	if got := Truncate("abc", 4, "…"); got != "abc" {
		t.Errorf("Truncate short = %q", got)
	}
	if got := Strip("\x1b[1ma\x1b[0mb"); got != "ab" {
		t.Errorf("Strip = %q", got)
	}
}
