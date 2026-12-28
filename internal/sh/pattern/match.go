package pattern

import (
	"strings"
	"unicode/utf8"
)

// segment is the text of a pattern next to a "*", or all of it, which matches
// a fixed number of characters.
type segment struct {
	lit   string // if nodes is nil
	nodes []node // for a single character each
}

func newSegment(nodes []node) segment {
	var sb strings.Builder
	for i := range nodes {
		n := &nodes[i]
		if n.kind != nodeChar || n.fold && foldable(n.r) {
			return segment{nodes: nodes}
		}
		if n.r >= invalidByte {
			sb.WriteByte(byte(n.r - invalidByte))
		} else {
			sb.WriteRune(n.r)
		}
	}
	return segment{lit: sb.String()}
}

// foldable reports whether r may be equal to another character when ignoring
// the case.
func foldable(r rune) bool { return r >= utf8.RuneSelf || 'a' <= r && r <= 'z' }

// prefix returns the size of the prefix of str which the segment matches,
// or -1 if it doesn't.
func (g *segment) prefix(str string) int {
	if g.nodes == nil {
		if strings.HasPrefix(str, g.lit) {
			return len(g.lit)
		}
		return -1
	}
	i := 0
	for j := range g.nodes {
		r, size := decode(str[i:])
		if size == 0 || !g.nodes[j].matches(r) {
			return -1
		}
		i += size
	}
	return i
}

// suffix returns the size of the suffix of str which the segment matches,
// or -1 if it doesn't.
func (g *segment) suffix(str string) int {
	if g.nodes == nil {
		if strings.HasSuffix(str, g.lit) {
			return len(g.lit)
		}
		return -1
	}
	end := len(str)
	for j := len(g.nodes) - 1; j >= 0; j-- {
		r, size := decodeLast(str[:end])
		if size == 0 || !g.nodes[j].matches(r) {
			return -1
		}
		end -= size
	}
	return len(str) - end
}

// index returns where the segment first matches within str,
// or -1 if it doesn't.
func (g *segment) index(str string) (start, end int) {
	if g.nodes == nil {
		if start = strings.Index(str, g.lit); start < 0 {
			return -1, -1
		}
		return start, start + len(g.lit)
	}
	for start < len(str) {
		// Look for the first character before trying the others.
		r, size := decode(str[start:])
		if g.nodes[0].matches(r) {
			if n := g.prefix(str[start:]); n >= 0 {
				return start, start + n
			}
		}
		start += size
	}
	return -1, -1
}

// lastIndex returns where the segment last matches within str,
// or -1 if it doesn't.
func (g *segment) lastIndex(str string) (start, end int) {
	if g.nodes == nil {
		if start = strings.LastIndex(str, g.lit); start < 0 {
			return -1, -1
		}
		return start, start + len(g.lit)
	}
	end = len(str)
	for end > 0 {
		r, size := decodeLast(str[:end])
		if g.nodes[len(g.nodes)-1].matches(r) {
			if n := g.suffix(str[:end]); n >= 0 {
				return end - n, end
			}
		}
		end -= size
	}
	return -1, -1
}

// Match reports whether the pattern matches an entire string.
func (p *Pattern) Match(str string) bool {
	hidden := p.leadingDot && strings.HasPrefix(str, ".")
	if p.nodes != nil {
		m := newMatcher(str, false)
		m.hidden = hidden
		ends := m.seq(p.nodes, []span{{0, 0}})
		return len(ends) > 0 && ends[len(ends)-1].hi == m.n
	}
	first, last := &p.segs[0], &p.segs[len(p.segs)-1]
	if hidden && !first.dot() {
		return false
	}
	n := first.prefix(str)
	if n < 0 || len(p.segs) == 1 {
		return n == len(str)
	}
	str = str[n:]
	if n = last.suffix(str); n < 0 {
		return false
	}
	_, ok := p.middle(str[:len(str)-n])
	return ok
}

// dot reports whether the segment starts with a literal dot.
func (g *segment) dot() bool {
	if g.nodes == nil {
		return strings.HasPrefix(g.lit, ".")
	}
	return g.nodes[0].kind == nodeChar && g.nodes[0].r == '.'
}

// middle finds the segments other than the first and last one within str, one
// after the other, returning the size of the part of str which that took.
func (p *Pattern) middle(str string) (size int, ok bool) {
	for i := 1; i < len(p.segs)-1; i++ {
		_, end := p.segs[i].index(str[size:])
		if end < 0 {
			return 0, false
		}
		size += end
	}
	return size, true
}

// Prefix returns the size of the longest or shortest prefix of str which the
// pattern matches, or -1 if there is none.
func (p *Pattern) Prefix(str string, shortest bool) int {
	if p.nodes != nil {
		m := newMatcher(str, false)
		ends := m.seq(p.nodes, []span{{0, 0}})
		if len(ends) == 0 {
			return -1
		}
		if shortest {
			return m.offset(ends[0].lo)
		}
		return m.offset(ends[len(ends)-1].hi)
	}
	n := p.segs[0].prefix(str)
	if n < 0 || len(p.segs) == 1 {
		return n
	}
	size, ok := p.middle(str[n:])
	if !ok {
		return -1
	}
	n += size
	index := p.segs[len(p.segs)-1].lastIndex
	if shortest {
		index = p.segs[len(p.segs)-1].index
	}
	if _, end := index(str[n:]); end >= 0 {
		return n + end
	}
	return -1
}

// Suffix is like [Pattern.Prefix], but for a suffix.
func (p *Pattern) Suffix(str string, shortest bool) int {
	if p.nodes != nil {
		m := newMatcher(str, true)
		starts := m.seq(p.rev, []span{{0, 0}})
		if len(starts) == 0 {
			return -1
		}
		start := starts[len(starts)-1].hi
		if shortest {
			start = starts[0].lo
		}
		return len(str) - m.offset(start)
	}
	last := len(p.segs) - 1
	n := p.segs[last].suffix(str)
	if n < 0 || last == 0 {
		return n
	}
	rest := str[:len(str)-n]
	if shortest {
		for i := last - 1; i >= 0; i-- {
			start, _ := p.segs[i].lastIndex(rest)
			if start < 0 {
				return -1
			}
			rest = rest[:start]
		}
		return len(str) - len(rest)
	}
	start, end := p.segs[0].index(rest)
	if start < 0 {
		return -1
	}
	if _, ok := p.middle(rest[end:]); !ok {
		return -1
	}
	return len(str) - start
}

// Replaces reports whether ${var/pattern/string} can replace anything. In bash,
// a pattern of a fixed size with an incomplete class like "[[:" doesn't.
func (p *Pattern) Replaces() bool { return !p.badClass || p.nodes != nil || len(p.segs) > 1 }

// Each calls fn with each place where the pattern matches within str, as when
// replacing them all: from left to right, each as long as possible, and
// without overlaps. It stops if fn returns false.
//
// Like in bash, an empty match may be right after another one, but not at the
// end of the string, unless the entire string is empty.
func (p *Pattern) Each(str string, fn func(start, end int) bool) {
	if p.nodes != nil {
		p.eachGroup(str, fn)
		return
	}
	if len(p.segs) == 1 && p.segs[0].nodes == nil && p.segs[0].lit == "" {
		return
	}
	for pos := 0; pos < len(str) || pos == 0; {
		start, end := p.segs[0].index(str[pos:])
		if start < 0 {
			return
		}
		start, end = start+pos, end+pos
		if len(p.segs) > 1 {
			size, ok := p.middle(str[end:])
			if !ok {
				return // nor would it match anywhere later
			}
			end += size
			if _, size = p.segs[len(p.segs)-1].lastIndex(str[end:]); size < 0 {
				return
			}
			end += size
		}
		if !fn(start, end) {
			return
		}
		if pos = end; pos == 0 {
			return // an empty string
		}
	}
}
