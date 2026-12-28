// Copyright (c) 2017, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

// Package pattern implements shell pattern matching notation, also known as
// wildcards or globbing, matching like bash does.
//
// For reference, see
// https://pubs.opengroup.org/onlinepubs/9699919799/utilities/V3_chap02.html#tag_18_13.
//
// A pattern is compiled into a list of nodes. Those of a pattern without any
// extended operators like +(a|b) are split into the segments around each "*",
// which match any string in linear time; see match.go. For the others,
// group.go follows all the ways in which they may match at once.
package pattern

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Mode can be used to supply a number of options to the package's functions.
// Not all functions change their behavior with all of the options below.
type Mode uint

const (
	EntireString      Mode = 1 << iota // match the entire string, which [Pattern.Match] always does
	Filenames                          // a leading dot is only matched by a literal one; see GlobLeadingDot
	NoGlobCase                         // do case-insensitive match; shopt "nocaseglob" and "nocasematch"
	GlobLeadingDot                     // let wildcards match leading dots in filenames; shopt "dotglob"
	ExtendedOperators                  // support extended pattern matching operators; shopt "extglob" for pathname expansion
)

// maxGroupNesting is how deeply extended operator groups may be nested, so
// that a long pattern cannot overflow the Go stack. Deeper ones are literal.
const maxGroupNesting = 1000

// Pattern is a compiled pattern. It may be used concurrently.
type Pattern struct {
	segs []segment // around each "*", unless there are any groups

	nodes []node // if there are groups
	rev   []node // the same in reverse, to match from the end of a string

	leadingDot bool // a leading dot must be matched by a literal one
	badClass   bool // it has a bracket expression which ends within a class
}

type nodeKind uint8

const (
	nodeChar  nodeKind = iota // the character r
	nodeAny                   // "?"
	nodeSet                   // a bracket expression like [a-z]
	nodeStar                  // "*"
	nodeRun                   // a group whose alternatives are single characters
	nodeGroup                 // an extended operator like +(a|b)
)

type node struct {
	kind nodeKind
	op   byte // of a nodeRun or nodeGroup, one of "?*+@!"
	fold bool // whether to ignore the case of a character
	r    rune
	set  *set
	alts [][]node // of a nodeGroup
	one  []node   // of a nodeRun, any of which matches a character
}

// matches reports whether a node for a single character matches r.
func (n *node) matches(r rune) bool {
	switch n.kind {
	case nodeChar:
		return n.r == r || n.fold && n.r == foldCase(r)
	case nodeAny:
		return true
	default:
		return n.set.has(r)
	}
}

func (n *node) single() bool { return n.kind <= nodeSet }

// foldCase maps letters which only differ in case to the same one, like bash.
func foldCase(r rune) rune {
	if r < utf8.RuneSelf {
		if 'A' <= r && r <= 'Z' {
			r += 'a' - 'A'
		}
		return r
	}
	if unicode.IsUpper(r) {
		return unicode.ToLower(r)
	}
	return r
}

// Compile compiles a pattern. Like in bash, there are no invalid patterns: a
// bracket expression or group without its end is literal text.
func Compile(pat string, mode Mode) *Pattern {
	c := compiler{mode: mode}
	nodes := c.nodes(pat, 0)
	p := &Pattern{leadingDot: mode&Filenames != 0 && mode&GlobLeadingDot == 0, badClass: c.badClass}
	if c.groups {
		p.nodes, p.rev = nodes, reversed(nodes)
		return p
	}
	start := 0
	for i := range nodes {
		if nodes[i].kind == nodeStar {
			p.segs = append(p.segs, newSegment(nodes[start:i]))
			start = i + 1
		}
	}
	p.segs = append(p.segs, newSegment(nodes[start:]))
	return p
}

type compiler struct {
	mode     Mode
	groups   bool // whether there are any
	badClass bool // as in [Pattern]
}

func (c *compiler) literal(nodes []node, text string) []node {
	for len(text) > 0 {
		r, size := decode(text)
		nodes = append(nodes, c.char(r))
		text = text[size:]
	}
	return nodes
}

func (c *compiler) char(r rune) node {
	if c.mode&NoGlobCase != 0 {
		return node{kind: nodeChar, r: foldCase(r), fold: true}
	}
	return node{kind: nodeChar, r: r}
}

// nodes compiles a pattern within depth groups.
func (c *compiler) nodes(pat string, depth int) []node {
	nodes := make([]node, 0, len(pat))
	unclosed := false // whether no "[" from here on has an end
	for i := 0; i < len(pat); {
		b := pat[i]
		if c.mode&ExtendedOperators != 0 && i+1 < len(pat) && pat[i+1] == '(' && isOperator(b) {
			alts, size := splitGroup(pat[i+2:])
			if size == 0 || depth >= maxGroupNesting {
				// Like in bash, the rest is literal, even any metacharacters.
				return c.literal(nodes, pat[i:])
			}
			nodes = append(nodes, c.group(b, alts, depth+1))
			c.groups = true
			i += 2 + size
			continue
		}
		switch b {
		case '*':
			// Two in a row are the same as one.
			if n := len(nodes); n == 0 || nodes[n-1].kind != nodeStar {
				nodes = append(nodes, node{kind: nodeStar})
			}
			i++
		case '?':
			nodes = append(nodes, node{kind: nodeAny})
			i++
		case '[':
			i++
			if !unclosed {
				var set *set
				var size int
				if set, size, unclosed = c.bracket(pat[i:]); size > 0 {
					nodes = append(nodes, node{kind: nodeSet, set: set})
					i += size
					continue
				}
				for _, class := range []string{"[:", "[.", "[="} {
					c.badClass = c.badClass || strings.Contains(pat[i:], class)
				}
			}
			nodes = append(nodes, c.char('['))
		default:
			if b == '\\' && i+1 < len(pat) {
				i++ // the escaped character is literal; at the end, the backslash is
			}
			r, size := decode(pat[i:])
			nodes = append(nodes, c.char(r))
			i += size
		}
	}
	return nodes
}

func isOperator(b byte) bool { return strings.IndexByte("?*+@!", b) >= 0 }

// group compiles an extended operator.
func (c *compiler) group(op byte, alts []string, depth int) node {
	n := node{kind: nodeGroup, op: op}
	single := op != '!' && c.mode&Filenames == 0
	for _, alt := range alts {
		nodes := c.nodes(alt, depth)
		n.alts = append(n.alts, nodes)
		single = single && len(nodes) == 1 && nodes[0].single()
	}
	if single {
		n.kind = nodeRun
		for _, alt := range n.alts {
			n.one = append(n.one, alt[0])
		}
		n.alts = nil
	}
	return n
}

// splitGroup splits the text after the "(" of an extended operator into its
// alternatives. It returns the size of the text including the final ")", or
// zero if there is none.
func splitGroup(pat string) (alts []string, size int) {
	start, parens := 0, 0
	for i := 0; i < len(pat); i++ {
		switch pat[i] {
		case '\\':
			i++
		case '[':
			// Skip a bracket expression, which hides these characters.
			end := bracketEnd(pat[i+1:])
			if end < 0 {
				return nil, 0
			}
			i += end + 1
		case '(':
			parens++
		case ')':
			if parens == 0 {
				return append(alts, pat[start:i]), i + 1
			}
			parens--
		case '|':
			if parens == 0 {
				alts = append(alts, pat[start:i])
				start = i + 1
			}
		}
	}
	return nil, 0
}

// bracketEnd returns the position of the "]" which ends the bracket
// expression whose text after the "[" is given, or -1 if there is none.
func bracketEnd(pat string) int {
	i := 0
	if i < len(pat) && (pat[i] == '!' || pat[i] == '^') {
		i++
	}
	first := i
	class := byte(0) // the character which ends a class like [:alpha:]
	for ; i < len(pat); i++ {
		switch pat[i] {
		case '\\':
			i++
		case '[':
			if i+1 < len(pat) && strings.IndexByte(":.=", pat[i+1]) >= 0 {
				class = pat[i+1]
			}
		case ']':
			if class != 0 && pat[i-1] == class {
				class = 0
			} else if i > first {
				return i
			}
		}
	}
	return -1
}

// set is a bracket expression.
type set struct {
	ascii   [utf8.RuneSelf / 32]uint32 // all ASCII characters it matches
	negated bool
	fold    bool
	ranges  []runeRange
	classes []func(rune) bool
}

type runeRange struct{ from, to rune }

func (s *set) has(r rune) bool {
	if r < utf8.RuneSelf {
		return s.ascii[r/32]&(1<<(r%32)) != 0
	}
	return s.search(r) != s.negated
}

func (s *set) search(r rune) bool {
	for _, class := range s.classes {
		if class(r) {
			return true
		}
	}
	if s.fold {
		r = foldCase(r)
	}
	for _, rng := range s.ranges {
		if rng.from <= r && r <= rng.to {
			return true
		}
	}
	return false
}

// bracket compiles the bracket expression whose text after the "[" is given,
// returning the size of that text up to and including the "]". The size is
// zero if it has no end, and unclosed is set if any others which start within
// the text don't have one either.
func (c *compiler) bracket(pat string) (_ *set, size int, unclosed bool) {
	s := &set{fold: c.mode&NoGlobCase != 0}
	unclosed = true
	i := 0
	if i < len(pat) && (pat[i] == '!' || pat[i] == '^') {
		s.negated = true
		i++
	}
	for first := true; ; first = false {
		if i >= len(pat) {
			return nil, 0, unclosed
		}
		if pat[i] == ']' && !first {
			break
		}
		if name, size := className(pat[i:]); size > 0 {
			unclosed = false // the name may have any characters
			// An unknown class matches nothing.
			if class := classes[name]; class != nil {
				s.classes = append(s.classes, class)
			}
			i += size
			continue
		}
		from, size := bracketChar(pat[i:])
		if size == 0 {
			return nil, 0, unclosed
		}
		unclosed = unclosed && size <= utf8.UTFMax // likewise for a symbol
		i += size
		to := from
		if i+1 < len(pat) && pat[i] == '-' && pat[i+1] != ']' {
			to, size = bracketChar(pat[i+1:])
			if size == 0 {
				return nil, 0, unclosed
			}
			i += 1 + size
			if from < 0 || to < 0 {
				continue
			}
		}
		if s.fold {
			from, to = foldCase(from), foldCase(to)
		}
		// A range which ends before it starts matches nothing.
		if from >= 0 && from <= to {
			s.ranges = append(s.ranges, runeRange{from, to})
		}
	}
	for r := range rune(utf8.RuneSelf) {
		if s.search(r) != s.negated {
			s.ascii[r/32] |= 1 << (r % 32)
		}
	}
	return s, i + 1, false
}

// className returns the name of a character class like [:alpha:] at the start
// of a string, and its size, or zero if there is none.
func className(pat string) (name string, size int) {
	if !strings.HasPrefix(pat, "[:") {
		return "", 0
	}
	name, _, ok := strings.Cut(pat[2:], ":]")
	if !ok {
		return "", 0
	}
	return name, len(name) + 4
}

// bracketChar returns the character at the start of the text within a bracket
// expression, which may be escaped, or a collating symbol or equivalence class
// like [.a.] or [=a=], and its size. The character is -1 if there is no such
// symbol, and the size is zero at the end of the text.
func bracketChar(pat string) (rune, int) {
	if len(pat) > 1 && pat[0] == '[' && (pat[1] == '.' || pat[1] == '=') {
		if name, _, ok := strings.Cut(pat[2:], pat[1:2]+"]"); ok {
			r, size := decode(name)
			if size != len(name) || name == "" {
				r = -1
			}
			return r, len(name) + 4
		}
	}
	if len(pat) > 0 && pat[0] == '\\' {
		r, size := decode(pat[1:])
		if size == 0 {
			return 0, 0
		}
		return r, size + 1
	}
	return decode(pat)
}

func isBlank(r rune) bool { return r == ' ' || r == '\t' }

func isDigit(r rune) bool { return '0' <= r && r <= '9' }

func isAlnum(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

func isSpace(r rune) bool { return unicode.IsSpace(r) && r != 0x85 }

func isGraph(r rune) bool { return unicode.IsGraphic(r) && !unicode.IsSpace(r) }

// classes are the character classes. Digits are only those which numbers may
// have, but otherwise they aren't limited to ASCII.
var classes = map[string]func(rune) bool{
	"alnum":  isAlnum,
	"alpha":  unicode.IsLetter,
	"ascii":  func(r rune) bool { return r < utf8.RuneSelf },
	"blank":  isBlank,
	"cntrl":  unicode.IsControl,
	"digit":  isDigit,
	"graph":  isGraph,
	"lower":  unicode.IsLower,
	"print":  unicode.IsGraphic,
	"punct":  func(r rune) bool { return unicode.IsPunct(r) || r < utf8.RuneSelf && unicode.IsSymbol(r) },
	"space":  isSpace,
	"upper":  unicode.IsUpper,
	"word":   func(r rune) bool { return r == '_' || isAlnum(r) },
	"xdigit": func(r rune) bool { return isDigit(r) || 'a' <= r && r <= 'f' || 'A' <= r && r <= 'F' },
}

// invalidByte is added to each byte which isn't part of valid UTF-8, giving
// characters which only match the same byte.
const invalidByte = unicode.MaxRune + 1

// decode returns the first character of a string and its size, which is zero
// if the string is empty.
func decode(s string) (rune, int) {
	if len(s) > 0 && s[0] < utf8.RuneSelf {
		return rune(s[0]), 1
	}
	r, size := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError && size == 1 {
		r = invalidByte + rune(s[0])
	}
	return r, size
}

// decodeLast is like [decode] for the last character of a string.
func decodeLast(s string) (rune, int) {
	if len(s) > 0 && s[len(s)-1] < utf8.RuneSelf {
		return rune(s[len(s)-1]), 1
	}
	r, size := utf8.DecodeLastRuneInString(s)
	if r == utf8.RuneError && size == 1 {
		r = invalidByte + rune(s[len(s)-1])
	}
	return r, size
}

// HasMeta returns whether a string contains any unescaped pattern
// metacharacters: '*', '?', or '[' followed by a matching ']', and with
// [ExtendedOperators] an operator followed by '('. When the function returns
// false, the given pattern can only match at most one string.
//
// For example, HasMeta(`foo\*bar`) returns false, but HasMeta(`foo*bar`)
// returns true.
func HasMeta(pat string, mode Mode) bool {
	openBracket := false
	for i := 0; i < len(pat); i++ {
		switch pat[i] {
		case '\\':
			i++
		case '*', '?':
			return true
		case '+', '@', '!':
			if mode&ExtendedOperators != 0 && i+1 < len(pat) && pat[i+1] == '(' {
				return true
			}
		case '[':
			openBracket = true
		case ']':
			// Like Bash, an unmatched '[' is a literal,
			// so it can only match one string.
			if openBracket {
				return true
			}
		}
	}
	return false
}

// QuoteMeta returns a string that quotes all pattern metacharacters in the
// given text. The returned string is a pattern that matches the literal text.
//
// For example, QuoteMeta(`foo*bar?`) returns `foo\*bar\?`.
func QuoteMeta(pat string) string {
	return quote(pat, `*?[\(`)
}

// QuoteWithin is like [QuoteMeta], but also quotes the characters which only
// have a meaning within a bracket expression or an extended operator, for text
// which may be a part of one, such as the quotes in [a"-"z] or @(a"|"b).
func QuoteWithin(pat string) string {
	return quote(pat, `*?[\(|)]+@!^-:.=`)
}

func quote(pat, chars string) string {
	if !strings.ContainsAny(pat, chars) {
		return pat
	}
	// Go over bytes rather than runes, keeping invalid UTF-8 as it is.
	var sb strings.Builder
	sb.Grow(len(pat) + len(pat)/4)
	for i := range len(pat) {
		if strings.IndexByte(chars, pat[i]) >= 0 {
			sb.WriteByte('\\')
		}
		sb.WriteByte(pat[i])
	}
	return sb.String()
}
