package editor

import (
	"strings"
	"testing"

	"github.com/bn4t/bsh/internal/history"
	"github.com/bn4t/bsh/internal/term"
)

type fakeHistory struct{ cmds []string } // newest first

func (f fakeHistory) Suggest(prefix string) (string, bool) {
	for _, c := range f.cmds {
		if strings.HasPrefix(c, prefix) && c != prefix {
			return c, true
		}
	}
	return "", false
}

func (f fakeHistory) PrefixMatches(prefix string, limit int) []string {
	var out []string
	for _, c := range f.cmds {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func (f fakeHistory) Search(string, history.Scope, int) []history.Entry { return nil }

func key(s string) term.Key {
	switch {
	case s == "space":
		return term.Key{Name: "space", Text: " "}
	case len([]rune(s)) == 1:
		return term.Key{Name: s, Text: s}
	}
	return term.Key{Name: s}
}

func typeKeys(m *model, keys ...string) {
	for _, k := range keys {
		if len([]rune(k)) > 1 && !strings.Contains(k, "+") && k != "enter" && k != "up" && k != "down" && k != "right" && k != "backspace" {
			for _, r := range k {
				m.update(key(string(r)))
			}
			continue
		}
		m.update(key(k))
	}
}

func TestEditingKeys(t *testing.T) {
	m := newModel(Config{})
	typeKeys(m, "echo hello world", "ctrl+w")
	if got := m.text(); got != "echo hello " {
		t.Fatalf("after ctrl+w: %q", got)
	}
	typeKeys(m, "ctrl+a", "alt+f", "ctrl+k")
	if got := m.text(); got != "echo" {
		t.Fatalf("after alt+f ctrl+k: %q", got)
	}
	typeKeys(m, "ctrl+y", "ctrl+y")
	if got := m.text(); got != "echo hello  hello " {
		t.Fatalf("after yank: %q", got)
	}
	typeKeys(m, "ctrl+u", "ab", "ctrl+t")
	if got := m.text(); got != "ba" {
		t.Fatalf("after transpose: %q", got)
	}
}

func TestSuggestionAndHistory(t *testing.T) {
	h := fakeHistory{cmds: []string{"git status", "git commit -m x", "ls"}}
	m := newModel(Config{History: h})
	typeKeys(m, "gi")
	if g := m.ghost(); g != "t status" {
		t.Fatalf("ghost = %q", g)
	}
	typeKeys(m, "alt+f")
	if got := m.text(); got != "git" {
		t.Fatalf("partial accept = %q", got)
	}
	typeKeys(m, "right")
	if got := m.text(); got != "git status" {
		t.Fatalf("full accept = %q", got)
	}

	m = newModel(Config{History: h})
	typeKeys(m, "git", "up")
	if got := m.text(); got != "git status" {
		t.Fatalf("up 1 = %q", got)
	}
	typeKeys(m, "up")
	if got := m.text(); got != "git commit -m x" {
		t.Fatalf("up 2 = %q", got)
	}
	typeKeys(m, "down", "down")
	if got := m.text(); got != "git" {
		t.Fatalf("down back to typed text = %q", got)
	}
}

// The search panel lists the newest match at the top, so down selects an
// older match and up a newer one, as on screen.
func TestSearchPanelArrowsFollowScreen(t *testing.T) {
	m := newModel(Config{History: fakeHistory{}})
	m.startSearch()
	m.update(searchResultMsg{seq: m.search.seq, results: []history.Entry{
		{Command: "newest"}, {Command: "middle"}, {Command: "oldest"},
	}})
	sel := func() string { return m.search.results[m.search.sel].Command }
	typeKeys(m, "up")
	if got := sel(); got != "newest" {
		t.Fatalf("up at the top = %q", got)
	}
	typeKeys(m, "down", "down", "down")
	if got := sel(); got != "oldest" {
		t.Fatalf("down past the bottom = %q", got)
	}
	typeKeys(m, "up")
	if got := sel(); got != "middle" {
		t.Fatalf("up = %q", got)
	}
	m.update(key("pgup"))
	if got := sel(); got != "newest" {
		t.Fatalf("pgup = %q", got)
	}
	m.update(key("pgdown"))
	if got := sel(); got != "oldest" {
		t.Fatalf("pgdown = %q", got)
	}
}

func TestMultilineContinuation(t *testing.T) {
	m := newModel(Config{NeedsMore: func(s string) bool { return strings.Count(s, `"`)%2 == 1 }})
	typeKeys(m, `echo "a`, "enter")
	if (m.done != nil) || m.text() != "echo \"a\n" {
		t.Fatalf("enter inside quote should insert newline, got %q running=%v", m.text(), (m.done != nil))
	}
	typeKeys(m, `b"`, "enter")
	if !(m.done != nil) {
		t.Fatal("complete command should be accepted")
	}
}

func TestTypeaheadReplay(t *testing.T) {
	m := newModel(Config{})
	typeKeys(m, "sleep 1", "enter")
	if m.done == nil || m.done.Line != "sleep 1" {
		t.Fatal("expected the line to be accepted")
	}
	// Input that arrives after a line was accepted is kept...
	typeKeys(m, "echo hi", "enter", "ls")
	if len(m.pending) != len("echo hi")+1+len("ls") {
		t.Fatalf("pending = %d events", len(m.pending))
	}
	// ...and replayed at the next prompt: "echo hi" is accepted again,
	// leaving "ls" for the prompt after that.
	m.next(Config{})
	if m.done == nil || m.done.Line != "echo hi" {
		t.Fatalf("replayed enter should accept the next line, got %+v", m.done)
	}
	m.next(Config{})
	if m.done != nil || m.text() != "ls" {
		t.Fatalf("after replay: text %q done %v", m.text(), m.done)
	}
}

func TestPaste(t *testing.T) {
	m := newModel(Config{})
	m.update(term.Paste("echo a\necho b"))
	if m.done != nil || m.text() != "echo a\necho b" {
		t.Fatalf("a multi-line paste must be edited, not run: %q done=%v", m.text(), m.done)
	}
}

func TestRenderWrapsAndPlacesCursor(t *testing.T) {
	m := newModel(Config{Prompt: "$ "})
	m.width = 10
	typeKeys(m, "abcdefghijkl") // 2 + 12 = 14 cells: wraps once
	out, x, y := m.renderEditor(false)
	if lines := strings.Split(out, "\n"); len(lines) != 2 {
		t.Fatalf("expected 2 rows, got %q", out)
	}
	if x != 4 || y != 1 {
		t.Fatalf("cursor at (%d,%d), want (4,1)", x, y)
	}
	m.update(key("ctrl+a"))
	if _, x, y = m.renderEditor(false); x != 2 || y != 0 {
		t.Fatalf("cursor after ctrl+a at (%d,%d), want (2,0)", x, y)
	}
}

// Enter typed ahead while a command ran arrives as \n (Ctrl-J), because the
// terminal was in cooked mode; it must still run the line.
func TestCtrlJAccepts(t *testing.T) {
	m := newModel(Config{})
	typeKeys(m, "echo hi", "ctrl+j")
	if !(m.done != nil) {
		t.Fatalf("ctrl+j should accept the line, got %q", m.text())
	}
}

func TestUndo(t *testing.T) {
	m := newModel(Config{})
	typeKeys(m, "echo hello world", "ctrl+w", "ctrl+_")
	if got := m.text(); got != "echo hello world" {
		t.Fatalf("undo of ctrl+w = %q", got)
	}
	typeKeys(m, "ctrl+_")
	if got := m.text(); got != "echo hello " {
		t.Fatalf("undo of typing a word = %q", got)
	}
	typeKeys(m, "ctrl+x", "ctrl+u")
	if got := m.text(); got != "echo hello" {
		t.Fatalf("ctrl+x ctrl+u = %q", got)
	}
}

func TestYankLastArg(t *testing.T) {
	h := fakeHistory{cmds: []string{"cp a.txt 'b c.txt'", "vim notes.md > /dev/null"}}
	m := newModel(Config{History: h})
	typeKeys(m, "cat ", "alt+.")
	if got := m.text(); got != "cat 'b c.txt'" {
		t.Fatalf("alt+. = %q", got)
	}
	typeKeys(m, "alt+.")
	if got := m.text(); got != "cat /dev/null" {
		t.Fatalf("alt+. again = %q", got)
	}
}
