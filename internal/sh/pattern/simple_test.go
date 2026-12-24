package pattern

import (
	"math/rand/v2"
	"regexp"
	"strings"
	"testing"
)

// TestSimple checks that [Simple] patterns match like the regular expressions
// which are used for all others.
func TestSimple(t *testing.T) {
	t.Parallel()
	rnd := rand.New(rand.NewPCG(1, 2))
	random := func(max int, chars ...string) string {
		var sb strings.Builder
		for range rnd.IntN(max + 1) {
			sb.WriteString(chars[rnd.IntN(len(chars))])
		}
		return sb.String()
	}
	compile := func(pat string, mode Mode, before, after string) *regexp.Regexp {
		expr, err := Regexp(pat, mode)
		if err != nil {
			t.Fatalf("Regexp(%q): %v", pat, err)
		}
		return regexp.MustCompile(before + expr + after)
	}
	simples := 0
	for range 20_000 {
		pat := random(6, "a", "b", ".", "*", "*", `\*`, `\a`, `\\`, "é", "\n", "]", "+", "?", "[")
		str := random(8, "a", "b", ".", "*", `\`, "é", "\n", "]", "+", "\xc3", "\xa9")
		s, ok := ParseSimple(pat)
		if !ok {
			continue
		}
		simples++
		if got, want := s.Match(str), compile(pat, EntireString|ExtendedOperators, "", "").MatchString(str); got != want {
			t.Errorf("%q matches %q: got %v, want %v", pat, str, got, want)
		}
		for _, shortest := range []bool{false, true} {
			mode := ExtendedOperators
			if shortest {
				mode |= Shortest
			}
			want := str
			if loc := compile(pat, mode, "^(?:", ")").FindStringIndex(str); loc != nil {
				want = str[loc[1]:]
			}
			if got, ok := s.TrimPrefix(str, shortest); ok && got != want {
				t.Errorf("trim prefix %q (shortest %v) from %q: got %q, want %q", pat, shortest, str, got, want)
			}
			before := "("
			if shortest {
				before = "(?s:.*)("
			}
			want = str
			if loc := compile(pat, mode, before, ")$").FindStringSubmatchIndex(str); loc != nil {
				want = str[:loc[2]]
			}
			if got, ok := s.TrimSuffix(str, shortest); ok && got != want {
				t.Errorf("trim suffix %q (shortest %v) from %q: got %q, want %q", pat, shortest, str, got, want)
			}
		}
	}
	if simples < 5000 {
		t.Errorf("only %d patterns were simple", simples)
	}
}
