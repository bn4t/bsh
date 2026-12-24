package shell

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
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
	// Not the machine's completion scripts.
	sh.RunString("BSH_COMPLETION_LOADER=0")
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
	sh.runner.SetOption("histexpand", true) // as in interactive shells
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

func TestFc(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir) // for the file being edited, and sed's backup of it
	sh := newTestShell(t)
	h, err := history.Open(filepath.Join(dir, "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	sh.hist = h
	for _, cmd := range []string{"echo one", "echo two", "ls"} {
		if _, err := h.Add(context.Background(), history.Entry{Command: cmd, Cwd: dir}); err != nil {
			t.Fatal(err)
		}
	}
	sh.runner.Dir = dir
	tests := []struct{ src, out, stderr string }{
		{"fc -l", "1\t echo one\n2\t echo two\n3\t ls\n", ""},
		{"fc -ln 1 -2", "\t echo one\n\t echo two\n", ""},
		{"fc -lr ec", "3\t ls\n2\t echo two\n", ""},
		{"fc -l 3 2", "3\t ls\n2\t echo two\n", ""},
		{"fc -s two=2 echo", "2\n", "echo 2\n"},
		// GNU and BSD sed only agree on -i with a suffix.
		{"fc -e 'sed -i.bak s/one/1/' 1", "1\n", "echo 1\n"},
		{"fc -s nosuch", "", "bsh: line 1: fc: no command found\n"},
	}
	for _, tc := range tests {
		sh.fcRan = ""
		sh.RunString(tc.src + " >out 2>err")
		out, _ := os.ReadFile(filepath.Join(dir, "out"))
		stderr, _ := os.ReadFile(filepath.Join(dir, "err"))
		if string(out) != tc.out || string(stderr) != tc.stderr {
			t.Errorf("%s: got %q, %q; want %q, %q", tc.src, out, stderr, tc.out, tc.stderr)
		}
	}
	if sh.fcRan != "" {
		t.Errorf("failed fc -s recorded %q", sh.fcRan)
	}
}

func TestCompleteArgs(t *testing.T) {
	sh := newTestShell(t)
	dir := t.TempDir()
	sh.runner.Dir = dir
	mk := "build: main.go\n\tgo build\nbuild-all:\n\t:\nVAR := x\n.PHONY: build\ntest:\n"
	if err := os.WriteFile(filepath.Join(dir, "Makefile"), []byte(mk), 0o644); err != nil {
		t.Fatal(err)
	}
	values := func(line string) []string {
		var out []string
		for _, c := range sh.complete(line, len([]rune(line))).Candidates {
			out = append(out, c.Value)
		}
		return out
	}
	if got := values("make bu"); !slices.Equal(got, []string{"build", "build-all"}) {
		t.Errorf("make targets = %q", got)
	}
	if got := values("git sta"); !slices.Equal(got, []string{"stash", "status"}) {
		t.Errorf("git subcommands = %q", got)
	}
	if got := values("git stash p"); !slices.Equal(got, []string{"pop", "push"}) {
		t.Errorf("git stash = %q", got)
	}
	if got := values("sudo mak"); !slices.Contains(got, "make") {
		t.Errorf("sudo command completion = %q", got)
	}
	if got := values("export HOM"); !slices.Contains(got, "HOME") {
		t.Errorf("export completion = %q", got)
	}
	if _, err := exec.LookPath("git"); err == nil {
		run := func(args ...string) {
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		run("init", "-q", "-b", "main")
		run("commit", "-q", "--allow-empty", "-m", "x")
		run("branch", "feature/x")
		if got := values("git switch fe"); !slices.Equal(got, []string{"feature/x"}) {
			t.Errorf("git branches = %q", got)
		}
	}
}

func TestCompleteSpecs(t *testing.T) {
	sh := newTestShell(t)
	status := sh.RunString(`
_deploy() {
	local cur=${COMP_WORDS[COMP_CWORD]}
	if [[ $COMP_CWORD == 1 ]]; then
		COMPREPLY=($(compgen -W "staging production" -- "$cur"))
	else
		COMPREPLY=("$3-arg" "${COMP_WORDS[0]}")
	fi
}
complete -F _deploy deploy
complete -W "start stop status" -o nospace svc
false`)
	if status != 1 {
		t.Fatalf("status = %d", status)
	}
	values := func(line string) []string {
		var out []string
		for _, c := range sh.complete(line, len([]rune(line))).Candidates {
			out = append(out, c.Value+c.Suffix)
		}
		return out
	}
	if got := values("deploy st"); !slices.Equal(got, []string{"staging "}) {
		t.Errorf("-F completion = %q", got)
	}
	if got := values("deploy staging x"); !slices.Equal(got, []string{"deploy ", "staging-arg "}) {
		t.Errorf("-F completion args = %q", got)
	}
	if got := values("svc st"); !slices.Equal(got, []string{"start", "status", "stop"}) {
		t.Errorf("-W completion = %q", got)
	}
	if sh.runner.Vars["COMP_WORDS"].IsSet() {
		t.Error("COMP_WORDS left set")
	}
	if status := sh.RunString(`[[ $? == 1 ]]`); status != 0 {
		t.Error("completion changed $?")
	}
}

func TestCompletionLoader(t *testing.T) {
	data := t.TempDir()
	dir := filepath.Join(data, "bash-completion", "completions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Written for bash-completion, whose helpers bsh provides.
	script := `
_bshtestcmd() {
	local cur prev words cword split
	_init_completion -s || return
	case $prev in
	--level) COMPREPLY=($(compgen -W "low high" -- "$cur")); return ;;
	esac
	COMPREPLY=($(compgen -W "alpha beta --level" -- "$cur"))
}
complete -F _bshtestcmd bshtestcmd
`
	if err := os.WriteFile(filepath.Join(dir, "bshtestcmd"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	sh := newTestShell(t)
	sh.RunString("XDG_DATA_HOME=" + data + "; unset BSH_COMPLETION_LOADER")
	values := func(line string) []string {
		var out []string
		for _, c := range sh.complete(line, len([]rune(line))).Candidates {
			out = append(out, c.Value+c.Suffix)
		}
		return out
	}
	if got := values("bshtestcmd al"); !slices.Equal(got, []string{"alpha "}) {
		t.Errorf("loaded completion = %q", got)
	}
	if got := values("bshtestcmd --level=h"); !slices.Equal(got, []string{"--level=high "}) {
		t.Errorf("_init_completion -s = %q", got)
	}
	if got := values("bshtestcmd --level "); !slices.Equal(got, []string{"high ", "low "}) {
		t.Errorf("prev = %q", got)
	}
}
