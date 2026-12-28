// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package internal

import (
	"errors"
	"regexp/syntax"
	"slices"
	"strings"
	"unicode/utf8"
)

// backRefRune plus n stands for the back reference \n in an expression which
// the regexp package parses, as it has no syntax for them. These are at the end
// of a plane for private use.
const backRefRune rune = 0x10FFF0

// backRefRegexp matches regular expressions with back references by trying all
// ways to match, as these can't be matched in linear time.
type backRefRegexp struct {
	start backRefFunc
	caps  int
}

// backRefFunc matches part of an expression at the given offset, calling next
// with where that ends until it returns true, in order of preference.
type backRefFunc func(m *backRefMatch, pos int, next func(int) bool) bool

type backRefMatch struct {
	str   string
	caps  []int // the start and end of each group, or -1
	best  []int // the longest match so far
	steps int
	depth int
}

const (
	// maxBackRefSteps is how long to look for a longer match than what was
	// found, or for any.
	maxBackRefSteps = 1 << 20
	// maxBackRefDepth limits the use of the stack.
	maxBackRefDepth = 100_000
)

var errBackRefLimit = errors.New("regular expression with back references takes too long to match")

func compileBackRefs(expr string) (*backRefRegexp, error) {
	re, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		return nil, errors.New("not supported")
	}
	return &backRefRegexp{start: backRefNode(re), caps: re.MaxCap() + 1}, nil
}

// match is like [PosixRegexp.Match].
func (re *backRefRegexp) match(str string) (groups []string, err error) {
	m := &backRefMatch{str: str, caps: make([]int, 2*re.caps)}
	defer func() {
		if r := recover(); r != nil {
			if r != errBackRefLimit {
				panic(r)
			}
			groups, err = nil, errBackRefLimit
		}
	}()
	for start := 0; start <= len(str); {
		for i := range m.caps {
			m.caps[i] = -1
		}
		re.start(m, start, func(end int) bool {
			if m.best == nil || end > m.best[1] {
				m.caps[0], m.caps[1] = start, end
				m.best = slices.Clone(m.caps)
			}
			return end == len(str) || m.steps > maxBackRefSteps/16
		})
		if m.best != nil {
			break
		}
		_, size := utf8.DecodeRuneInString(str[start:])
		start += max(size, 1)
	}
	if m.best == nil {
		return nil, nil
	}
	groups = make([]string, re.caps)
	for i := range groups {
		if m.best[2*i] >= 0 {
			groups[i] = str[m.best[2*i]:m.best[2*i+1]]
		}
	}
	return groups, nil
}

func (m *backRefMatch) step() {
	if m.steps++; m.steps > maxBackRefSteps || m.depth > maxBackRefDepth {
		panic(errBackRefLimit)
	}
}

func backRefNode(re *syntax.Regexp) backRefFunc {
	subs := make([]backRefFunc, len(re.Sub))
	for i, sub := range re.Sub {
		subs[i] = backRefNode(sub)
	}
	switch re.Op {
	case syntax.OpNoMatch:
		return func(*backRefMatch, int, func(int) bool) bool { return false }
	case syntax.OpEmptyMatch:
		return func(_ *backRefMatch, pos int, next func(int) bool) bool { return next(pos) }
	case syntax.OpLiteral:
		return backRefLiteral(re.Rune, re.Flags&syntax.FoldCase != 0)
	case syntax.OpCharClass, syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		return func(m *backRefMatch, pos int, next func(int) bool) bool {
			end, ok := backRefChar(re, m.str, pos)
			return ok && next(end)
		}
	case syntax.OpBeginText, syntax.OpEndText, syntax.OpBeginLine, syntax.OpEndLine,
		syntax.OpWordBoundary, syntax.OpNoWordBoundary:
		want := map[syntax.Op]syntax.EmptyOp{
			syntax.OpBeginText: syntax.EmptyBeginText, syntax.OpEndText: syntax.EmptyEndText,
			syntax.OpBeginLine: syntax.EmptyBeginLine, syntax.OpEndLine: syntax.EmptyEndLine,
			syntax.OpWordBoundary: syntax.EmptyWordBoundary, syntax.OpNoWordBoundary: syntax.EmptyNoWordBoundary,
		}[re.Op]
		return func(m *backRefMatch, pos int, next func(int) bool) bool {
			before, after := rune(-1), rune(-1)
			if pos > 0 {
				before, _ = utf8.DecodeLastRuneInString(m.str[:pos])
			}
			if pos < len(m.str) {
				after, _ = utf8.DecodeRuneInString(m.str[pos:])
			}
			return syntax.EmptyOpContext(before, after)&want != 0 && next(pos)
		}
	case syntax.OpCapture:
		i := 2 * re.Cap
		return func(m *backRefMatch, pos int, next func(int) bool) bool {
			return subs[0](m, pos, func(end int) bool {
				start, oldEnd := m.caps[i], m.caps[i+1]
				m.caps[i], m.caps[i+1] = pos, end
				if next(end) {
					return true
				}
				m.caps[i], m.caps[i+1] = start, oldEnd
				return false
			})
		}
	case syntax.OpConcat:
		return func(m *backRefMatch, pos int, next func(int) bool) bool { return backRefConcat(subs, m, pos, next) }
	case syntax.OpAlternate:
		return func(m *backRefMatch, pos int, next func(int) bool) bool {
			for _, sub := range subs {
				if sub(m, pos, next) {
					return true
				}
			}
			return false
		}
	case syntax.OpStar:
		return backRefRepeat(re.Sub[0], subs[0], 0, -1)
	case syntax.OpPlus:
		return backRefRepeat(re.Sub[0], subs[0], 1, -1)
	case syntax.OpQuest:
		return backRefRepeat(re.Sub[0], subs[0], 0, 1)
	case syntax.OpRepeat:
		return backRefRepeat(re.Sub[0], subs[0], re.Min, re.Max)
	}
	panic("unexpected regular expression: " + re.String())
}

// backRefLiteral matches characters or back references.
func backRefLiteral(runes []rune, fold bool) backRefFunc {
	return func(m *backRefMatch, pos int, next func(int) bool) bool {
		for _, r := range runes {
			want := string(r)
			if n := r - backRefRune; n >= 1 && n <= 9 {
				if m.caps[2*n] < 0 {
					return false
				}
				want = m.str[m.caps[2*n]:m.caps[2*n+1]]
			}
			rest := m.str[pos:]
			switch {
			case strings.HasPrefix(rest, want):
				pos += len(want)
			case fold:
				// The other case may be longer or shorter.
				end := 0
				for range utf8.RuneCountInString(want) {
					_, size := utf8.DecodeRuneInString(rest[end:])
					end += size
				}
				if !strings.EqualFold(rest[:end], want) {
					return false
				}
				pos += end
			default:
				return false
			}
		}
		return next(pos)
	}
}

// backRefChar matches a single character.
func backRefChar(re *syntax.Regexp, str string, pos int) (int, bool) {
	r, size := utf8.DecodeRuneInString(str[pos:])
	if size == 0 {
		return 0, false
	}
	switch re.Op {
	case syntax.OpAnyChar:
		return pos + size, true
	case syntax.OpAnyCharNotNL:
		return pos + size, r != '\n'
	}
	for i := 0; i < len(re.Rune); i += 2 {
		if r >= re.Rune[i] && r <= re.Rune[i+1] {
			return pos + size, true
		}
	}
	return 0, false
}

func backRefConcat(subs []backRefFunc, m *backRefMatch, pos int, next func(int) bool) bool {
	if len(subs) == 0 {
		return next(pos)
	}
	return subs[0](m, pos, func(end int) bool { return backRefConcat(subs[1:], m, end, next) })
}

// backRefRepeat matches something repeatedly, as often as possible first.
// A negative high has no limit.
func backRefRepeat(re *syntax.Regexp, sub backRefFunc, low, high int) backRefFunc {
	switch re.Op {
	case syntax.OpCharClass, syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		// The most common case, which doesn't need the stack.
		return func(m *backRefMatch, pos int, next func(int) bool) bool {
			ends := []int{pos}
			for high < 0 || len(ends) <= high {
				end, ok := backRefChar(re, m.str, pos)
				if !ok {
					break
				}
				pos = end
				ends = append(ends, pos)
			}
			m.steps += len(ends) / 8
			for i := len(ends) - 1; i >= low; i-- {
				m.step()
				if next(ends[i]) {
					return true
				}
			}
			return false
		}
	}
	var repeat func(m *backRefMatch, n, pos int, next func(int) bool) bool
	repeat = func(m *backRefMatch, n, pos int, next func(int) bool) bool {
		m.depth++
		m.step()
		done := (high < 0 || n < high) && sub(m, pos, func(end int) bool {
			return (end > pos || n < low) && repeat(m, n+1, end, next)
		})
		done = done || n >= low && next(pos)
		m.depth--
		return done
	}
	return func(m *backRefMatch, pos int, next func(int) bool) bool { return repeat(m, 0, pos, next) }
}
