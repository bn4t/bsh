// Package history implements bsh's SQLite-backed command history.
package history

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver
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

// Store is a handle to the history database.
type Store struct {
	db       *sql.DB
	Session  string
	hostname string
	ix       *index // nil until EnableIndex
}

// EnableIndex loads the distinct commands into memory in the background, so
// that Suggest and PrefixMatches no longer query the database. Interactive
// shells call it; until it's loaded, lookups use the database.
func (s *Store) EnableIndex() {
	s.ix = newIndex()
	go s.ix.load(context.Background(), s)
}

// Refresh picks up commands other sessions stored since the last call.
func (s *Store) Refresh(ctx context.Context) {
	if s.ix != nil && s.ix.ready.Load() {
		_ = s.ix.load(ctx, s)
	}
}

// reindex reloads the index after rows were deleted.
func (s *Store) reindex() {
	if s.ix != nil {
		s.ix.reset()
		go s.ix.load(context.Background(), s)
	}
}

const schema = `
CREATE TABLE IF NOT EXISTS history (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	command     TEXT    NOT NULL,
	cwd         TEXT    NOT NULL DEFAULT '',
	exit_code   INTEGER NOT NULL DEFAULT 0,
	started_at  INTEGER NOT NULL,          -- unix milliseconds
	duration_ms INTEGER NOT NULL DEFAULT 0,
	session     TEXT    NOT NULL DEFAULT '',
	hostname    TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS history_command ON history(command);
CREATE INDEX IF NOT EXISTS history_cwd     ON history(cwd);
CREATE INDEX IF NOT EXISTS history_session ON history(session);
CREATE INDEX IF NOT EXISTS history_started ON history(started_at);
`

// DefaultPath returns where the history database lives: $BSH_HISTFILE, else
// $XDG_DATA_HOME/bsh/history.db, else ~/.local/share/bsh/history.db.
func DefaultPath() string {
	if p := os.Getenv("BSH_HISTFILE"); p != "" {
		return p
	}
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(base, "bsh", "history.db")
}

// Open opens (creating if needed) the history database at path.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// WAL + busy timeout so several shells can write concurrently.
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("history: init schema: %w", err)
	}
	_ = os.Chmod(path, 0o600)
	host, _ := os.Hostname()
	return &Store{db: db, Session: newSessionID(), hostname: host}, nil
}

func newSessionID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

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
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO history (command, cwd, exit_code, started_at, duration_ms, session, hostname)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		e.Command, e.Cwd, e.ExitCode, e.StartedAt.UnixMilli(), e.Duration.Milliseconds(), e.Session, e.Hostname)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err == nil && s.ix != nil {
		s.ix.add(id, e.Command, e.Cwd, e.ExitCode)
	}
	return id, err
}

// Last returns the most recent command recorded in this session, if any.
func (s *Store) Last(ctx context.Context) (string, bool) {
	var cmd string
	err := s.db.QueryRowContext(ctx,
		`SELECT command FROM history WHERE session = ? ORDER BY id DESC LIMIT 1`, s.Session).Scan(&cmd)
	return cmd, err == nil
}

// escapeLike escapes LIKE wildcards; use with ESCAPE '\'.
func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// Search runs q and returns matching entries, newest first.
func (s *Store) Search(ctx context.Context, q Query) ([]Entry, error) {
	var where []string
	var args []any
	for term := range strings.FieldsSeq(q.Text) {
		where = append(where, `command LIKE ? ESCAPE '\'`)
		args = append(args, "%"+escapeLike(term)+"%")
	}
	switch q.Scope {
	case ScopeCwd:
		where = append(where, "cwd = ?")
		args = append(args, q.Cwd)
	case ScopeSession:
		where = append(where, "session = ?")
		args = append(args, q.Session)
	}
	switch {
	case q.Status > 0:
		where = append(where, "exit_code = 0")
	case q.Status < 0:
		where = append(where, "exit_code != 0")
	}
	cond := ""
	if len(where) > 0 {
		cond = "WHERE " + strings.Join(where, " AND ")
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 100
	}
	var query string
	if q.Dedupe {
		// Newest row per distinct command.
		query = `SELECT h.id, h.command, h.cwd, h.exit_code, h.started_at, h.duration_ms, h.session, h.hostname
			FROM history h JOIN (
				SELECT MAX(id) AS id FROM history ` + cond + ` GROUP BY command
			) m ON h.id = m.id ORDER BY h.id DESC LIMIT ?`
	} else {
		query = `SELECT id, command, cwd, exit_code, started_at, duration_ms, session, hostname
			FROM history ` + cond + ` ORDER BY id DESC LIMIT ?`
	}
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var e Entry
		var started, dur int64
		if err := rows.Scan(&e.ID, &e.Command, &e.Cwd, &e.ExitCode, &started, &dur, &e.Session, &e.Hostname); err != nil {
			return nil, err
		}
		e.StartedAt = time.UnixMilli(started)
		e.Duration = time.Duration(dur) * time.Millisecond
		out = append(out, e)
	}
	return out, rows.Err()
}

// prefixRange returns bounds so that prefix <= command < upper selects every
// command starting with prefix, letting SQLite use the command index.
func prefixRange(prefix string) (string, string) {
	return prefix, prefix + "\xff"
}

// Suggest returns the best completion of prefix for an autosuggestion:
// the newest command starting with prefix, preferring ones run in cwd and
// ones that succeeded.
//
// It looks at the most recent matches only, walking history newest-first,
// so it stays fast on short prefixes that match most of a large history.
func (s *Store) Suggest(ctx context.Context, prefix, cwd string) (string, bool) {
	if prefix == "" {
		return "", false
	}
	if s.ix != nil && s.ix.ready.Load() {
		return s.ix.suggest(prefix, cwd)
	}
	lo, hi := prefixRange(prefix)
	rows, err := s.db.QueryContext(ctx,
		`SELECT command, cwd, exit_code FROM history NOT INDEXED
		 WHERE command >= ? AND command < ? AND command != ?
		 ORDER BY id DESC LIMIT 200`,
		lo, hi, prefix)
	if err != nil {
		return "", false
	}
	defer rows.Close()
	best, bestScore := "", -1
	for rows.Next() {
		var cmd, dir string
		var code int
		if err := rows.Scan(&cmd, &dir, &code); err != nil {
			return "", false
		}
		score := 0
		if dir == cwd {
			score += 2
		}
		if code == 0 {
			score++
		}
		if score > bestScore { // rows are newest-first; ties keep the newest
			best, bestScore = cmd, score
			if score == 3 {
				break
			}
		}
	}
	return best, bestScore >= 0
}

// PrefixMatches returns distinct commands starting with prefix, newest first.
// It backs Up/Down history navigation.
func (s *Store) PrefixMatches(ctx context.Context, prefix string, limit int) ([]string, error) {
	if s.ix != nil && s.ix.ready.Load() {
		return s.ix.prefixMatches(prefix, limit), nil
	}
	lo, hi := prefixRange(prefix)
	rows, err := s.db.QueryContext(ctx,
		`SELECT command FROM history WHERE command >= ? AND command < ?
		 GROUP BY command ORDER BY MAX(id) DESC LIMIT ?`, lo, hi, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Delete removes entries by id and returns how many were removed.
func (s *Store) Delete(ctx context.Context, ids ...int64) (int64, error) {
	var n int64
	for _, id := range ids {
		res, err := s.db.ExecContext(ctx, `DELETE FROM history WHERE id = ?`, id)
		if err != nil {
			return n, err
		}
		c, _ := res.RowsAffected()
		n += c
	}
	if n > 0 {
		s.reindex()
	}
	return n, nil
}

// DeleteCommand removes every entry whose command is exactly cmd.
func (s *Store) DeleteCommand(ctx context.Context, cmd string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM history WHERE command = ?`, cmd)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if n > 0 {
		s.reindex()
	}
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
func (s *Store) Stats(ctx context.Context, topN int) (Stats, error) {
	var st Stats
	var first sql.NullInt64
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*), COUNT(DISTINCT command), COUNT(DISTINCT session),
		        COALESCE(SUM(exit_code != 0), 0), MIN(started_at) FROM history`).
		Scan(&st.Total, &st.Distinct, &st.Sessions, &st.Failed, &first)
	if err != nil {
		return st, err
	}
	if first.Valid {
		st.First = time.UnixMilli(first.Int64)
	}
	// Count by first word of the command.
	rows, err := s.db.QueryContext(ctx,
		`SELECT CASE WHEN instr(ltrim(command), ' ') > 0
		             THEN substr(ltrim(command), 1, instr(ltrim(command), ' ') - 1)
		             ELSE ltrim(command) END AS prog, COUNT(*) AS n
		 FROM history GROUP BY prog ORDER BY n DESC LIMIT ?`, topN)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var c CommandCount
		if err := rows.Scan(&c.Command, &c.Count); err != nil {
			return st, err
		}
		st.Top = append(st.Top, c)
	}
	return st, rows.Err()
}

// ErrUnknownFormat is returned by Import for an unrecognized history file.
var ErrUnknownFormat = errors.New("unknown history format")

// Get returns the entry with the given id.
func (s *Store) Get(ctx context.Context, id int64) (Entry, bool) {
	var e Entry
	var started, dur int64
	err := s.db.QueryRowContext(ctx,
		`SELECT id, command, cwd, exit_code, started_at, duration_ms, session, hostname FROM history WHERE id = ?`, id).
		Scan(&e.ID, &e.Command, &e.Cwd, &e.ExitCode, &started, &dur, &e.Session, &e.Hostname)
	if err != nil {
		return Entry{}, false
	}
	e.StartedAt = time.UnixMilli(started)
	e.Duration = time.Duration(dur) * time.Millisecond
	return e, true
}
