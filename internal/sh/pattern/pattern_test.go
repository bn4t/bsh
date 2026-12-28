// Copyright (c) 2017, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

package pattern

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/bn4t/bsh/internal/sh/internal/qt"
)

const (
	extended = ExtendedOperators
	filename = Filenames | ExtendedOperators
)

// matchTests were checked with bash 5.3.
var matchTests = []struct {
	pat          string
	mode         Mode
	mustMatch    []string
	mustNotMatch []string
}{
	{pat: ``, mustMatch: []string{""}, mustNotMatch: []string{"a"}},
	{pat: `foo`, mustMatch: []string{"foo"}, mustNotMatch: []string{"", "fo", "fooo", "FOO"}},
	{pat: `foo`, mode: NoGlobCase, mustMatch: []string{"foo", "FOO", "Foo"}, mustNotMatch: []string{"bar"}},
	{pat: `foóà中`, mustMatch: []string{"foóà中"}, mustNotMatch: []string{"foóà"}},
	{pat: `.`, mustMatch: []string{"."}, mustNotMatch: []string{"a"}},
	{
		pat:          `*foo*`,
		mustMatch:    []string{"foo", "prefix-foo", "foo-suffix", "foo.suffix", ".foo.", "a\nbfooc\nd"},
		mustNotMatch: []string{"bar", "fo"},
	},
	{pat: `a*?*?b`, mustMatch: []string{"axyb", "axyzb"}, mustNotMatch: []string{"ab", "axb"}},
	{pat: `?`, mustMatch: []string{"a", "\n", " ", "é", "\xff"}, mustNotMatch: []string{"abc", "", "\xff\xfe"}},
	{pat: `?à`, mustMatch: []string{"xà", "中à"}, mustNotMatch: []string{"à"}},
	{pat: `\*`, mustMatch: []string{"*"}, mustNotMatch: []string{`\*`, "a"}},
	{pat: `\a`, mustMatch: []string{"a"}, mustNotMatch: []string{`\a`}},
	{pat: `(a|b)`, mode: extended, mustMatch: []string{"(a|b)"}, mustNotMatch: []string{"a"}},
	{pat: `x{3}`, mustMatch: []string{"x{3}"}, mustNotMatch: []string{"xxx"}},

	// A trailing backslash is literal.
	{pat: `a\`, mustMatch: []string{`a\`}, mustNotMatch: []string{"a", `a\b`}},
	{pat: `\`, mustMatch: []string{`\`}, mustNotMatch: []string{""}},
	{pat: `[\`, mustMatch: []string{`[\`}, mustNotMatch: []string{`\`}},

	// Bracket expressions.
	{pat: `[abc]`, mustMatch: []string{"a", "c"}, mustNotMatch: []string{"d", "", "ab"}},
	{pat: `[^bc]`, mustMatch: []string{"a", "é", "^"}, mustNotMatch: []string{"b", ""}},
	{pat: `[!bc]`, mustMatch: []string{"a", "!"}, mustNotMatch: []string{"b"}},
	{pat: `[[]`, mustMatch: []string{"["}, mustNotMatch: []string{"[]"}},
	{pat: `[\]]`, mustMatch: []string{"]"}, mustNotMatch: []string{`\`}},
	{pat: `[]]`, mustMatch: []string{"]"}},
	{pat: `[]a]`, mustMatch: []string{"]", "a"}},
	{pat: `[!]a]`, mustMatch: []string{"b"}, mustNotMatch: []string{"]", "a"}},
	{pat: `[\0]`, mustMatch: []string{"0"}, mustNotMatch: []string{"\x00", "a", `\`}},
	{pat: `[\é]`, mustMatch: []string{"é"}},
	{pat: `[\\]`, mustMatch: []string{`\`}},
	{pat: `[a\-c]`, mustMatch: []string{"a", "-", "c"}, mustNotMatch: []string{"b", `\`}},
	{pat: `[\a-\c]`, mustMatch: []string{"b"}, mustNotMatch: []string{`\`, "-"}},
	{pat: `[a-]`, mustMatch: []string{"a", "-"}, mustNotMatch: []string{"b"}},
	{pat: `[-a]`, mustMatch: []string{"a", "-"}, mustNotMatch: []string{"b"}},
	{pat: `[^-a]`, mustMatch: []string{"b"}, mustNotMatch: []string{"a", "-"}},
	{pat: `[0-4A-Z]`, mustMatch: []string{"0", "4", "Q"}, mustNotMatch: []string{"5", "q", "-"}},
	{pat: `[a-c-e]`, mustMatch: []string{"b", "-", "e"}, mustNotMatch: []string{"d"}},
	{pat: `[--0]`, mustMatch: []string{"-", ".", "0"}, mustNotMatch: []string{"1"}},
	{pat: `[a-]]`, mustMatch: []string{"a]", "-]"}, mustNotMatch: []string{"]", "a"}},
	{pat: `[à-ï]`, mustMatch: []string{"é"}, mustNotMatch: []string{"a", "ñ"}},
	// A range which ends before it starts matches nothing, but the rest does.
	{pat: `[z-a]`, mustNotMatch: []string{"a", "b", "z", "-", "[z-a]"}},
	{pat: `[c-ab]`, mustMatch: []string{"b"}, mustNotMatch: []string{"a", "c", "-"}},

	// An unmatched "[" is a literal.
	{pat: `[`, mustMatch: []string{"["}, mustNotMatch: []string{"", "[]"}},
	{pat: `[]`, mustMatch: []string{"[]"}},
	{pat: `[!]`, mustMatch: []string{"[!]"}, mustNotMatch: []string{"a", "!"}},
	{pat: `[ab`, mustMatch: []string{"[ab"}, mustNotMatch: []string{"ab", "a"}},
	{pat: `[a*`, mustMatch: []string{"[a", "[abc"}, mustNotMatch: []string{"a", "[b"}},
	{pat: `[a\]`, mustMatch: []string{"[a]"}, mustNotMatch: []string{"a", `[a\]`}},
	{pat: `[[abc]`, mustMatch: []string{"[", "a"}, mustNotMatch: []string{"[a", "d"}},
	{pat: `[[:alpha:]`, mustMatch: []string{"[a", "[:"}, mustNotMatch: []string{"[1", "[", "a"}},

	// Character classes, collating symbols and equivalence classes.
	{pat: `[[:digit:]]`, mustMatch: []string{"5"}, mustNotMatch: []string{"a", ":", ""}},
	{pat: `[[:alpha:]]`, mustMatch: []string{"a", "Z", "é", "日"}, mustNotMatch: []string{"1", "_"}},
	{pat: `[[:upper:]]`, mustMatch: []string{"A", "É"}, mustNotMatch: []string{"a", "é"}},
	{pat: `[[:lower:]]`, mustMatch: []string{"a", "é"}, mustNotMatch: []string{"A", "É"}},
	{pat: `[[:punct:]]`, mustMatch: []string{"$", "+", "~", "_", "¿"}, mustNotMatch: []string{"a", " ", "€"}},
	{pat: `[[:space:]]`, mustMatch: []string{" ", "\t", "\n", "\v", "\f", "\r"}, mustNotMatch: []string{"a", "\x01"}},
	{pat: `[[:blank:]]`, mustMatch: []string{" ", "\t"}, mustNotMatch: []string{"\n"}},
	{pat: `[[:cntrl:]]`, mustMatch: []string{"\t", "\x7f"}, mustNotMatch: []string{" "}},
	{pat: `[[:xdigit:]]`, mustMatch: []string{"a", "F", "9"}, mustNotMatch: []string{"g"}},
	{pat: `[[:word:]]`, mustMatch: []string{"a", "_", "9"}, mustNotMatch: []string{"-"}},
	{pat: `[[:ascii:]]`, mustMatch: []string{"a"}, mustNotMatch: []string{"é"}},
	{pat: `[[:print:]]`, mustMatch: []string{"a", " ", "é"}, mustNotMatch: []string{"\t"}},
	{pat: `[[:graph:]]`, mustMatch: []string{"a", "é"}, mustNotMatch: []string{" "}},
	{pat: `*[![:space:]]*`, mustMatch: []string{"x", "  x  ", "\t\n!"}, mustNotMatch: []string{"", " ", " \t\n "}},
	{pat: `[!a[:space:]0-9]`, mustMatch: []string{"b"}, mustNotMatch: []string{"a", " ", "5"}},
	{pat: `[[:wrong:]]`, mustNotMatch: []string{"w", ":", "[[:wrong:]]"}},
	{pat: `[[:wrong:]a]`, mustMatch: []string{"a"}, mustNotMatch: []string{"w", ":"}},
	{pat: `[a[:digit]`, mustMatch: []string{"a", "[", ":", "d"}, mustNotMatch: []string{"5"}},
	{pat: `[[=a=]b]`, mustMatch: []string{"a", "b"}, mustNotMatch: []string{"="}},
	{pat: `[[.-.]a]`, mustMatch: []string{"-", "a"}, mustNotMatch: []string{"."}},
	{pat: `[[.a.]-c]`, mustMatch: []string{"b"}, mustNotMatch: []string{"-"}},
	{pat: `[[.wrong.]w]`, mustMatch: []string{"w"}, mustNotMatch: []string{"r", "."}},

	// Ignoring the case, which character classes don't.
	{pat: `[A-C]`, mode: NoGlobCase, mustMatch: []string{"b", "B"}, mustNotMatch: []string{"d"}},
	{pat: `[!a]`, mode: NoGlobCase, mustNotMatch: []string{"a", "A"}},
	{pat: `[[:upper:]]`, mode: NoGlobCase, mustMatch: []string{"A"}, mustNotMatch: []string{"a"}},
	{pat: `É*`, mode: NoGlobCase, mustMatch: []string{"éa", "ÉA"}},
	{pat: `+(A|b)`, mode: NoGlobCase | extended, mustMatch: []string{"aB"}},
	{pat: `!(A)`, mode: NoGlobCase | extended, mustNotMatch: []string{"a"}},
	{pat: `[Z-a]`, mode: NoGlobCase, mustNotMatch: []string{"_", "b"}},

	// Extended operators.
	{pat: `+(a)`, mode: extended, mustMatch: []string{"a", "aaa"}, mustNotMatch: []string{"", "ab"}},
	{pat: `*(ab)`, mode: extended, mustMatch: []string{"", "abab"}, mustNotMatch: []string{"aba"}},
	{pat: `x?(a)y`, mode: extended, mustMatch: []string{"xy", "xay"}, mustNotMatch: []string{"xaay"}},
	{pat: `@(a|b)`, mode: extended, mustMatch: []string{"a", "b"}, mustNotMatch: []string{"", "ab"}},
	{pat: `@(a|b)`, mustMatch: []string{"@(a|b)"}, mustNotMatch: []string{"a"}},
	{pat: `*(a|b|c|ab)`, mode: extended, mustMatch: []string{"abc"}},
	{pat: `*(f*(o))`, mode: extended, mustMatch: []string{"fofo", "ffo", "foooofo", "foooofof"}, mustNotMatch: []string{"xfo"}},
	{pat: `*(*(of*(o)x)o)`, mode: extended, mustMatch: []string{"ofxoofxo"}},
	{pat: `+([0-9])?(.*([0-9]))`, mode: extended, mustMatch: []string{"12", "12.", "12.5"}, mustNotMatch: []string{".5", "1.2.3"}},
	{pat: `+([!.])*(.+([!.]))`, mode: extended, mustMatch: []string{"a.b.c"}, mustNotMatch: []string{"a..c"}},
	{pat: `@()`, mode: extended, mustMatch: []string{""}, mustNotMatch: []string{"a"}},
	{pat: `@(a||b)`, mode: extended, mustMatch: []string{"", "a", "b"}, mustNotMatch: []string{"ab"}},
	{pat: `+(|a)`, mode: extended, mustMatch: []string{"", "aa"}},
	{pat: `!(a)`, mode: extended, mustMatch: []string{"", "b", "aa"}, mustNotMatch: []string{"a"}},
	{pat: `!()`, mode: extended, mustMatch: []string{"a"}, mustNotMatch: []string{""}},
	{pat: `!(*.c|*.h)`, mode: extended, mustMatch: []string{"a.o", "c"}, mustNotMatch: []string{"a.c", "a.h"}},
	{pat: `!(foo)*`, mode: extended, mustMatch: []string{"foo", "foobar", ""}},
	{pat: `!(foo)bar`, mode: extended, mustMatch: []string{"bar", "xbar", "foofoobar"}, mustNotMatch: []string{"foobar", "xba"}},
	{pat: `!(foo)!(foo)`, mode: extended, mustMatch: []string{"foofoo", "foo"}},
	{pat: `a!(x)c`, mode: extended, mustMatch: []string{"abc", "ac"}, mustNotMatch: []string{"axc"}},
	{pat: `!(*(a)b)`, mode: extended, mustMatch: []string{"a", "ba"}, mustNotMatch: []string{"b", "ab", "aab"}},
	{pat: `@(é|日)*(é)`, mode: extended, mustMatch: []string{"éé", "日é"}, mustNotMatch: []string{"é日"}},
	{pat: strings.Repeat("@(", 100) + "a" + strings.Repeat(")", 100), mode: extended, mustMatch: []string{"a"}},

	// Brackets, parentheses and escapes within a group.
	{pat: `@(a[)])`, mode: extended, mustMatch: []string{"a)"}},
	{pat: `@(a\))`, mode: extended, mustMatch: []string{"a)"}},
	{pat: `@(a[|])`, mode: extended, mustMatch: []string{"a|"}},
	{pat: `@((a))`, mode: extended, mustMatch: []string{"(a)"}, mustNotMatch: []string{"a"}},
	{pat: `@([])]|c)`, mode: extended, mustMatch: []string{"]", ")", "c"}},
	{pat: `@([[:alpha:]]|1)`, mode: extended, mustMatch: []string{"a", "1"}, mustNotMatch: []string{":"}},

	// The rest of the pattern is literal if a group has no end.
	{pat: `a+(b`, mode: extended, mustMatch: []string{"a+(b"}, mustNotMatch: []string{"ab"}},
	{pat: `a+(b*`, mode: extended, mustMatch: []string{"a+(b*"}, mustNotMatch: []string{"a+(bc"}},
	{pat: `@(a|b`, mode: extended, mustMatch: []string{"@(a|b"}, mustNotMatch: []string{"a", "b"}},
	{pat: `@((a)`, mode: extended, mustMatch: []string{"@((a)"}, mustNotMatch: []string{"(a"}},
	{pat: `@(a[b|c)`, mode: extended, mustMatch: []string{"@(a[b|c)"}, mustNotMatch: []string{"c", "a[b"}},

	// Only a literal matches a leading dot in a file name.
	{pat: `*`, mode: filename, mustMatch: []string{"a", "a.b"}, mustNotMatch: []string{".a", "."}},
	{pat: `*`, mode: filename | GlobLeadingDot, mustMatch: []string{".a"}},
	{pat: `*foo`, mode: filename, mustMatch: []string{"foo", "a.foo"}, mustNotMatch: []string{".foo", ".a-foo"}},
	{pat: `?foo`, mode: filename, mustMatch: []string{"afoo"}, mustNotMatch: []string{".foo"}},
	{pat: `[.]foo`, mode: filename, mustNotMatch: []string{".foo"}},
	{pat: `[!a]foo`, mode: filename, mustMatch: []string{"bfoo"}, mustNotMatch: []string{".foo"}},
	{pat: `.*`, mode: filename, mustMatch: []string{".foo"}, mustNotMatch: []string{"foo"}},
	{pat: `\.*`, mode: filename, mustMatch: []string{".foo"}},
	{pat: `.[!.]*`, mode: filename, mustMatch: []string{".foo"}, mustNotMatch: []string{"..foo"}},
	{pat: `!(foo)`, mode: filename, mustMatch: []string{"bar"}, mustNotMatch: []string{".bar", "foo"}},
	{pat: `!(.foo)`, mode: filename, mustMatch: []string{"bar"}, mustNotMatch: []string{".bar", ".foo"}},
	{pat: `@(.foo|bar)`, mode: filename, mustMatch: []string{".foo", "bar"}},
	{pat: `?(.)foo`, mode: filename, mustMatch: []string{".foo", "foo"}},
	{pat: `+(?)foo`, mode: filename, mustMatch: []string{"afoo", "a.foo"}, mustNotMatch: []string{".foo"}},
	{pat: `*(a)*`, mode: filename, mustMatch: []string{"b", "ab.c"}, mustNotMatch: []string{".a"}},
}

func TestMatch(t *testing.T) {
	t.Parallel()
	for _, tc := range matchTests {
		p := Compile(tc.pat, tc.mode)
		for _, s := range tc.mustMatch {
			qt.Check(t, qt.IsTrue(p.Match(s)), qt.Commentf("%q (mode %b) must match %q", tc.pat, tc.mode, s))
		}
		for _, s := range tc.mustNotMatch {
			qt.Check(t, qt.IsFalse(p.Match(s)), qt.Commentf("%q (mode %b) must not match %q", tc.pat, tc.mode, s))
		}
	}
}

// naiveMatch follows the definition of each node, trying everything.
func naiveMatch(nodes []node, str []rune) bool {
	if len(nodes) == 0 {
		return len(str) == 0
	}
	n, rest := &nodes[0], nodes[1:]
	if n.single() {
		return len(str) > 0 && n.matches(str[0]) && naiveMatch(rest, str[1:])
	}
	any := func(str []rune) bool {
		for i := range n.one {
			if naiveMatch(n.one[i:i+1], str) {
				return true
			}
		}
		for _, alt := range n.alts {
			if naiveMatch(alt, str) {
				return true
			}
		}
		return false
	}
	for i := 0; i <= len(str); i++ {
		ok := false
		switch {
		case n.kind == nodeStar:
			ok = true
		case n.op == '@':
			ok = any(str[:i])
		case n.op == '?':
			ok = i == 0 || any(str[:i])
		case n.op == '!':
			ok = !any(str[:i])
		case i == 0:
			ok = n.op == '*' || any(nil)
		case any(str[:i]):
			// Once more, or not.
			again := node{kind: n.kind, op: '*', one: n.one, alts: n.alts}
			if naiveMatch(append([]node{again}, rest...), str[i:]) {
				return true
			}
		}
		if ok && naiveMatch(rest, str[i:]) {
			return true
		}
	}
	return false
}

func randomString(rnd *rand.Rand, max int, chars ...string) string {
	var sb strings.Builder
	for range rnd.IntN(max + 1) {
		sb.WriteString(chars[rnd.IntN(len(chars))])
	}
	return sb.String()
}

func toRunes(str string) []rune {
	var runes []rune
	for len(str) > 0 {
		r, size := decode(str)
		runes = append(runes, r)
		str = str[size:]
	}
	return runes
}

// TestRandom compares all ways to use a pattern with trying each part of a
// string in turn, which is also how bash does it.
func TestRandom(t *testing.T) {
	t.Parallel()
	rnd := rand.New(rand.NewPCG(1, 2))
	groups := 0
	for range 60_000 {
		pat := randomString(rnd, 7, "a", "b", "a", "b", "é", "*", "*", "?", `\*`, `\a`, "[ab]", "[!a]", "[", "]",
			"*(", "+(", "@(", "?(", "!(", ")", ")", ")", "|", "|", "(", "\xff",
			"+(a)", "*(ab|a)", "!(a|b?)", "?(*b)", "@(a|)", "*(!(a)b)", "!(*(a)|é)")
		str := randomString(rnd, 6, "a", "b", "a", "b", "é", "*", "(", "|", "[", ")", "\xff", "\xc3")
		mode := ExtendedOperators
		if rnd.IntN(4) == 0 {
			mode = 0
		}
		c := compiler{mode: mode}
		nodes := c.nodes(pat, 0)
		if c.groups {
			groups++
		}
		match := func(start, end int) bool { return naiveMatch(nodes, toRunes(str[start:end])) }
		var ends []int // between characters
		for i := 0; ; {
			ends = append(ends, i)
			if i == len(str) {
				break
			}
			_, size := decode(str[i:])
			i += size
		}

		p := Compile(pat, mode)
		check := func(what string, got, want any) {
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("%s of %q (mode %b) in %q: got %v, want %v", what, pat, mode, str, got, want)
			}
		}
		check("match", p.Match(str), match(0, len(str)))
		shortest, longest := -1, -1
		for _, end := range ends {
			if match(0, end) {
				if longest = end; shortest < 0 {
					shortest = end
				}
			}
		}
		check("shortest prefix", p.Prefix(str, true), shortest)
		check("longest prefix", p.Prefix(str, false), longest)
		shortest, longest = -1, -1
		for _, start := range ends {
			if match(start, len(str)) {
				if shortest = len(str) - start; longest < 0 {
					longest = shortest
				}
			}
		}
		check("shortest suffix", p.Suffix(str, true), shortest)
		check("longest suffix", p.Suffix(str, false), longest)

		var got, want [][2]int
		if pat != "" {
			for i := 0; i < len(ends) && (i < len(ends)-1 || i == 0); i++ {
				for j := len(ends) - 1; j >= i; j-- {
					if match(ends[i], ends[j]) {
						want = append(want, [2]int{ends[i], ends[j]})
						i = max(i, j-1)
						break
					}
				}
			}
		}
		p.Each(str, func(start, end int) bool {
			got = append(got, [2]int{start, end})
			return true
		})
		check("all matches", got, want)

		if s, ok := ParseSimple(pat); ok {
			check("simple match", s.Match(str), p.Match(str))
			for _, shortest := range []bool{false, true} {
				if got, ok := s.TrimPrefix(str, shortest); ok {
					check("simple prefix", len(got), len(str)-max(0, p.Prefix(str, shortest)))
				}
				if got, ok := s.TrimSuffix(str, shortest); ok {
					check("simple suffix", len(got), len(str)-max(0, p.Suffix(str, shortest)))
				}
			}
		}
	}
	if groups < 10_000 {
		t.Errorf("only %d patterns had groups", groups)
	}
}

// TestLong checks patterns and strings which would take very long with an
// algorithm that takes quadratic or exponential time.
func TestLong(t *testing.T) {
	t.Parallel()
	const n = 1 << 16
	long := strings.Repeat("a", n)
	mixed := strings.Repeat("aé b ", n/8)
	for _, tc := range []struct {
		pat, str string
		want     bool
	}{
		{strings.Repeat("?*", n/2), long, true},
		{strings.Repeat("*a", n/8) + "b", long, false},
		{"*(*(a)*(a))b", long[:n/64], false},
		{"*(a|aa|aaa)", long, true},
		{"*(ab|a|b)c", strings.Repeat("ab", n/2), false},
		{"+(+([a-z ])|é)", mixed, true},
		{strings.Repeat("[", n), strings.Repeat("[", n), true},
		{strings.Repeat("+(", n/2), strings.Repeat("+(", n/2), true},
		{strings.Repeat("@(", n/8) + strings.Repeat(")", n/8), "", false},
		{"!(*b)", long, true},
		{"*!(b)*", long, true},
	} {
		start := time.Now()
		if got := Compile(tc.pat, ExtendedOperators).Match(tc.str); got != tc.want {
			t.Errorf("%.20q matches %.20q: got %v", tc.pat, tc.str, got)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("%.20q matching %.20q took %v", tc.pat, tc.str, d)
		}
	}
	for _, pat := range []string{"a", "[a]", "+(a)", "@(a|é)", "*(x)", "a*b", "[ab]*c", "?(x)[é]", "*[!a]", "a+(é)*c"} {
		p := Compile(pat, ExtendedOperators)
		for _, str := range []string{long, mixed} {
			start := time.Now()
			p.Each(str, func(start, end int) bool { return true })
			p.Prefix(str, false)
			p.Prefix(str, true)
			p.Suffix(str, false)
			p.Suffix(str, true)
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("%q within %.20q took %v", pat, str, d)
			}
		}
	}
}

func TestMeta(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		pat        string
		wantHas    bool
		wantQuote  string
		wantWithin string
	}{
		{``, false, ``, ``},
		{`foo`, false, `foo`, `foo`},
		{`.`, false, `.`, `\.`},
		{`*`, true, `\*`, `\*`},
		{`foo?`, true, `foo\?`, `foo\?`},
		{`\[`, false, `\\\[`, `\\\[`},
		{`{`, false, `{`, `{`},
		{`[ab]`, true, `\[ab]`, `\[ab\]`},
		{`[ab`, false, `\[ab`, `\[ab`},
		{`ab]`, false, `ab]`, `ab\]`},
		{`[a\]`, false, `\[a\\]`, `\[a\\\]`},
		{`[[:`, false, `\[\[:`, `\[\[\:`},
		{`@(a|b)`, true, `@\(a|b)`, `\@\(a\|b\)`},
		{`(a)`, false, `\(a)`, `\(a\)`},
		{"\xff*", true, "\xff\\*", "\xff\\*"}, // invalid UTF-8 is kept as-is
	} {
		qt.Check(t, qt.Equals(HasMeta(tc.pat, ExtendedOperators), tc.wantHas), qt.Commentf("input: %q", tc.pat))
		qt.Check(t, qt.Equals(QuoteMeta(tc.pat), tc.wantQuote), qt.Commentf("input: %q", tc.pat))
		qt.Check(t, qt.Equals(QuoteWithin(tc.pat), tc.wantWithin), qt.Commentf("input: %q", tc.pat))
		for _, quoted := range []string{QuoteMeta(tc.pat), QuoteWithin(tc.pat)} {
			qt.Check(t, qt.IsTrue(Compile(quoted, ExtendedOperators).Match(tc.pat)), qt.Commentf("quoted: %q", quoted))
		}
	}
	qt.Check(t, qt.IsFalse(HasMeta(`@(a|b)`, 0)))
	qt.Check(t, qt.IsTrue(Compile("["+QuoteWithin("a-c")+"]", 0).Match("-")))
	qt.Check(t, qt.IsFalse(Compile("["+QuoteWithin("a-c")+"]", 0).Match("b")))
}
