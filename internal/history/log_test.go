package history

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func reopen(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func all(t *testing.T, s *Store) []Entry {
	t.Helper()
	es, err := s.Search(context.Background(), Query{Limit: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	return es
}

func TestPersistence(t *testing.T) {
	s := openTemp(t)
	want := Entry{
		Command: "printf 'a\x00b\xff\n'\tgrüße", Cwd: "/with\nnewline", ExitCode: -3,
		StartedAt: time.UnixMilli(1700000000123), Duration: 1234 * time.Millisecond,
		Session: "abc", Hostname: "host",
	}
	id, err := s.Add(context.Background(), want)
	if err != nil {
		t.Fatal(err)
	}
	want.ID = id
	for _, s := range []*Store{s, reopen(t, s.Path())} {
		if got, ok := s.Get(context.Background(), id); !ok || got != want {
			t.Errorf("got %+v, want %+v", got, want)
		}
	}
	if info, _ := os.Stat(s.Path()); info.Mode().Perm() != 0o600 {
		t.Errorf("mode is %v", info.Mode())
	}
}

// Cutting the file anywhere, as when a shell is killed while it writes, loses
// at most the entry being written, and new ones can be added.
func TestTornWrite(t *testing.T) {
	s := openTemp(t)
	add(t, s, "one", "/", 0)
	add(t, s, "two", "/", 0)
	before, _ := os.ReadFile(s.Path())
	add(t, s, "three", "/", 0)
	data, _ := os.ReadFile(s.Path())
	for n := len(before); n < len(data); n++ {
		for _, tail := range []string{"", "\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"} {
			path := filepath.Join(t.TempDir(), "h.log")
			os.WriteFile(path, append(slices.Clone(data[:n]), tail...), 0o600)
			s := reopen(t, path)
			if got := commands(all(t, s)); !slices.Equal(got, []string{"two", "one"}) {
				t.Fatalf("cut at %d: %q", n, got)
			}
			add(t, s, "four", "/", 0)
			for _, s := range []*Store{s, reopen(t, path)} {
				if got := commands(all(t, s)); !slices.Equal(got, []string{"four", "two", "one"}) {
					t.Fatalf("added after a cut at %d: %q", n, got)
				}
			}
		}
	}
}

// Damage in the middle of the file only loses the entries it is in.
func TestCorruption(t *testing.T) {
	s := openTemp(t)
	for i := range 5 {
		add(t, s, fmt.Sprint("command ", i), "/", 0)
	}
	data, _ := os.ReadFile(s.Path())
	at := bytes.Index(data, []byte("command 2"))
	for i := range len("command 2") + 40 {
		damaged := slices.Clone(data)
		damaged[at+len("command 2")-1-i] ^= 0x55
		path := filepath.Join(t.TempDir(), "h.log")
		os.WriteFile(path, damaged, 0o600)
		s := reopen(t, path)
		got := commands(all(t, s))
		if len(got) < 3 || got[0] != "command 4" || got[len(got)-1] != "command 0" {
			t.Fatalf("damaged at -%d: %q", i, got)
		}
		add(t, s, "new", "/", 0)
		if got2 := commands(all(t, reopen(t, path))); !slices.Equal(got2[1:], got) || got2[0] != "new" {
			t.Fatalf("damaged at -%d, then added: %q", i, got2)
		}
	}
}

func TestNotAHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bash_history")
	os.WriteFile(path, []byte("ls\ncd\n"), 0o600)
	if _, err := Open(path); !errors.Is(err, errNotLog) {
		t.Errorf("opening another file: %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "ls\ncd\n" {
		t.Errorf("the file was changed: %q", data)
	}
}

func TestDelete(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)
	other := reopen(t, s.Path())
	add(t, s, "keep", "/", 0)
	add(t, s, "secret hunter2", "/", 0)
	add(t, other, "keep", "/b", 1)
	add(t, other, "secret hunter2", "/", 0)
	if n, err := s.DeleteCommand(ctx, "secret hunter2"); n != 2 || err != nil {
		t.Fatalf("deleted %d, %v", n, err)
	}
	if data, _ := os.ReadFile(s.Path()); bytes.Contains(data, []byte("hunter2")) {
		t.Error("the file still has the deleted command")
	}
	if left, _ := filepath.Glob(s.Path() + ".tmp*"); left != nil {
		t.Errorf("left behind %q", left)
	}
	// Other shells notice, and ids aren't used again.
	id, err := other.Add(ctx, Entry{Command: "later"})
	if err != nil || id != 5 {
		t.Errorf("added with id %d, %v", id, err)
	}
	for _, s := range []*Store{s, other, reopen(t, s.Path())} {
		if got := commands(all(t, s)); !slices.Equal(got, []string{"later", "keep", "keep"}) {
			t.Errorf("after deleting: %q", got)
		}
		if got, ok := s.Suggest(ctx, "secret", "/"); ok {
			t.Errorf("suggested %q", got)
		}
	}
	if n, _ := s.Delete(ctx, 3, 99); n != 1 {
		t.Errorf("deleted %d by id, want 1", n)
	}
	// What is known about a command is as if the deleted entry never was.
	if got, _ := s.Suggest(ctx, "kee", "/b"); got != "keep" {
		t.Errorf("suggested %q", got)
	}
	if n, _ := s.Delete(ctx); n != 0 {
		t.Errorf("deleted %d of nothing", n)
	}
}

// Several processes, each with several stores, add and delete at once.
func TestConcurrentWriters(t *testing.T) {
	const procs, stores, adds = 4, 3, 60
	ctx := context.Background()
	write := func(path, name string) error {
		var wg sync.WaitGroup
		errs := make([]error, stores)
		for i := range stores {
			wg.Go(func() {
				s, err := Open(path)
				if err != nil {
					errs[i] = err
					return
				}
				defer s.Close()
				for j := range adds {
					if _, err := s.Add(ctx, Entry{Command: fmt.Sprintf("%s-%d-%d", name, i, j)}); err != nil {
						errs[i] = err
						return
					}
					if j%20 == 10 {
						id, err := s.Add(ctx, Entry{Command: "deleted"})
						if err == nil {
							_, err = s.Delete(ctx, id)
						}
						if err != nil {
							errs[i] = err
							return
						}
					}
				}
			})
		}
		wg.Wait()
		return errors.Join(errs...)
	}
	if path := os.Getenv("BSH_TEST_HISTORY"); path != "" {
		if err := write(path, os.Getenv("BSH_TEST_NAME")); err != nil {
			t.Fatal(err)
		}
		return
	}
	path := filepath.Join(t.TempDir(), "h.log")
	var wg sync.WaitGroup
	for p := range procs {
		wg.Go(func() {
			cmd := exec.Command(os.Args[0], "-test.run=^TestConcurrentWriters$")
			cmd.Env = append(os.Environ(), "BSH_TEST_HISTORY="+path, fmt.Sprint("BSH_TEST_NAME=p", p))
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("%v: %s", err, out)
			}
		})
	}
	wg.Wait()
	es := all(t, reopen(t, path))
	seen := map[string]bool{}
	for i, e := range es {
		seen[e.Command] = true
		if i > 0 && e.ID >= es[i-1].ID {
			t.Fatalf("ids out of order: %d after %d", e.ID, es[i-1].ID)
		}
	}
	if len(es) != procs*stores*adds || len(seen) != len(es) || seen["deleted"] {
		t.Errorf("%d entries with %d distinct commands, want %d", len(es), len(seen), procs*stores*adds)
	}
}

func copyLegacy(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "history.db")
	for _, suffix := range []string{"", "-wal"} {
		data, err := os.ReadFile("testdata/legacy.db" + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+suffix, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// testdata/legacy.db has small pages so that rows are spread over many, and
// its last three changes are only in the write-ahead log.
func TestImportSQLite(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"history.log", "history.db"} {
		dir := t.TempDir()
		legacy := copyLegacy(t, dir)
		before, _ := os.ReadFile(legacy)
		s := reopen(t, filepath.Join(dir, name))
		if s.ImportErr != nil {
			t.Fatal(s.ImportErr)
		}
		if want := filepath.Join(dir, "history.log"); filepath.Base(s.Path()) != filepath.Base(want) {
			t.Errorf("path is %s, want %s", s.Path(), want)
		}
		es := all(t, s)
		if len(es) != 198 {
			t.Fatalf("imported %d entries, want 198", len(es))
		}
		if e := es[0]; e.ID != 202 || e.Command != "echo grüße\ntwo" || e.Cwd != "/ü" || e.ExitCode != 127 || e.StartedAt.UnixMilli() != 1800000000000 {
			t.Errorf("last entry: %+v", e)
		}
		if e := es[1]; e.Command != "long "+strings.Repeat("xyz", 1500) || e.ExitCode != -1 || e.StartedAt.UnixMilli() != -5 {
			t.Errorf("long entry: %+v", e)
		}
		if e, _ := s.Get(ctx, 1); e.Command != "changed 1" {
			t.Errorf("first entry: %+v", e)
		}
		want := Entry{100, "echo 100", "/dir/2", 1, time.UnixMilli(1700000100000), 3700 * time.Millisecond, "s0", "host"}
		if e, _ := s.Get(ctx, 100); e != want {
			t.Errorf("got %+v, want %+v", e, want)
		}
		if _, ok := s.Get(ctx, 6); ok {
			t.Error("imported a deleted entry")
		}

		// It happens only once, and what's deleted later doesn't come back.
		add(t, s, "new", "/", 0)
		s.DeleteCommand(ctx, "echo 100")
		os.Chtimes(legacy, time.Now(), time.Now()) // looks changed
		for range 2 {
			if es := all(t, reopen(t, filepath.Join(dir, name))); len(es) != 198 || es[0].Command != "new" || es[0].ID != 203 {
				t.Errorf("opened again: %d entries, the last is %+v", len(es), es[0])
			}
		}
		if after, _ := os.ReadFile(legacy); !bytes.Equal(before, after) {
			t.Error("the database was changed")
		}
	}
}

// A shell of an older version may still add rows after the first import.
func TestImportSQLiteLater(t *testing.T) {
	dir := t.TempDir()
	legacy := copyLegacy(t, dir)
	os.Rename(legacy+"-wal", legacy+"-later")
	s := reopen(t, filepath.Join(dir, "history.log"))
	add(t, s, "new", "/", 0)
	if es := all(t, s); len(es) != 197 || es[0].ID != 200 || es[1].ID != 199 {
		t.Fatalf("%d entries, the last are %+v", len(es), es[:2])
	}
	os.Rename(legacy+"-later", legacy+"-wal")
	for range 2 {
		es := all(t, reopen(t, filepath.Join(dir, "history.log")))
		if len(es) != 199 || es[0].Command != "echo grüße\ntwo" || es[0].ID != 202 || es[2].Command != "new" {
			t.Errorf("%d entries, the last is %+v", len(es), es[0])
		}
	}
}

// A malformed database is reported, and doesn't get in the way.
func TestImportMalformedSQLite(t *testing.T) {
	good, _ := os.ReadFile("testdata/legacy.db")
	for i := range 400 {
		dir := t.TempDir()
		legacy := copyLegacy(t, dir)
		bad := slices.Clone(good)
		for j := range 40 {
			bad[16+(i*7919+j*104729)%(len(bad)-16)] ^= byte(1 + i*31 + j)
		}
		os.WriteFile(legacy, bad[:len(bad)-i*len(bad)/500], 0o600)
		s := reopen(t, filepath.Join(dir, "history.log"))
		add(t, s, "new", "/", 0)
		if es := all(t, s); es[0].Command != "new" {
			t.Fatalf("last entry: %+v", es[0])
		}
	}
}
