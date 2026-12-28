package internal

import (
	"strings"
	"testing"
)

func TestCharIndex(t *testing.T) {
	t.Parallel()
	var c CharIndex // shared, as strings must not be confused
	long := strings.Repeat("0123456789", 30)
	for _, str := range []string{
		"", "abc", "héllo", "\xffa\xc3", long, long[1:], long[5:200], strings.Repeat("é", 64), strings.Repeat("é", 63) + "ab",
		strings.Repeat("日a\xff", 100), long + "é", long,
	} {
		var chars []string
		for rest := str; rest != ""; {
			size := charsSize(rest, 1)
			chars = append(chars, rest[:size])
			rest = rest[size:]
		}
		if got := c.Count(str); got != len(chars) {
			t.Errorf("count of %q: got %d, want %d", str, got, len(chars))
		}
		if got, want := c.ASCII(str), len(chars) == len(str) && !strings.Contains(str, "\xff"); got != want {
			t.Errorf("ascii of %q: got %v", str, got)
		}
		for from := range len(chars) + 1 {
			for _, to := range []int{from, from + 1, from + 64, from + 100, len(chars)} {
				if to > len(chars) {
					continue
				}
				if got, want := c.Slice(str, from, to), strings.Join(chars[from:to], ""); got != want {
					t.Fatalf("%q from %d to %d: got %q, want %q", str, from, to, got, want)
				}
			}
		}
	}
}
