package shell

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

func completions(sh *Shell, line string) (start int, values []string) {
	c := sh.complete(line, len([]rune(line)))
	for _, cand := range c.Candidates {
		values = append(values, cand.Value)
	}
	return c.Start, values
}

// Whatever a file is called, completing its name makes a word which stands for
// it, within any quotes.
func TestCompleteOddNames(t *testing.T) {
	sh := newTestShell(t)
	names := []string{
		"plain.txt", "with space", "it's", `quo"te`, "do$HOME", "back`tick", `back\slash`,
		"new\nline", "tab\there", "esc\x1b[31m", "star*", "[brackets]", "{a,b}", "semi;colon",
		"~tilde", "#hash", "a=b", "co:lon", "bang!x", "pipe|amp&", "日本 語", "é", "-dash",
	}
	for _, name := range names {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		sh.runner.Dir = dir
		for _, quote := range []string{"", `"`, "'"} {
			first := string([]rune(name)[:1])
			if quote == "" && strings.Contains("~#{[", first) {
				first = `\` + first
			}
			if quote == "'" && first == "'" {
				continue
			}
			for _, typed := range []string{quote, quote + first, "./" + quote, quote + "./" + first} {
				if strings.HasPrefix(typed, quote+`./\`) && quote == "" {
					continue
				}
				line := "cat " + typed
				c := sh.complete(line, len([]rune(line)))
				if len(c.Candidates) != 1 {
					t.Errorf("%q in a directory with %q: %+v", line, name, c.Candidates)
					continue
				}
				// The suffix has the closing quote.
				word := string([]rune(line)[4:c.Start]) + c.Candidates[0].Value + strings.TrimSpace(c.Candidates[0].Suffix)
				file, err := sh.parser.Parse(strings.NewReader("printf %s "+word+" >"+quoteWord(t.TempDir(), 0)+"/out"), "")
				if err != nil {
					t.Errorf("%q completes to %q", line, word)
					continue
				}
				_ = sh.runner.Run(context.Background(), file)
				redir := file.Stmts[0].Redirs[0].Word.Lit()
				got, _ := os.ReadFile(strings.ReplaceAll(redir, `\`, ""))
				if filepath.Clean(string(got)) != name {
					t.Errorf("%q completes to %s, which is %q", line, word, got)
				}
			}
		}
	}
}

func TestCompleteWithinWords(t *testing.T) {
	sh := newTestShell(t)
	home := t.TempDir()
	dir := filepath.Join(home, "work")
	os.MkdirAll(filepath.Join(dir, "sub", "inner"), 0o755)
	os.WriteFile(filepath.Join(dir, "file.txt"), nil, 0o644)
	sh.RunString(fmt.Sprintf("HOME=%q WORKDIR=%q", home, dir))
	sh.runner.Dir = dir
	for _, tc := range []struct {
		line  string
		start int
		want  string
	}{
		{"dd if=fi", 6, "file.txt"},
		{"PATH=/bin:su", 10, "sub/"},
		{"x=fi", 2, "file.txt"},
		{"ls $WORKDIR/fi", 3, "$WORKDIR/file.txt"},
		{"ls ${WORKDIR}/fi", 3, "${WORKDIR}/file.txt"},
		{`ls "$WORKDIR/fi`, 3, `"$WORKDIR/file.txt`},
		{"ls ~/wor", 3, "~/work/"},
		{"echo $WORKD", 5, "$WORKDIR"},
		{`echo "in $WORKD`, 9, "$WORKDIR"},
		{"echo ${WORKD", 5, "${WORKDIR}"},
		{"su", 0, "sub/"}, // no such command starts like the directory
		{"cd sub/i", 3, "sub/inner/"},
	} {
		start, values := completions(sh, tc.line)
		if tc.line == "su" && len(values) > 1 {
			continue // there are such commands
		}
		if start != tc.start || !slices.Contains(values, tc.want) {
			t.Errorf("%q: %q from %d, want %q from %d", tc.line, values, start, tc.want, tc.start)
		}
	}
	for _, line := range []string{"ls $(pwd)/fi", "ls `pwd`/fi", `echo '$WORKD`, `echo \$WORKD`} {
		if _, values := completions(sh, line); len(values) != 0 {
			t.Errorf("%q: %q", line, values)
		}
	}
}

// What changes in a directory shows at once, though it isn't read for each key.
func TestDirCache(t *testing.T) {
	dir := t.TempDir()
	touch := func(name string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), nil, mode); err != nil {
			t.Fatal(err)
		}
	}
	touch("b", 0o644)
	touch("aa", 0o644)
	var c dirCache
	names := func() (out []string) {
		for _, e := range c.list(dir) {
			out = append(out, e.name)
		}
		return out
	}
	if got := names(); !slices.Equal(got, []string{"aa", "b"}) {
		t.Fatalf("got %q", got)
	}
	touch("ab", 0o644)
	if got := names(); !slices.Equal(got, []string{"aa", "ab", "b"}) {
		t.Errorf("after adding a file: %q", got)
	}
	time.Sleep(30 * time.Millisecond)
	names()
	os.Remove(filepath.Join(dir, "b"))
	if got := names(); !slices.Equal(got, []string{"aa", "ab"}) {
		t.Errorf("after removing one: %q", got)
	}
	if got := withPrefix(c.list(dir), "a"); len(got) != 2 {
		t.Errorf("with prefix a: %v", got)
	}
	if got := withPrefix(c.list(dir), "ab"); len(got) != 1 || got[0].name != "ab" {
		t.Errorf("with prefix ab: %v", got)
	}
	if got := withPrefix(c.list(dir), "b"); len(got) != 0 {
		t.Errorf("with prefix b: %v", got)
	}
	if got := c.list(filepath.Join(dir, "missing")); got != nil {
		t.Errorf("missing directory has %v", got)
	}
}

func TestCommandCache(t *testing.T) {
	one, two := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(one, "tool-a"), nil, 0o755)
	os.WriteFile(filepath.Join(one, "tool-data"), nil, 0o644)
	os.WriteFile(filepath.Join(two, "tool-b"), nil, 0o755)
	os.Mkdir(filepath.Join(two, "tool-dir"), 0o755)
	os.Symlink(filepath.Join(one, "tool-a"), filepath.Join(two, "tool-link"))
	path := one + ":" + two
	c := &commandCache{}
	for name, want := range map[string]bool{
		"tool-a": true, "tool-b": true, "tool-link": true, "tool-data": false, "tool-dir": false, "tool": false,
	} {
		if got := c.has(path, name); got != want {
			t.Errorf("has(%q) = %v", name, got)
		}
	}
	if c.has(two, "tool-a") {
		t.Error("PATH changed, but the command is still found")
	}
	var got []string
	c.find(path, "tool", nil, func(name string) { got = append(got, name) })
	if want := []string{"tool-a", "tool-b", "tool-link"}; !slices.Equal(got, want) {
		t.Errorf("find gives %q, want %q", got, want)
	}
}
