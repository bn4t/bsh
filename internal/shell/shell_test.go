package shell

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/bn4t/bsh/internal/editor"
	"github.com/bn4t/bsh/internal/history"
)

func newTestShell(t *testing.T) *Shell {
	t.Helper()
	sh, err := New(Options{HistoryPath: "-"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sh.Close)
	return sh
}

var sgr = regexp.MustCompile("\x1b\\[[0-9;]*m")

func TestHighlightPreservesText(t *testing.T) {
	sh := newTestShell(t)
	lines := []string{
		`echo "hello $USER" 'single' $(date +%s) ${HOME}/x # comment`,
		`FOO=bar ls -la | grep -v x && nosuchcommand_zz 2>&1 > out.txt`,
		"if true; then\n  echo yes\nfi",
		`echo "unterminated`,
		`echo $'esc\n' \"quoted\" é漢字`,
		``,
	}
	for _, l := range lines {
		got := sgr.ReplaceAllString(sh.highlight(l), "")
		if got != l {
			t.Errorf("highlight changed text:\n got %q\nwant %q", got, l)
		}
	}
	hl := sh.highlight("ls nosuchcommand_zz; nosuchcommand_zz")
	if !strings.Contains(hl, "\x1b["+hlCommand+"mls") {
		t.Errorf("existing command not green: %q", hl)
	}
	if !strings.Contains(hl, "\x1b["+hlMissing+"mnosuchcommand_zz") {
		t.Errorf("missing command not red: %q", hl)
	}
}

func TestCurrentWord(t *testing.T) {
	cases := []struct {
		line    string
		text    string
		cmdPos  bool
		command string
	}{
		{"ec", "ec", true, ""},
		{"ls -la fo", "fo", false, "ls"},
		{"ls | gr", "gr", true, ""},
		{"FOO=1 gi", "gi", true, ""},
		{"cd 'my di", "my di", false, "cd"},
		{`cat my\ fi`, "my fi", false, "cat"},
		{"echo hi > ou", "ou", false, "echo"},
		{"git ", "", false, "git"},
	}
	for _, c := range cases {
		w := currentWord([]rune(c.line))
		if w.text != c.text || w.cmdPos != c.cmdPos || w.command != c.command {
			t.Errorf("currentWord(%q) = text %q cmdPos %v command %q; want %q %v %q",
				c.line, w.text, w.cmdPos, w.command, c.text, c.cmdPos, c.command)
		}
	}
}

func TestQuoteWord(t *testing.T) {
	if got := quoteWord("my file (1).txt", 0); got != `my\ file\ \(1\).txt` {
		t.Errorf("quoteWord = %q", got)
	}
	if got := quoteWord("it's", '\''); got != `'it'\''s` {
		t.Errorf("quoteWord single = %q", got)
	}
}

func TestCompleteFiles(t *testing.T) {
	sh := newTestShell(t)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "my file.txt"), nil, 0o644)
	os.Mkdir(filepath.Join(dir, "mydir"), 0o755)
	sh.runner.Dir = dir

	c := sh.complete("cat my", 6)
	var vals []string
	for _, cand := range c.Candidates {
		vals = append(vals, cand.Value)
	}
	if strings.Join(vals, ",") != `my\ file.txt,mydir/` {
		t.Errorf("candidates = %q", vals)
	}
	c = sh.complete("cd my", 5)
	if len(c.Candidates) != 1 || c.Candidates[0].Value != "mydir/" {
		t.Errorf("cd candidates = %+v", c.Candidates)
	}
	var _ editor.Completion = c
}

func TestNeedsMore(t *testing.T) {
	sh := newTestShell(t)
	for src, want := range map[string]bool{
		"echo hi":               false,
		`echo "open`:            true,
		"if true; then":         true,
		"for i in 1 2; do":      true,
		"echo a |":              true,
		"echo a \\":             true,
		"f() {":                 true,
		"if true; then :; fi":   false,
		"echo 'it''s'":          false,
		"cat <<EOF\nhello":      true,
		"cat <<EOF\nhello\nEOF": false,
	} {
		if got := sh.needsMore(src); got != want {
			t.Errorf("needsMore(%q) = %v, want %v", src, got, want)
		}
	}
}

func TestPromptEscapes(t *testing.T) {
	sh := newTestShell(t)
	sh.runner.Dir = "/usr/local/bin"
	if got := sh.expandPrompt(`\W \$ `); got != "bin $ " && got != "bin # " {
		t.Errorf(`expandPrompt(\W \$) = %q`, got)
	}
	if got := sh.expandPrompt(`[\w]`); got != "[/usr/local/bin]" {
		t.Errorf(`expandPrompt(\w) = %q`, got)
	}
	if got := sh.expandPrompt(`$((1+2))> `); got != "3> " {
		t.Errorf("expandPrompt arithmetic = %q", got)
	}
	if got := sh.expandPrompt(`"q" $(echo -n " [x]")`); got != `"q"  [x]` {
		t.Errorf("expandPrompt quoting = %q", got)
	}
	sh.lastStatus = 3
	if got := sh.expandPrompt(`$? `); got != "3 " {
		t.Errorf("expandPrompt $? = %q", got)
	}
}

func TestSelectWords(t *testing.T) {
	cmd := `cp "a b.txt" dir/c.tar.gz > out.log`
	for _, tc := range []struct{ des, want string }{
		{"0", "cp"},
		{"^", `"a b.txt"`},
		{"$", "out.log"},
		{"*", `"a b.txt" dir/c.tar.gz > out.log`},
		{"1-2", `"a b.txt" dir/c.tar.gz`},
		{"2*", "dir/c.tar.gz > out.log"},
		{"-1", `cp "a b.txt"`},
	} {
		got, err := selectWords(cmd, tc.des)
		if err != nil || got != tc.want {
			t.Errorf("selectWords(%q) = %q, %v; want %q", tc.des, got, err, tc.want)
		}
	}
	if _, err := selectWords(cmd, "9"); err == nil {
		t.Error("out of range word should fail")
	}
}

func TestExpandEvent(t *testing.T) {
	entries := []history.Entry{
		{ID: 3, Command: "tar xzf dir/pkg.tar.gz"},
		{ID: 2, Command: "git commit -m 'x y'"},
		{ID: 1, Command: "ls -la"},
	}
	prev := func() []history.Entry { return entries }
	for _, tc := range []struct{ in, want string }{
		{"!!", "tar xzf dir/pkg.tar.gz"},
		{"!-2", "git commit -m 'x y'"},
		{"!1", "ls -la"},
		{"!gi", "git commit -m 'x y'"},
		{"!?la?", "ls -la"},
		{"!$", "dir/pkg.tar.gz"},
		{"!$:t", "pkg.tar.gz"},
		{"!$:h", "dir"},
		{"!$:t:r", "pkg.tar"},
		{"!git:$", "'x y'"},
	} {
		got, n, err := expandEvent(tc.in, prev)
		if err != nil || got != tc.want || n != len(tc.in) {
			t.Errorf("expandEvent(%q) = %q, %d, %v; want %q", tc.in, got, n, err, tc.want)
		}
	}
	if _, _, err := expandEvent("!nope", prev); err == nil {
		t.Error("unknown event should fail")
	}
}

func TestEditDistance(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
	}{
		{"gti", "git", 1}, {"sl", "ls", 1}, {"pyhton", "python", 1},
		{"kubectl", "kubectx", 1}, {"abc", "xyz", 3},
	} {
		if got := editDistance(tc.a, tc.b, 3); got != tc.want {
			t.Errorf("editDistance(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestExpandHistoryLeavesShellSyntax(t *testing.T) {
	dir := t.TempDir()
	sh := newTestShell(t)
	h, err := history.Open(filepath.Join(dir, "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	sh.hist = h
	if _, err := sh.hist.Add(context.Background(), history.Entry{Command: "echo previous", Cwd: dir}); err != nil {
		t.Fatal(err)
	}
	if got, _, err := sh.expandHistory("!!; !$"); err != nil || got != "echo previous; previous" {
		t.Fatalf("expandHistory = %q, %v", got, err)
	}
	for _, line := range []string{"kill $!;", "echo ${!prefix*}", "[[ ! -f x ]]", "a != b", "echo 'hi!x'", "x!;y"} {
		if got, changed, err := sh.expandHistory(line); changed || err != nil || got != line {
			t.Errorf("expandHistory(%q) = %q, %v, %v", line, got, changed, err)
		}
	}
}
