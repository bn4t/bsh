package history

import (
	"bytes"
	"cmp"
	"slices"
	"strings"
	"time"
)

// table holds the entire history in memory. As people run the same commands
// over and over, each distinct command is stored once, and so are directories
// and the like. This keeps the table small, and makes searching fast without
// any index, as each distinct command is looked at only once.
type table struct {
	rows   []row // by id
	next   int64 // id for the next entry
	cmds   []command
	byCmd  map[string]int32
	strs   []string // directories, sessions and hosts
	byStr  map[string]int32
	folded []byte // all commands in lower case; see [command.folded]

	// The last session, host and directory added, as most entries have the same
	// ones as the entry before.
	session, host, cwd int32

	// sorted has the commands in order once anything needs it.
	sorted []int32
}

type row struct {
	id, started, duration   int64
	exit                    int32
	cmd, cwd, session, host int32
}

// maxCwds is how many directories are remembered for each command.
const maxCwds = 4

type command struct {
	text       string
	start, end int   // in table.folded
	lastID     int64 // of the newest entry
	lastOK     bool
	numCwds    uint8
	cwds       [maxCwds]int32 // where it ran, newest first
}

func newTable() *table {
	return &table{next: 1, byCmd: map[string]int32{}, byStr: map[string]int32{}}
}

// str returns the index of a string, given that of one it is likely equal to.
func (t *table) str(b []byte, guess int32) int32 {
	if int(guess) < len(t.strs) && t.strs[guess] == string(b) {
		return guess
	}
	i, ok := t.byStr[string(b)]
	if !ok {
		i = int32(len(t.strs))
		s := string(b)
		t.strs = append(t.strs, s)
		t.byStr[s] = i
	}
	return i
}

func lower(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		c += 'a' - 'A'
	}
	return c
}

// add adds an entry, unless there already is a newer one.
func (t *table) add(it *item) {
	if it.id < t.next {
		return
	}
	t.next = it.id + 1
	i, ok := t.byCmd[string(it.cmd)]
	if !ok {
		i = int32(len(t.cmds))
		text := string(it.cmd)
		start := len(t.folded)
		for _, c := range it.cmd {
			t.folded = append(t.folded, lower(c))
		}
		if len(t.cmds) == cap(t.cmds) {
			t.cmds = slices.Grow(t.cmds, len(t.cmds)+16) // less often than append would
		}
		t.cmds = append(t.cmds, command{text: text, start: start, end: len(t.folded)})
		t.byCmd[text] = i
		if t.sorted != nil {
			t.sorted = slices.Insert(t.sorted, t.search(text), i)
		}
	}
	t.session, t.host, t.cwd = t.str(it.session, t.session), t.str(it.host, t.host), t.str(it.cwd, t.cwd)
	r := row{
		id: it.id, started: it.started, duration: it.duration, exit: int32(it.exit),
		cmd: i, cwd: t.cwd, session: t.session, host: t.host,
	}
	t.rows = append(t.rows, r)

	c := &t.cmds[i]
	c.lastID, c.lastOK = r.id, r.exit == 0
	at := slices.Index(c.cwds[:c.numCwds], r.cwd)
	if at < 0 {
		if c.numCwds < maxCwds {
			c.numCwds++
		}
		at = int(c.numCwds) - 1
	}
	copy(c.cwds[1:at+1], c.cwds[:at])
	c.cwds[0] = r.cwd
}

func (t *table) entry(r *row) Entry {
	return Entry{
		ID:        r.id,
		Command:   t.cmds[r.cmd].text,
		Cwd:       t.strs[r.cwd],
		ExitCode:  int(r.exit),
		StartedAt: time.UnixMilli(r.started),
		Duration:  time.Duration(r.duration) * time.Millisecond,
		Session:   t.strs[r.session],
		Hostname:  t.strs[r.host],
	}
}

// row returns the row with an id, or nil.
func (t *table) row(id int64) *row {
	i, ok := slices.BinarySearchFunc(t.rows, id, func(r row, id int64) int { return cmp.Compare(r.id, id) })
	if !ok {
		return nil
	}
	return &t.rows[i]
}

// find runs a query, returning the entries newest first.
func (t *table) find(q *Query) []Entry {
	limit := q.Limit
	if limit <= 0 {
		limit = 100
	}
	scope := int32(-1)
	if q.Scope != ScopeGlobal {
		name := q.Cwd
		if q.Scope == ScopeSession {
			name = q.Session
		}
		var ok bool
		if scope, ok = t.byStr[name]; !ok {
			return nil
		}
	}
	var terms [][]byte
	for term := range strings.FieldsSeq(q.Text) {
		folded := []byte(term)
		for i, c := range folded {
			folded[i] = lower(c)
		}
		terms = append(terms, folded)
	}
	// The longest term is likely the rarest.
	slices.SortStableFunc(terms, func(a, b []byte) int { return len(b) - len(a) })

	// What is known about each command.
	const (
		unknown = iota
		matches
		skip // it doesn't match, or it was already found
	)
	known := make([]uint8, len(t.cmds))
	var found []Entry
	for i := len(t.rows) - 1; i >= 0 && len(found) < limit; i-- {
		r := &t.rows[i]
		if known[r.cmd] == skip ||
			q.Scope == ScopeCwd && r.cwd != scope ||
			q.Scope == ScopeSession && r.session != scope ||
			q.Status > 0 && r.exit != 0 ||
			q.Status < 0 && r.exit == 0 {
			continue
		}
		if known[r.cmd] == unknown {
			c := &t.cmds[r.cmd]
			known[r.cmd] = matches
			for _, term := range terms {
				if !bytes.Contains(t.folded[c.start:c.end], term) {
					known[r.cmd] = skip
					break
				}
			}
			if known[r.cmd] == skip {
				continue
			}
		}
		found = append(found, t.entry(r))
		if q.Dedupe {
			known[r.cmd] = skip
		}
	}
	return found
}

// search returns the position of a command in t.sorted.
func (t *table) search(text string) int {
	i, _ := slices.BinarySearchFunc(t.sorted, text, func(i int32, text string) int {
		return strings.Compare(t.cmds[i].text, text)
	})
	return i
}

// withPrefix returns the commands which start with prefix, in order.
func (t *table) withPrefix(prefix string) []int32 {
	if t.sorted == nil {
		t.sorted = make([]int32, len(t.cmds), len(t.cmds)+len(t.cmds)/8+16)
		for i := range t.sorted {
			t.sorted[i] = int32(i)
		}
		slices.SortFunc(t.sorted, func(a, b int32) int { return strings.Compare(t.cmds[a].text, t.cmds[b].text) })
	}
	found := t.sorted[t.search(prefix):]
	// They are all next to each other.
	lo, hi := 0, len(found)
	for lo < hi {
		if m := (lo + hi) / 2; strings.HasPrefix(t.cmds[found[m]].text, prefix) {
			lo = m + 1
		} else {
			hi = m
		}
	}
	return found[:lo]
}

// suggest picks the command to suggest for prefix: preferring commands run in
// cwd, then ones that succeeded, then the most recent.
func (t *table) suggest(prefix, cwd string) (string, bool) {
	dir, ok := t.byStr[cwd]
	if !ok {
		dir = -1
	}
	var best *command
	bestScore := -1
	for _, i := range t.withPrefix(prefix) {
		c := &t.cmds[i]
		score := 0
		for _, d := range c.cwds[:c.numCwds] {
			if d == dir {
				score = 2
			}
		}
		if c.lastOK {
			score++
		}
		if (score > bestScore || score == bestScore && c.lastID > best.lastID) && c.text != prefix {
			best, bestScore = c, score
		}
	}
	if best == nil {
		return "", false
	}
	return best.text, true
}

// prefixMatches returns the distinct commands starting with prefix, newest
// first.
func (t *table) prefixMatches(prefix string, limit int) []string {
	if n := len(t.withPrefix(prefix)); n > limit && n > 100 {
		// Looking through the entries is faster than sorting many commands.
		out := make([]string, 0, max(0, limit))
		for i := len(t.rows) - 1; i >= 0 && len(out) < limit; i-- {
			r := &t.rows[i]
			if c := &t.cmds[r.cmd]; c.lastID == r.id && strings.HasPrefix(c.text, prefix) {
				out = append(out, c.text)
			}
		}
		return out
	}
	found := slices.Clone(t.withPrefix(prefix))
	slices.SortFunc(found, func(a, b int32) int { return cmp.Compare(t.cmds[b].lastID, t.cmds[a].lastID) })
	found = found[:max(0, min(limit, len(found)))]
	out := make([]string, len(found))
	for i, c := range found {
		out[i] = t.cmds[c].text
	}
	return out
}

func (t *table) stats(topN int) Stats {
	st := Stats{Total: len(t.rows), Distinct: len(t.cmds)}
	sessions := map[int32]bool{}
	counts := make([]int, len(t.cmds))
	first := int64(0)
	for i := range t.rows {
		r := &t.rows[i]
		sessions[r.session] = true
		counts[r.cmd]++
		if r.exit != 0 {
			st.Failed++
		}
		if i == 0 || r.started < first {
			first = r.started
		}
	}
	st.Sessions = len(sessions)
	if len(t.rows) > 0 {
		st.First = time.UnixMilli(first)
	}
	// Count by the first word of the command.
	programs := map[string]int{}
	for i, n := range counts {
		name, _, _ := strings.Cut(strings.TrimLeft(t.cmds[i].text, " "), " ")
		programs[name] += n
	}
	for name, n := range programs {
		st.Top = append(st.Top, CommandCount{name, n})
	}
	slices.SortFunc(st.Top, func(a, b CommandCount) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), strings.Compare(a.Command, b.Command))
	})
	st.Top = st.Top[:max(0, min(topN, len(st.Top)))]
	return st
}
