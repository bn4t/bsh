package shell

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMorePromptEscapes(t *testing.T) {
	sh := newTestShell(t)
	sh.runner.Dir = "/a/b/c/d"
	for ps, want := range map[string]string{
		`\j`:         "0",
		`\D{%Y}`:     time.Now().Format("2006"),
		`\w`:         "/a/b/c/d",
		`$ `:         "$ ",
		`a\\b`:       `a\b`,
		`\[\e[1m\]x`: "\x1b[1mx",
		`$x$ `:       "$ ",
		`\$x a\\$x`:  "$x a$x",
		`\s \V`:      "bsh " + Version,
	} {
		if got := sh.expandPrompt(ps); got != want {
			t.Errorf("%s expands to %q, want %q", ps, got, want)
		}
	}
	if got := sh.expandPrompt(`\D{}`); len(got) != len("12:34:56") {
		t.Errorf(`\D{} expands to %q`, got)
	}
}

func TestPromptDirTrim(t *testing.T) {
	sh := newTestShell(t)
	sh.RunString("HOME=/home/me")
	for _, tc := range []struct{ trim, dir, want string }{
		{"2", "/a/b/c/d", ".../c/d"},
		{"2", "/home/me/a/b/c", "~/.../b/c"},
		{"2", "/home/me/a/b", "~/a/b"},
		{"2", "/home/me", "~"},
		{"2", "/", "/"},
		{"4", "/a/b/c/d", "/a/b/c/d"},
		{"0", "/a/b/c/d", "/a/b/c/d"},
		{"x", "/a/b/c/d", "/a/b/c/d"},
	} {
		sh.RunString("PROMPT_DIRTRIM=" + tc.trim)
		sh.runner.Dir = tc.dir
		if got := sh.expandPrompt(`\w`); got != tc.want {
			t.Errorf("PROMPT_DIRTRIM=%s in %s: %q, want %q", tc.trim, tc.dir, got, tc.want)
		}
	}
}

// The names of directories must not be able to do anything.
func TestPromptWithOddDirectory(t *testing.T) {
	sh := newTestShell(t)
	dir := filepath.Join(t.TempDir(), "$(echo run)`echo run`$HOME\\\x1b[31m")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	sh.runner.Dir = dir
	want := "$(echo run)`echo run`$HOME\\^[[31m"
	for _, ps := range []string{`\W`, `\W$(:)`} {
		if got := sh.expandPrompt(ps); got != want {
			t.Errorf("%s expands to %q, want %q", ps, got, want)
		}
	}
	if got := sh.defaultPrompt(); strings.Contains(got, "\x1b[31m") && !strings.Contains(got, "^[[31m") {
		t.Errorf("default prompt %q", got)
	}
}

func TestPromptCommand(t *testing.T) {
	sh := newTestShell(t)
	ctx := context.Background()
	sh.RunString(`PROMPT_COMMAND=('a+=$?1' 'a+=$?2; false' 'a+=$?3'); a=`)
	sh.runner.SetLastStatus(7)
	sh.runPromptCommand(ctx)
	if got := sh.getVar("a"); got != "717273" { // each sees the status of the user's command
		t.Errorf("array ran as %q", got)
	}
	sh.RunString(`unset PROMPT_COMMAND; PROMPT_COMMAND='a=one'`)
	sh.runPromptCommand(ctx)
	if got := sh.getVar("a"); got != "one" {
		t.Errorf("string ran as %q", got)
	}
}

func TestNeedsMoreAtTheEnd(t *testing.T) {
	sh := newTestShell(t)
	for src, want := range map[string]bool{
		"if;":                              false, // an error, whatever follows
		"while true; do;":                  false,
		`echo a # b \`:                     false, // a comment can't be continued
		`echo a # b \` + "\n" + `echo b \`: true,
		`echo a#b \`:                       true,
		`echo "a # b \`:                    true,
		`echo a \\`:                        false,
		`echo a \\\`:                       true,
		"cat <<A # c \\\nA":                false,
	} {
		if got := sh.needsMore(src); got != want {
			t.Errorf("needsMore(%q) = %v", src, got)
		}
	}
}

func TestIgnoredEOFs(t *testing.T) {
	for script, want := range map[string]int{
		":":                            0,
		"IGNOREEOF=3":                  3,
		"IGNOREEOF=":                   10,
		"IGNOREEOF=x":                  10,
		"set -o ignoreeof":             10,
		"IGNOREEOF=2; unset IGNOREEOF": 0,
	} {
		sh := newTestShell(t)
		sh.RunString(script)
		if got := sh.ignoredEOFs(); got != want {
			t.Errorf("%s: %d, want %d", script, got, want)
		}
	}
}

func TestGCPercent(t *testing.T) {
	const mb = 1 << 20
	for _, tc := range []struct {
		live uint64
		want int
	}{
		{1 * mb, maxGCPercent}, // the first collections happen at gcSpare
		{4 * mb, maxGCPercent},
		{32 * mb, 200},
		{320 * mb, 110},
		{100_000 * mb, 100}, // Go's default for large heaps
	} {
		for _, percent := range []int{100, 300, maxGCPercent} {
			next := tc.live + tc.live*uint64(percent)/100
			if got := gcPercent(next, percent); got < tc.want-1 || got > tc.want+1 {
				t.Errorf("%d MB in use: %d%%, want %d%%", tc.live/mb, got, tc.want)
			}
		}
	}
	if got := gcPercent(0, 100); got != maxGCPercent {
		t.Errorf("empty heap: %d%%", got)
	}
}

func TestEscapeURL(t *testing.T) {
	if got := escapeURL("/a b/ü%?#~-_.x\n"); got != "/a%20b/%C3%BC%25%3F%23~-_.x%0A" {
		t.Errorf("got %q", got)
	}
}
