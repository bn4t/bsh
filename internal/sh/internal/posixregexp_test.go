// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package internal

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPosixRegexp(t *testing.T) {
	t.Parallel()
	tests := []struct {
		expr string
		str  string
		want string // the match and its groups with a "|" after each, or empty for none
	}{
		{`a|ab|abc`, "xabcd", "abc|"},
		{`(a|ab)(c|bcd)`, "abcd", "abcd|a|bcd|"},
		{`x*`, "abc", "|"},
		{`a.c`, "a\nc", "a\nc|"},
		{`^b`, "a\nb", ""},
		{`a$`, "a\nb", ""},
		{`(b)|(c)`, "c", "c||c|"},

		// Bracket expressions.
		{`[\]`, `a\`, `\|`},
		{`[\n]`, "\n", ""},
		{`[\n]`, "n", "n|"},
		{`[]a]+`, "x]a]", "]a]|"},
		{`[^]a]`, "]ab", "b|"},
		{`[a-]+`, "b-a-", "-a-|"},
		{`[[.a.][=b=]]+`, "cab", "ab|"},
		{`[[:digit:][:space:]]+`, "a1 2b", "1 2|"},
		{`[^[:alpha:]]`, "aé1", "1|"},
		{`[[:alpha:]]+`, "1éa2", "éa|"},
		{`[[:upper:]]`, "éÉ", "É|"},
		{`[$.*+?(){}|^]+`, "a$.*+?(){}|^", "$.*+?(){}|^|"},

		// Repetition.
		{`a{2}`, "aaa", "aa|"},
		{`a{,2}`, "aaa", "aa|"},
		{`a{2,}`, "aaa", "aaa|"},
		{`a{x}`, "a{x}", "a{x}|"},
		{`a**`, "aa", "aa|"},
		{`a+?`, "aa", "aa|"},
		{`a{2}{2}`, "aaaaa", "aaaa|"},

		// Escapes only have the meanings that GNU's have.
		{`\d`, "1d", "d|"},
		{`\t`, "\tt", "t|"},
		{`\x61`, "ax61", "x61|"},
		{`\w+\W\w+`, "-a_1 b2-", "a_1 b2|"},
		{`\S+\s`, "ab c", "ab |"},
		{`\<b\>`, "ab b", "b|"},
		{`a\Bb`, "ab", "ab|"},
		{`\.\*\\`, `a.*\`, `.*\|`},

		// Back references.
		{`(.)\1`, "hello", "ll|l|"},
		{`^(a+)b\1$`, "aabaa", "aabaa|aa|"},
		{`^(a+)b\1$`, "aaba", ""},
		{`(a*)(b*)\2\1`, "aabbbbaa", "aabbbbaa|aa|bb|"},
		{`(é|x)\1`, "aéé", "éé|é|"},
		{`([[:alpha:]])\1`, "1aa", "aa|a|"},
	}
	for _, test := range tests {
		re, err := CompilePosixRegexp(test.expr, false)
		if err != nil {
			t.Errorf("%q: %v", test.expr, err)
			continue
		}
		m, err := re.Match(test.str)
		if err != nil {
			t.Errorf("%q: %v", test.expr, err)
			continue
		}
		got := ""
		for _, s := range m {
			got += s + "|"
		}
		if got != test.want {
			t.Errorf("%q matching %q: want %q, got %q", test.expr, test.str, test.want, got)
		}
	}
}

func TestPosixRegexpFold(t *testing.T) {
	t.Parallel()
	for _, expr := range []string{"^abc$", "^[a-c]+$", "^[[:lower:]]+$", `^(a)bc$`, `^(A)?[^d]\w$`} {
		for _, fold := range []bool{false, true} {
			re, err := CompilePosixRegexp(expr, fold)
			if err != nil {
				t.Fatal(err)
			}
			if m, err := re.Match("ABC"); (m != nil) != fold || err != nil {
				if !fold && expr == `^(A)?[^d]\w$` {
					continue // which matches either way
				}
				t.Errorf("%q with fold %v: got %q, %v", expr, fold, m, err)
			}
		}
	}
	re, err := CompilePosixRegexp(`(a)\1`, true)
	if err != nil {
		t.Fatal(err)
	}
	if m, err := re.Match("xAa"); !slices.Equal(m, []string{"Aa", "A"}) || err != nil {
		t.Errorf("got %q, %v", m, err)
	}
}

func TestPosixRegexpErrors(t *testing.T) {
	t.Parallel()
	for _, expr := range []string{"(", "a(b", "[a", "[[:nope:]]", "[b-a]", "[[:alpha:", `a\`, "a{2,1}", "a{9999}"} {
		_, err := CompilePosixRegexp(expr, false)
		if want := "invalid regular expression `" + expr + "': "; err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("%q: got %q", expr, err)
		}
	}
	if _, err := CompilePosixRegexp(strings.Repeat("a", MaxPatternSize+1), false); err != ErrPatternTooLarge {
		t.Errorf("got %v for a large expression", err)
	}
}

// Expressions with back references may need exponential time, unlike others,
// so matching gives up at some point.
func TestBackRefLimits(t *testing.T) {
	t.Parallel()
	start := time.Now()
	for _, expr := range []string{`^(a|aa)+\1c$`, `(a*)*(a*)*(a*)*\3b`} {
		re, err := CompilePosixRegexp(expr, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range []int{30, 3000} {
			if m, err := re.Match(strings.Repeat("a", n)); m != nil {
				t.Errorf("%q: got a match of %d bytes, %v", expr, len(m[0]), err)
			}
		}
	}
	if d := time.Since(start); d > 30*time.Second { // it takes far less
		t.Errorf("took %v", d)
	}
}
