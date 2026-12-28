package history

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func previous(s *Store) []string {
	var out []string
	s.Previous(func(e Entry) bool {
		out = append(out, e.Command)
		return true
	})
	return out
}

// A history which can't be stored has what the file has, and works as usual.
func TestInMemory(t *testing.T) {
	ctx := context.Background()
	stored := openTemp(t)
	add(t, stored, "old", "/", 0)
	before, _ := os.ReadFile(stored.Path())

	s := InMemory(stored.Path())
	defer s.Close()
	add(t, s, "new", "/", 0)
	if got := commands(all(t, s)); !slices.Equal(got, []string{"new", "old"}) {
		t.Errorf("entries %q", got)
	}
	if cmd, ok := s.Last(ctx); cmd != "new" || !ok {
		t.Errorf("last is %q", cmd)
	}
	if s.Path() != "" {
		t.Errorf("path is %q", s.Path())
	}
	if n, err := s.DeleteCommand(ctx, "old"); n != 1 || err != nil {
		t.Errorf("deleted %d, %v", n, err)
	}
	if got := commands(all(t, s)); !slices.Equal(got, []string{"new"}) {
		t.Errorf("entries after deleting: %q", got)
	}
	if after, _ := os.ReadFile(stored.Path()); string(after) != string(before) {
		t.Error("the file was changed")
	}

	garbage := filepath.Join(t.TempDir(), "garbage")
	os.WriteFile(garbage, []byte("not a history"), 0o600)
	for _, path := range []string{"", garbage, t.TempDir(), filepath.Join(garbage, "x")} {
		s := InMemory(path)
		add(t, s, "a", "/", 0)
		if got := commands(all(t, s)); !slices.Equal(got, []string{"a"}) {
			t.Errorf("InMemory(%q) has %q", path, got)
		}
		s.Close()
	}
}

// Like in bash, what others run meanwhile isn't part of a session's history.
func TestPreviousAndLast(t *testing.T) {
	ctx := context.Background()
	first := openTemp(t)
	add(t, first, "before", "/", 0)
	own := reopen(t, first.Path())
	if got := previous(own); !slices.Equal(got, []string{"before"}) {
		t.Fatalf("at the start: %q", got)
	}
	if cmd, ok := own.Last(ctx); ok {
		t.Errorf("last of a new session is %q", cmd)
	}
	add(t, own, "mine", "/", 0)
	add(t, first, "other", "/", 0)
	add(t, own, "mine too", "/", 0)
	all(t, own) // reads what the other one added
	if got := previous(own); !slices.Equal(got, []string{"mine too", "mine", "before"}) {
		t.Errorf("previous: %q", got)
	}
	if cmd, _ := own.Last(ctx); cmd != "mine too" {
		t.Errorf("last is %q", cmd)
	}
	id := own.NextID()
	if got, _ := own.Add(ctx, Entry{Command: "x"}); got != id {
		t.Errorf("entry got id %d instead of %d", got, id)
	}
}

// The file is read in parts, which entries are split across.
func TestReadInParts(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)
	var want []string
	for i := range 15 {
		size := 100_000 + i*777
		if i == 7 {
			size = readSize*2 + 5
		}
		cmd := fmt.Sprintf("%d %s", i, strings.Repeat("x", size))
		if _, err := s.Add(ctx, Entry{Command: cmd}); err != nil {
			t.Fatal(err)
		}
		want = append([]string{cmd}, want...)
	}
	if got := commands(all(t, reopen(t, s.Path()))); !slices.Equal(got, want) {
		t.Fatalf("read %d entries which differ from the %d written", len(got), len(want))
	}

	// Damage, wherever it is, only loses the entry it is in.
	data, _ := os.ReadFile(s.Path())
	for _, at := range []int{readSize - 3, readSize, readSize + 1, 2*readSize + 70_000, len(data) - 1000} {
		damaged := slices.Clone(data)
		damaged[at] ^= 0x55
		path := filepath.Join(t.TempDir(), "h.log")
		os.WriteFile(path, damaged, 0o600)
		got := commands(all(t, reopen(t, path)))
		if len(got) != len(want)-1 {
			t.Errorf("damaged at %d: %d entries left of %d", at, len(got), len(want))
		}
	}
	// So does a length which says that a frame is larger than the rest.
	frame := headerSize
	for range 10 {
		frame += frameLen(data[frame:])
	}
	damaged := slices.Clone(data)
	damaged[frame+3] = 0xff
	path := filepath.Join(t.TempDir(), "h.log")
	os.WriteFile(path, damaged, 0o600)
	if got := commands(all(t, reopen(t, path))); len(got) != len(want)-1 {
		t.Errorf("damaged length: %d entries left of %d", len(got), len(want))
	}
}

// A long list of matches is found in another way than a short one.
func TestManyPrefixMatches(t *testing.T) {
	s := openTemp(t)
	var want []string // newest first
	for i := range 300 {
		add(t, s, fmt.Sprintf("git %d", i%150), "/", 0)
		add(t, s, fmt.Sprintf("ls %d", i%150), "/", 0)
	}
	for i := 149; i >= 0; i-- {
		want = append(want, fmt.Sprintf("git %d", i))
	}
	for _, limit := range []int{1, 10, 149, 150, 1000} {
		if got, _ := s.PrefixMatches(context.Background(), "git ", limit); !slices.Equal(got, want[:min(limit, len(want))]) {
			t.Errorf("limit %d: %q", limit, got)
		}
	}
	if got, _ := s.PrefixMatches(context.Background(), "git 14", 100); !slices.Equal(got, append(want[:10:10], "git 14")) {
		t.Errorf("few matches: %q", got)
	}
}

// Files which aren't regular ones, like a pipe, are no history. Opening
// one must not block.
func TestIrregularHistory(t *testing.T) {
	if s, err := Open(t.TempDir()); err == nil {
		s.Close()
		t.Error("opened a directory")
	}
	if s, err := Open(os.DevNull); err == nil {
		s.Close()
		t.Error("opened the null device")
	}
}
