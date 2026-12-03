package history

import (
	"cmp"
	"context"
	"database/sql"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

// index keeps every distinct command in memory, sorted, so that
// autosuggestions and prefix history lookups run on every keystroke without
// touching the database: a lookup is a binary search plus a scan of the
// commands sharing the prefix.
type index struct {
	mu     sync.RWMutex
	byCmd  map[string]*indexEntry
	sorted []*indexEntry // by command
	maxID  int64         // newest row seen
	dirs   map[string]string
	ready  atomic.Bool
}

type indexEntry struct {
	cmd    string
	lastID int64
	lastOK bool
	cwds   []string // directories it ran in, newest first, at most maxCwds
}

const maxCwds = 4

func newIndex() *index {
	return &index{byCmd: map[string]*indexEntry{}, dirs: map[string]string{}}
}

// load reads rows newer than the newest one seen. It is used both for the
// initial load and to pick up commands from other sessions.
func (ix *index) load(ctx context.Context, s *Store) error {
	ix.mu.RLock()
	after := ix.maxID
	ix.mu.RUnlock()
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, command, cwd, exit_code FROM history WHERE id > ? ORDER BY id`, after)
	if err != nil {
		return err
	}
	defer rows.Close()
	// Hold the lock while reading: lookups don't use the index until it's
	// ready, and later refreshes are small. RawBytes avoids allocating
	// strings for the many rows that repeat a command.
	ix.mu.Lock()
	defer ix.mu.Unlock()
	bulk := !ix.ready.Load()
	var id int64
	var cmd, cwd sql.RawBytes
	var code int
	for rows.Next() {
		if err := rows.Scan(&id, &cmd, &cwd, &code); err != nil {
			return err
		}
		ix.addLocked(id, cmd, cwd, code, !bulk)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if bulk {
		ix.sorted = ix.sorted[:0]
		for _, e := range ix.byCmd {
			ix.sorted = append(ix.sorted, e)
		}
		slices.SortFunc(ix.sorted, func(a, b *indexEntry) int { return strings.Compare(a.cmd, b.cmd) })
	}
	ix.ready.Store(true)
	return nil
}

// add records a command that was just stored.
func (ix *index) add(id int64, cmd, cwd string, code int) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	ix.addLocked(id, []byte(cmd), []byte(cwd), code, true)
}

// addLocked records one row. cmdB and cwdB may be reused by the caller; they
// are only copied into strings when not seen before.
func (ix *index) addLocked(id int64, cmdB, cwdB []byte, code int, insertSorted bool) {
	e := ix.byCmd[string(cmdB)] // no allocation for a map lookup
	if e != nil && e.lastID >= id {
		return
	}
	ix.maxID = max(ix.maxID, id)
	// Directories repeat a lot; share their strings.
	cwd, ok := ix.dirs[string(cwdB)]
	if !ok {
		cwd = string(cwdB)
		ix.dirs[cwd] = cwd
	}
	if e == nil {
		cmd := string(cmdB)
		e = &indexEntry{cmd: cmd}
		ix.byCmd[cmd] = e
		if insertSorted {
			i, _ := slices.BinarySearchFunc(ix.sorted, cmd, func(e *indexEntry, c string) int {
				return strings.Compare(e.cmd, c)
			})
			ix.sorted = slices.Insert(ix.sorted, i, e)
		}
	}
	e.lastID, e.lastOK = id, code == 0
	if i := slices.Index(e.cwds, cwd); i >= 0 {
		e.cwds = slices.Delete(e.cwds, i, i+1)
	}
	e.cwds = slices.Insert(e.cwds, 0, cwd)
	if len(e.cwds) > maxCwds {
		e.cwds = e.cwds[:maxCwds]
	}
}

// reset forgets everything, for when rows were deleted.
func (ix *index) reset() {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	ix.byCmd = map[string]*indexEntry{}
	ix.sorted = nil
	ix.maxID = 0
	ix.ready.Store(false)
}

// matching calls f for every command starting with prefix.
func (ix *index) matching(prefix string, f func(e *indexEntry)) {
	i, _ := slices.BinarySearchFunc(ix.sorted, prefix, func(e *indexEntry, p string) int {
		return strings.Compare(e.cmd, p)
	})
	for ; i < len(ix.sorted) && strings.HasPrefix(ix.sorted[i].cmd, prefix); i++ {
		f(ix.sorted[i])
	}
}

// suggest picks the command to suggest for prefix: preferring commands run in
// cwd, then ones that succeeded, then the most recent.
func (ix *index) suggest(prefix, cwd string) (string, bool) {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	var best *indexEntry
	bestScore := -1
	ix.matching(prefix, func(e *indexEntry) {
		if e.cmd == prefix {
			return
		}
		score := 0
		if slices.Contains(e.cwds, cwd) {
			score += 2
		}
		if e.lastOK {
			score++
		}
		if score > bestScore || (score == bestScore && e.lastID > best.lastID) {
			best, bestScore = e, score
		}
	})
	if best == nil {
		return "", false
	}
	return best.cmd, true
}

// prefixMatches returns the distinct commands starting with prefix, newest
// first.
func (ix *index) prefixMatches(prefix string, limit int) []string {
	ix.mu.RLock()
	var found []*indexEntry
	ix.matching(prefix, func(e *indexEntry) { found = append(found, e) })
	ix.mu.RUnlock()
	slices.SortFunc(found, func(a, b *indexEntry) int { return cmp.Compare(b.lastID, a.lastID) })
	out := make([]string, 0, min(limit, len(found)))
	for _, e := range found[:min(limit, len(found))] {
		out = append(out, e.cmd)
	}
	return out
}
