package pattern

import (
	"slices"
	"unicode/utf8"
)

// A pattern with extended operators may match a string in many ways, as in
// *(a|ab)*(b|c). Instead of trying one after the other, which can take
// exponential time, a matcher goes over the nodes just once, keeping track of
// the set of all positions in the string which the nodes up to there may have
// reached. As most of them are next to each other, such as anywhere after a
// "*", the set is a list of spans.

// span is a range of positions, including both ends.
type span struct{ lo, hi int }

// matcher is a string which nodes are matched against. Its positions count
// characters rather than bytes, and from the end if reverse is set.
type matcher struct {
	str     string
	runes   []rune // unless str is ASCII
	reverse bool
	n       int // the number of characters

	// hidden is set if the string starts with a dot which only a literal
	// one may match.
	hidden bool
}

func newMatcher(str string, reverse bool) matcher {
	m := matcher{str: str, reverse: reverse, n: len(str)}
	for i := range len(str) {
		if str[i] >= utf8.RuneSelf {
			m.runes = make([]rune, 0, len(str))
			for len(str) > 0 {
				r, size := decode(str)
				m.runes = append(m.runes, r)
				str = str[size:]
			}
			m.n = len(m.runes)
			break
		}
	}
	return m
}

// at returns the character at a position.
func (m *matcher) at(i int) rune {
	if m.reverse {
		i = m.n - 1 - i
	}
	if m.runes != nil {
		return m.runes[i]
	}
	return rune(m.str[i])
}

// offset returns the position in bytes from the start of the string.
func (m *matcher) offset(i int) int {
	if m.reverse {
		i = m.n - i
	}
	if m.runes == nil {
		return i
	}
	size := 0
	for _, r := range m.runes[:i] {
		if r >= invalidByte {
			size++
		} else {
			size += utf8.RuneLen(r)
		}
	}
	return size
}

// seq returns the positions reached by a list of nodes from any of those given.
func (m *matcher) seq(nodes []node, from []span) []span {
	for i := 0; i < len(nodes) && len(from) > 0; i++ {
		n := &nodes[i]
		switch {
		case n.single():
			// Match all the single characters in a row at once.
			end := i + 1
			for end < len(nodes) && nodes[end].single() {
				end++
			}
			from = m.text(nodes[i:end], from)
			i = end - 1
		case n.kind == nodeStar:
			if m.hidden && from[0].lo == 0 {
				// It can't match a leading dot, though it may match nothing.
				rest := after(from, 0)
				from = []span{{0, 0}}
				if len(rest) > 0 {
					from = union(from, []span{{rest[0].lo, m.n}})
				}
				break
			}
			from = []span{{from[0].lo, m.n}}
		case n.kind == nodeRun:
			from = m.run(n, from)
		case n.op == '!':
			from = m.except(n, from)
		default:
			from = m.group(n, from)
		}
	}
	return from
}

// text is [matcher.seq] for nodes which match a single character each.
func (m *matcher) text(nodes []node, from []span) []span {
	var out []span
	for _, s := range from {
		for p := s.lo; p <= min(s.hi, m.n-len(nodes)); p++ {
			if m.textAt(nodes, p) {
				out = add(out, span{p + len(nodes), p + len(nodes)})
			}
		}
	}
	return out
}

func (m *matcher) textAt(nodes []node, p int) bool {
	if p == 0 && m.hidden && nodes[0].kind != nodeChar {
		return false
	}
	for i := range nodes {
		if !nodes[i].matches(m.at(p + i)) {
			return false
		}
	}
	return true
}

// run is [matcher.group] for alternatives of a single character.
func (m *matcher) run(n *node, from []span) []span {
	repeat := n.op == '*' || n.op == '+'
	least := 0
	if n.op == '@' || n.op == '+' {
		least = 1
	}
	var out []span
	seen := -1 // where the last run of characters ended
	for _, s := range from {
		for p := s.lo; p <= s.hi; p++ {
			if repeat && p <= seen {
				p = seen // the run reached all positions from here on
				continue
			}
			end := p
			for end < m.n && (repeat || end == p) && n.matchesOne(m.at(end)) {
				end++
			}
			if p+least <= end {
				out = add(out, span{p + least, end})
			}
			seen = end
		}
	}
	return out
}

func (n *node) matchesOne(r rune) bool {
	for i := range n.one {
		if n.one[i].matches(r) {
			return true
		}
	}
	return false
}

// alternatives returns the positions reached by any of a group's alternatives.
func (m *matcher) alternatives(n *node, from []span) []span {
	out := m.seq(n.alts[0], from)
	if len(n.alts) > 1 {
		out = slices.Clone(out) // as it may be from
		for _, alt := range n.alts[1:] {
			out = union(out, m.seq(alt, from))
		}
	}
	return out
}

// group matches an extended operator other than "!".
func (m *matcher) group(n *node, from []span) []span {
	next := m.alternatives(n, from)
	if n.op == '*' || n.op == '+' {
		// Repeat it from the positions which were not reached before.
		all := slices.Clone(next)
		for len(next) > 0 {
			next = subtract(m.alternatives(n, next), all)
			all = union(all, next)
		}
		next = all
	}
	if n.op == '*' || n.op == '?' {
		next = union(slices.Clone(from), next)
	}
	return next
}

// except matches the extended operator "!", which matches anything that none
// of its alternatives do.
func (m *matcher) except(n *node, from []span) []span {
	var out []span
	for _, s := range from {
		for p := s.lo; p <= s.hi; p++ {
			if k := len(out); k > 0 && out[k-1].lo <= p && out[k-1].hi == m.n {
				return out // which has all later positions
			}
			if p == 0 && m.hidden {
				continue
			}
			rest := []span{{p, m.n}}
			out = union(out, subtract(rest, m.alternatives(n, []span{{p, p}})))
		}
	}
	return out
}

// The functions below work with sorted lists of spans, which don't touch.

// add appends a span which starts after the others do.
func add(spans []span, s span) []span {
	if n := len(spans); n > 0 && s.lo <= spans[n-1].hi+1 {
		spans[n-1].hi = max(spans[n-1].hi, s.hi)
		return spans
	}
	return append(spans, s)
}

// after returns the positions after p.
func after(spans []span, p int) []span {
	var out []span
	for _, s := range spans {
		if s.hi > p {
			out = append(out, span{max(s.lo, p+1), s.hi})
		}
	}
	return out
}

// firstFrom returns the index of the first span which ends at p or later.
func firstFrom(spans []span, p int) int {
	i, _ := slices.BinarySearchFunc(spans, p, func(s span, p int) int { return s.hi - p })
	return i
}

// union adds the positions in b to a, which must not be shared.
func union(a, b []span) []span {
	if len(a) == 0 {
		return slices.Clone(b)
	}
	if len(b) == 0 {
		return a
	}
	// A group which repeats mostly adds positions near the end.
	i := firstFrom(a, b[0].lo-1)
	tail := slices.Clone(a[i:])
	a = a[:i]
	for len(tail) > 0 || len(b) > 0 {
		if len(b) == 0 || len(tail) > 0 && tail[0].lo <= b[0].lo {
			a, tail = add(a, tail[0]), tail[1:]
		} else {
			a, b = add(a, b[0]), b[1:]
		}
	}
	return a
}

// subtract returns the positions in a which aren't in b.
func subtract(a, b []span) []span {
	if len(a) == 0 || len(b) == 0 {
		return a
	}
	b = b[firstFrom(b, a[0].lo):]
	var out []span
	for _, s := range a {
		for len(b) > 0 && b[0].hi < s.lo {
			b = b[1:]
		}
		for _, t := range b {
			if t.lo > s.hi {
				break
			}
			if s.lo < t.lo {
				out = append(out, span{s.lo, t.lo - 1})
			}
			s.lo = t.hi + 1
		}
		if s.lo <= s.hi {
			out = append(out, s)
		}
	}
	return out
}

// reversed returns nodes in reverse order.
func reversed(nodes []node) []node {
	out := make([]node, len(nodes))
	for i, n := range nodes {
		if n.alts != nil {
			alts := make([][]node, len(n.alts))
			for j, alt := range n.alts {
				alts[j] = reversed(alt)
			}
			n.alts = alts
		}
		out[len(nodes)-1-i] = n
	}
	return out
}

// eachGroup implements [Pattern.Each] for patterns with groups.
func (p *Pattern) eachGroup(str string, fn func(start, end int) bool) {
	// Find all the positions where the pattern matches, going backwards from
	// anywhere, and then where each of those matches ends.
	back := newMatcher(str, true)
	starts := back.seq(p.rev, []span{{0, back.n}})
	m := back
	m.reverse = false
	pos, offs := 0, offsets{m: &m}
	for _, s := range slices.Backward(starts) {
		for start := max(m.n-s.hi, pos); start <= m.n-s.lo; start = max(start+1, pos) {
			if start == m.n && m.n > 0 {
				return
			}
			ends := m.seq(p.nodes, []span{{start, start}})
			end := ends[len(ends)-1].hi
			if !fn(offs.at(start), offs.at(end)) {
				return
			}
			pos = end
		}
	}
}

// offsets converts increasing positions of a string to bytes.
type offsets struct {
	m         *matcher
	pos, size int
}

func (o *offsets) at(pos int) int {
	if o.m.runes == nil {
		return pos
	}
	for ; o.pos < pos; o.pos++ {
		_, size := decode(o.m.str[o.size:])
		o.size += size
	}
	return o.size
}
