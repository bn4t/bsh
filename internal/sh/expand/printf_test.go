// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package expand

import (
	"strings"
	"testing"
	"time"
)

// PrintfInt leaves anything but plain numbers to the general code.
func TestPrintfInt(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		in   string
		want int64
		ok   bool
	}{
		{"0", 0, true},
		{"-12", -12, true},
		{"123456789012345678", 123456789012345678, true},
		{"1234567890123456789", 0, false},
		{"", 0, false},
		{"-", 0, false},
		{"-0", 0, false},
		{"+7", 0, false},
		{"017", 0, false},
		{"0x1F", 0, false},
		{"1x", 0, false},
	} {
		if got, ok := PrintfInt(test.in); ok != test.ok || got != test.want {
			t.Errorf("PrintfInt(%q) = %d, %v; want %d, %v", test.in, got, ok, test.want, test.ok)
		}
	}
}

// Only the plainest formats may skip Append, as it reports the errors.
func TestPrintfSimple(t *testing.T) {
	t.Parallel()
	for format, want := range map[string]bool{
		"%s": true, "%d": true, "a%sb": true, "%%%s": true,
		"%5s": false, "%-d": false, "%q": false, "%z": false, "%": false, `\x%s`: false,
	} {
		if _, _, ok := ParsePrintf(format).Simple(0); ok != want {
			t.Errorf("ParsePrintf(%q).Simple(0): %v, want %v", format, ok, want)
		}
	}
}

func TestStrftime(t *testing.T) {
	t.Parallel()
	at := time.Date(2024, 2, 29, 7, 5, 9, 0, time.UTC)
	for layout, want := range map[string]string{
		"%Y-%m-%d %H:%M:%S":      "2024-02-29 07:05:09",
		"%y %C %e %j %u %w":      "24 20 29 060 4 4",
		"%a %A %b %B %h":         "Thu Thursday Feb February Feb",
		"%I %p %l %k":            "07 AM  7  7",
		"%G %V %g %U %W":         "2024 09 24 08 09",
		"%s %z %Z":               "1709190309 +0000 UTC",
		"%F %T %R %D":            "2024-02-29 07:05:09 07:05 02/29/24",
		"%n%t%%":                 "\n\t%",
		"plain":                  "plain",
		strings.Repeat("x", 300): strings.Repeat("x", 300),
	} {
		if got := Strftime(layout, at); got != want {
			t.Errorf("Strftime(%q) = %q, want %q", layout, got, want)
		}
	}
}
