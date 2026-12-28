// Package history implements bsh's command history: a small database made for
// just this, consisting of a log file which any number of shells append to,
// and a table of its entries in memory which answers all queries.
package history

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Entry is one executed command.
type Entry struct {
	ID        int64
	Command   string
	Cwd       string
	ExitCode  int
	StartedAt time.Time
	Duration  time.Duration
	Session   string
	Hostname  string
}

// Scope narrows a search to part of the history.
type Scope int

const (
	ScopeGlobal  Scope = iota // all history
	ScopeCwd                  // commands run in the current directory
	ScopeSession              // commands run in this shell session
)

func (s Scope) String() string {
	switch s {
	case ScopeCwd:
		return "directory"
	case ScopeSession:
		return "session"
	default:
		return "global"
	}
}

// Next cycles through the scopes.
func (s Scope) Next() Scope { return (s + 1) % 3 }

// Query describes a history search.
type Query struct {
	Text    string // whitespace-separated terms; every term must appear
	Scope   Scope
	Cwd     string
	Session string
	Status  int // 0 any, 1 only successful, -1 only failed
	Limit   int
	Dedupe  bool // collapse identical commands, keeping the newest
}

// Store is a handle to the history.
type Store struct {
	Session  string
	hostname string

	// ImportErr is why entries of the SQLite database which older versions
	// of bsh used couldn't be imported, if so.
	ImportErr error

	loaded atomic.Bool // whether the file was read for the first time

	mu       sync.Mutex // for what follows
	log      *logFile
	table    *table
	imported int64 // last id imported from the SQLite database
	base     int64 // the lowest id for entries which are newer than this session
}

// DefaultPath returns where the history lives: $BSH_HISTFILE, else
// $XDG_DATA_HOME/bsh/history.log, else ~/.local/share/bsh/history.log.
func DefaultPath() string {
	if p := os.Getenv("BSH_HISTFILE"); p != "" {
		return p
	}
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(base, "bsh", "history.log")
}

// Open opens (creating if needed) the history file at path.
//
// Older versions of bsh kept the history in an SQLite database. If there is
// one with the extension .db next to path, its entries are imported. If path
// itself is one, the history is kept next to it with the extension .log. The
// database is left as it is.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if p, err := filepath.EvalSymlinks(path); err == nil {
		path = p
	}
	legacy := strings.TrimSuffix(path, filepath.Ext(path)) + ".db"
	if isSQLite(path) {
		legacy = path
		path = strings.TrimSuffix(path, filepath.Ext(path)) + ".log"
	}
	log, err := openLog(path)
	if err != nil {
		return nil, err
	}
	host, _ := os.Hostname()
	s := &Store{Session: newSessionID(), hostname: host, log: log, table: newTable()}
	if isSQLite(legacy) {
		s.ImportErr = s.importLegacy(legacy)
	}
	return s, nil
}

// InMemory returns a history which isn't stored, for when the one at path can't
// be written to. It starts with what path has, if that can be read.
func InMemory(path string) *Store {
	host, _ := os.Hostname()
	s := &Store{Session: newSessionID(), hostname: host, table: newTable()}
	if f, err := os.Open(path); err == nil {
		defer f.Close()
		if info, err := f.Stat(); err == nil && info.Mode().IsRegular() && checkMagic(f) == nil {
			s.log = &logFile{path: path, f: f, info: info, off: headerSize}
			_ = s.read()
			s.log = nil
		}
	}
	s.base = s.table.next
	s.loaded.Store(true)
	return s
}

func newSessionID() string {
	// It only has to be unique, and crypto/rand would slow down every start of
	// the shell, as it brings a lot of code to load.
	return fmt.Sprintf("%016x", rand.Uint64())
}

// Path returns where the history is stored, or "" if it isn't.
func (s *Store) Path() string {
	if s.log == nil {
		return ""
	}
	return s.log.path
}

// Close closes the history file.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.log == nil {
		return nil
	}
	return s.log.f.Close()
}

// Preload reads the history in the background, so that it is ready when an
// interactive shell needs it.
func (s *Store) Preload() {
	go func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.sync() == nil {
			s.table.withPrefix("")
		}
	}()
}

// Refresh picks up commands which other sessions stored since the last call.
// Queries other than for suggestions always do.
func (s *Store) Refresh() {
	if !s.loaded.Load() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.sync()
}

// sync brings the table up to date with the file.
func (s *Store) sync() error {
	if s.log == nil {
		return nil
	}
	if s.log.replaced() {
		if err := s.log.open(); err != nil {
			return err
		}
		s.table, s.imported = newTable(), 0
	}
	return s.read()
}

func (s *Store) read() error {
	var it item
	expect := func(size int) {
		// Entries hardly take less than 64 bytes. Growing step by step would leave
		// several times the memory needed to the garbage collector.
		s.table.rows = slices.Grow(s.table.rows, size/64)
	}
	err := s.log.read(expect, func(payload []byte) error {
		for len(payload) > 0 {
			var err error
			if payload, err = it.next(payload); err != nil {
				return nil // written by a newer version; skip the rest
			}
			s.apply(&it)
		}
		return nil
	})
	if err == nil && !s.loaded.Load() {
		s.base = s.table.next
		s.loaded.Store(true)
	}
	return err
}

func (s *Store) apply(it *item) {
	switch it.kind {
	case itemEntry:
		s.table.add(it)
	case itemState:
		s.table.next = max(s.table.next, it.id)
		s.imported = max(s.imported, it.imported)
	}
}

// locked runs fn while no other shell can write, with the table up to date.
func (s *Store) locked(fn func() error) error {
	if s.log == nil {
		return fn()
	}
	reopened, err := s.log.lock()
	if reopened {
		s.table, s.imported = newTable(), 0
	}
	if err != nil {
		return err
	}
	defer func() { s.log.unlock() }() // not necessarily the same file
	if err := s.read(); err != nil {
		return err
	}
	return fn()
}

// write appends the items in payload, with the lock held.
func (s *Store) write(payload []byte) error {
	if s.log != nil {
		if err := s.log.append(payload); err != nil {
			return err
		}
	}
	var it item
	for len(payload) > 0 {
		var err error
		if payload, err = it.next(payload); err != nil {
			return err
		}
		s.apply(&it)
	}
	return nil
}

// Add records a finished command and returns its id.
func (s *Store) Add(ctx context.Context, e Entry) (int64, error) {
	if e.Session == "" {
		e.Session = s.Session
	}
	if e.Hostname == "" {
		e.Hostname = s.hostname
	}
	if e.StartedAt.IsZero() {
		e.StartedAt = time.Now()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var id int64
	err := s.locked(func() error {
		id = s.table.next
		return s.write(appendEntry(nil, id, &e))
	})
	if err != nil {
		return 0, err
	}
	return id, nil
}

// addAll records entries, either all or none.
func (s *Store) addAll(entries []Entry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.locked(func() error {
		var payload []byte
		for i := range entries {
			payload = appendEntry(payload, s.table.next+int64(i), &entries[i])
		}
		if len(payload) == 0 {
			return nil
		}
		return s.write(payload)
	})
}

// query runs fn with the table up to date.
func (s *Store) query(fn func(t *table)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.sync(); err != nil {
		return err
	}
	fn(s.table)
	return nil
}

// Last returns the most recent command recorded in this session, if any.
func (s *Store) Last(ctx context.Context) (cmd string, ok bool) {
	_ = s.query(func(t *table) {
		own, known := t.byStr[s.Session]
		for i := len(t.rows) - 1; known && i >= 0 && !ok; i-- {
			if r := &t.rows[i]; r.session == own {
				cmd, ok = t.cmds[r.cmd].text, true
			}
		}
	})
	return cmd, ok
}

// Previous calls fn with the commands which come before the next one, newest
// first, until it returns false. These are the ones that a session of bash would
// have: its own, and what the history had when it started, but not what others
// ran since.
func (s *Store) Previous(fn func(e Entry) bool) {
	_ = s.query(func(t *table) {
		own, ok := t.byStr[s.Session]
		for i := len(t.rows) - 1; i >= 0; i-- {
			r := &t.rows[i]
			if (r.id < s.base || ok && r.session == own) && !fn(t.entry(r)) {
				return
			}
		}
	})
}

// NextID returns the id which the next entry will get, unless another session
// adds one before.
func (s *Store) NextID() (id int64) {
	_ = s.memory(func(t *table) { id = t.next })
	return id
}

// Search runs q and returns matching entries, newest first. Terms match
// anywhere in a command, ignoring the case of ASCII letters.
func (s *Store) Search(ctx context.Context, q Query) (found []Entry, err error) {
	err = s.query(func(t *table) { found = t.find(&q) })
	return found, err
}

// Suggest returns the best completion of prefix for an autosuggestion:
// the newest command starting with prefix, preferring ones run in cwd and
// ones that succeeded. As it runs for each key typed, it doesn't look at the
// file; see [Store.Refresh].
func (s *Store) Suggest(ctx context.Context, prefix, cwd string) (cmd string, ok bool) {
	if prefix == "" {
		return "", false
	}
	_ = s.memory(func(t *table) { cmd, ok = t.suggest(prefix, cwd) })
	return cmd, ok
}

// PrefixMatches returns distinct commands starting with prefix, newest first.
// It backs Up/Down history navigation. Like Suggest, it only looks at memory.
func (s *Store) PrefixMatches(ctx context.Context, prefix string, limit int) (cmds []string, err error) {
	err = s.memory(func(t *table) { cmds = t.prefixMatches(prefix, limit) })
	return cmds, err
}

// memory runs fn with the table as it is, unless it is yet to be read.
func (s *Store) memory(fn func(t *table)) error {
	if !s.loaded.Load() {
		return s.query(fn)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s.table)
	return nil
}

// Delete removes entries by id and returns how many were removed.
func (s *Store) Delete(ctx context.Context, ids ...int64) (int64, error) {
	return s.remove(func(t *table, r *row) bool { return slices.Contains(ids, r.id) })
}

// DeleteCommand removes every entry whose command is exactly cmd.
func (s *Store) DeleteCommand(ctx context.Context, cmd string) (int64, error) {
	return s.remove(func(t *table, r *row) bool { return t.cmds[r.cmd].text == cmd })
}

// remove deletes the entries for which del returns true, by writing the
// others to a new file.
func (s *Store) remove(del func(t *table, r *row) bool) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	err := s.locked(func() error {
		t := s.table
		var frames, payload []byte
		for i := range t.rows {
			if del(t, &t.rows[i]) {
				n++
				continue
			}
			e := t.entry(&t.rows[i])
			payload = appendEntry(payload, e.ID, &e)
			if len(payload) >= rewriteFrame && s.log != nil {
				frames = appendFrame(frames, payload)
				payload = payload[:0]
			}
		}
		if n == 0 {
			return nil
		}
		// This must come last, as entries with a lower id are ignored after it.
		payload = appendState(payload, t.next, s.imported)
		if s.log == nil {
			s.table = newTable()
			return s.write(payload)
		}
		frames = appendFrame(frames, payload)
		if err := s.log.rewrite(frames); err != nil {
			n = 0
			return err
		}
		// Read it again, as what is known about commands may have changed.
		s.log.off = headerSize
		s.table = newTable()
		return s.read()
	})
	return n, err
}

// Stats summarizes the history.
type Stats struct {
	Total    int
	Distinct int
	Sessions int
	Failed   int
	First    time.Time
	Top      []CommandCount
}

// CommandCount is a command word with how often it was run.
type CommandCount struct {
	Command string
	Count   int
}

// Stats computes summary statistics, including the topN most used programs.
func (s *Store) Stats(ctx context.Context, topN int) (st Stats, err error) {
	err = s.query(func(t *table) { st = t.stats(topN) })
	return st, err
}

// ErrUnknownFormat is returned by Import for an unrecognized history file.
var ErrUnknownFormat = errors.New("unknown history format")

// Get returns the entry with the given id.
func (s *Store) Get(ctx context.Context, id int64) (e Entry, ok bool) {
	_ = s.query(func(t *table) {
		if r := t.row(id); r != nil {
			e, ok = t.entry(r), true
		}
	})
	return e, ok
}
