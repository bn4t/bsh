package history

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func openTemp(t testing.TB) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func add(t testing.TB, s *Store, cmd, cwd string, code int) {
	t.Helper()
	if _, err := s.Add(context.Background(), Entry{Command: cmd, Cwd: cwd, ExitCode: code}); err != nil {
		t.Fatal(err)
	}
}

func commands(es []Entry) []string {
	var out []string
	for _, e := range es {
		out = append(out, e.Command)
	}
	return out
}

func TestSearch(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	add(t, s, "git status", "/a", 0)
	add(t, s, "git commit -m 'wip'", "/a", 1)
	add(t, s, "ls 50%_off", "/b", 0)
	add(t, s, "git status", "/b", 0)

	got, err := s.Search(ctx, Query{Text: "git", Dedupe: true})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"git status", "git commit -m 'wip'"}; fmt.Sprint(commands(got)) != fmt.Sprint(want) {
		t.Errorf("dedupe search = %q, want %q", commands(got), want)
	}

	got, _ = s.Search(ctx, Query{Text: "git", Scope: ScopeCwd, Cwd: "/a"})
	if len(got) != 2 {
		t.Errorf("cwd search returned %d entries, want 2", len(got))
	}

	got, _ = s.Search(ctx, Query{Status: -1})
	if len(got) != 1 || got[0].ExitCode != 1 {
		t.Errorf("failed-only search = %+v", got)
	}

	// LIKE wildcards in the query are literal.
	got, _ = s.Search(ctx, Query{Text: "50%_"})
	if len(got) != 1 {
		t.Errorf("wildcard search returned %d entries, want 1", len(got))
	}
	got, _ = s.Search(ctx, Query{Text: "%"})
	if len(got) != 1 {
		t.Errorf("%% search returned %d entries, want 1", len(got))
	}

	// All terms must match, in any order.
	got, _ = s.Search(ctx, Query{Text: "wip commit"})
	if len(got) != 1 {
		t.Errorf("multi-term search returned %d entries, want 1", len(got))
	}
}

func TestSuggestAndPrefix(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	add(t, s, "make test", "/proj", 0)
	add(t, s, "make build", "/other", 0)
	add(t, s, "make broken", "/proj", 2)

	// Prefers the current directory, then success, then recency.
	if got, _ := s.Suggest(ctx, "make", "/proj"); got != "make test" {
		t.Errorf("Suggest in /proj = %q, want %q", got, "make test")
	}
	if got, _ := s.Suggest(ctx, "make b", "/elsewhere"); got != "make build" {
		t.Errorf("Suggest elsewhere = %q, want %q", got, "make build")
	}
	if _, ok := s.Suggest(ctx, "make test", "/proj"); ok {
		t.Error("Suggest should not suggest the prefix itself")
	}

	got, err := s.PrefixMatches(ctx, "make", 10)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"make broken", "make build", "make test"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("PrefixMatches = %q, want %q", got, want)
	}

	// Non-ASCII prefixes use the byte range correctly.
	add(t, s, "echo grüße", "/", 0)
	if got, _ := s.Suggest(ctx, "echo grü", "/"); got != "echo grüße" {
		t.Errorf("unicode Suggest = %q", got)
	}
}

func TestImport(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	dir := t.TempDir()

	zsh := ": 1700000000:3;git push\n: 1700000100:0;echo one \\\ntwo\nplain line\n"
	zp := filepath.Join(dir, "zsh_history")
	os.WriteFile(zp, []byte(zsh), 0o600)
	n, err := s.ImportFile(ctx, zp, "")
	if err != nil || n != 3 {
		t.Fatalf("zsh import = %d, %v", n, err)
	}

	bash := "#1700000200\nls -la\ncd /tmp\n"
	bp := filepath.Join(dir, "bash_history")
	os.WriteFile(bp, []byte(bash), 0o600)
	if n, err := s.ImportFile(ctx, bp, "bash"); err != nil || n != 2 {
		t.Fatalf("bash import = %d, %v", n, err)
	}

	got, _ := s.Search(ctx, Query{Text: "two"})
	if len(got) != 1 || got[0].Command != "echo one \ntwo" {
		t.Errorf("multi-line zsh entry = %q", commands(got))
	}
	got, _ = s.Search(ctx, Query{Text: "git push"})
	if len(got) != 1 || got[0].Duration != 3*time.Second || got[0].StartedAt.Unix() != 1700000000 {
		t.Errorf("zsh metadata = %+v", got)
	}
}

// fill adds 200,000 entries with the given number of distinct commands.
func fill(t testing.TB, s *Store, distinct int) {
	t.Helper()
	entries := make([]Entry, 200_000)
	for i := range entries {
		entries[i] = Entry{
			Command:   fmt.Sprintf("git commit -m 'change %d'", i%distinct),
			Cwd:       fmt.Sprintf("/dir/%d", i%50),
			StartedAt: time.UnixMilli(int64(i)),
		}
	}
	if err := s.addAll(entries); err != nil {
		t.Fatal(err)
	}
}

func BenchmarkQuery(b *testing.B) {
	s := openTemp(b)
	ctx := context.Background()
	fill(b, s, 200_000)
	b.Run("suggest", func(b *testing.B) {
		for b.Loop() {
			s.Suggest(ctx, "git commit -m 'change 1234", "/dir/3")
		}
	})
	b.Run("suggest-short-prefix", func(b *testing.B) {
		for b.Loop() {
			s.Suggest(ctx, "g", "/dir/3")
		}
	})
	b.Run("suggest-miss", func(b *testing.B) {
		for b.Loop() {
			s.Suggest(ctx, "zzz", "/dir/3")
		}
	})
	for _, text := range []string{"change 99", "change", "Change 199999", "nowhere"} {
		b.Run("search/"+strings.ReplaceAll(text, " ", "-"), func(b *testing.B) {
			for b.Loop() {
				s.Search(ctx, Query{Text: text, Dedupe: true, Limit: 50})
			}
		})
	}
	b.Run("add", func(b *testing.B) {
		for b.Loop() {
			s.Add(ctx, Entry{Command: "git status", Cwd: "/dir/3"})
		}
	})
}

func TestSuggestAcrossSessions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "h.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	add := func(cmd, cwd string, code int) {
		t.Helper()
		if _, err := s.Add(ctx, Entry{Command: cmd, Cwd: cwd, ExitCode: code}); err != nil {
			t.Fatal(err)
		}
	}
	add("git status", "/a", 0)
	add("git stash", "/b", 0)
	add("git stash pop", "/b", 1)
	s.Preload()
	add("git switch main", "/c", 0) // added after loading
	for _, tc := range []struct{ prefix, cwd, want string }{
		{"git s", "/a", "git status"},      // ran here
		{"git s", "/b", "git stash"},       // ran here and succeeded
		{"git s", "/z", "git switch main"}, // newest successful
		{"git stash", "/b", "git stash pop"},
	} {
		if got, _ := s.Suggest(ctx, tc.prefix, tc.cwd); got != tc.want {
			t.Errorf("Suggest(%q, %q) = %q, want %q", tc.prefix, tc.cwd, got, tc.want)
		}
	}
	if _, ok := s.Suggest(ctx, "nope", "/a"); ok {
		t.Error("suggested for an unknown prefix")
	}
	got, _ := s.PrefixMatches(ctx, "git st", 10)
	if want := []string{"git stash pop", "git stash", "git status"}; !slices.Equal(got, want) {
		t.Errorf("PrefixMatches = %q, want %q", got, want)
	}

	// Rows written by another session show up after Refresh.
	other, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	other.Add(ctx, Entry{Command: "git stage -p", Cwd: "/a"})
	s.Refresh()
	if got, _ := s.Suggest(ctx, "git stag", "/a"); got != "git stage -p" {
		t.Errorf("after Refresh: %q", got)
	}

	// Deleted commands stop being suggested.
	s.DeleteCommand(ctx, "git stage -p")
	if got, _ := s.Suggest(ctx, "git stag", "/a"); got != "" {
		t.Errorf("after delete: %q", got)
	}
}

func BenchmarkLoad(b *testing.B) {
	s := openTemp(b)
	fill(b, s, 50_000)
	b.ReportAllocs()
	for b.Loop() {
		s, err := Open(s.Path())
		if err != nil {
			b.Fatal(err)
		}
		s.Preload()
		s.Suggest(context.Background(), "g", "")
		s.Close()
	}
}
