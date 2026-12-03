package history

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"strconv"
	"strings"
	"time"
)

// ImportFile imports a bash or zsh history file. format is "bash", "zsh" or
// "" to detect it. Entries without timestamps are spaced one second apart,
// ending a second before the oldest existing entry, so they sort as older.
func (s *Store) ImportFile(ctx context.Context, path, format string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	if format == "" {
		format = detectFormat(data)
	}
	var entries []Entry
	switch format {
	case "zsh":
		entries = parseZsh(data)
	case "bash":
		entries = parseBash(data)
	default:
		return 0, ErrUnknownFormat
	}

	// Give untimestamped entries synthetic times before existing history.
	base := time.Now()
	var minStarted int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MIN(started_at), 0) FROM history`).Scan(&minStarted); err == nil && minStarted > 0 {
		base = time.UnixMilli(minStarted)
	}
	for i := range entries {
		if entries[i].StartedAt.IsZero() {
			entries[i].StartedAt = base.Add(-time.Duration(len(entries)-i) * time.Second)
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck
	stmt, err := tx.PrepareContext(ctx,
		`INSERT INTO history (command, cwd, exit_code, started_at, duration_ms, session, hostname)
		 VALUES (?, '', 0, ?, ?, ?, ?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	session := "import:" + format
	n := 0
	for _, e := range entries {
		if strings.TrimSpace(e.Command) == "" {
			continue
		}
		if _, err := stmt.ExecContext(ctx, e.Command, e.StartedAt.UnixMilli(), e.Duration.Milliseconds(), session, s.hostname); err != nil {
			return n, err
		}
		n++
	}
	return n, tx.Commit()
}

func detectFormat(data []byte) string {
	if bytes.HasPrefix(data, []byte(": ")) || bytes.Contains(data, []byte("\n: ")) {
		return "zsh"
	}
	return "bash"
}

// parseBash reads ~/.bash_history, honoring "#<epoch>" timestamp lines.
func parseBash(data []byte) []Entry {
	var out []Entry
	var ts time.Time
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "#") {
			if n, err := strconv.ParseInt(line[1:], 10, 64); err == nil {
				ts = time.Unix(n, 0)
				continue
			}
		}
		out = append(out, Entry{Command: line, StartedAt: ts})
		ts = time.Time{}
	}
	return out
}

// unmetafy undoes zsh's history encoding of bytes >= 0x83.
func unmetafy(b []byte) []byte {
	const meta = 0x83
	if bytes.IndexByte(b, meta) < 0 {
		return b
	}
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		if b[i] == meta && i+1 < len(b) {
			i++
			out = append(out, b[i]^32)
			continue
		}
		out = append(out, b[i])
	}
	return out
}

// parseZsh reads ~/.zsh_history in plain or EXTENDED_HISTORY format
// (": <start>:<elapsed>;<command>"), joining backslash-continued lines.
func parseZsh(data []byte) []Entry {
	data = unmetafy(data)
	lines := strings.Split(string(data), "\n")
	var out []Entry
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		// Multi-line commands end each continued line with a backslash.
		for strings.HasSuffix(line, "\\") && i+1 < len(lines) {
			i++
			line = line[:len(line)-1] + "\n" + lines[i]
		}
		var e Entry
		if strings.HasPrefix(line, ": ") {
			if semi := strings.IndexByte(line, ';'); semi > 0 {
				meta := strings.SplitN(line[2:semi], ":", 2)
				if n, err := strconv.ParseInt(strings.TrimSpace(meta[0]), 10, 64); err == nil {
					e.StartedAt = time.Unix(n, 0)
				}
				if len(meta) == 2 {
					if d, err := strconv.ParseInt(meta[1], 10, 64); err == nil {
						e.Duration = time.Duration(d) * time.Second
					}
				}
				line = line[semi+1:]
			}
		}
		e.Command = line
		out = append(out, e)
	}
	return out
}
