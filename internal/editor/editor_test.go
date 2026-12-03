package editor

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/bn4t/bsh/internal/history"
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

func key(s string) tea.KeyPressMsg {
	switch s {
	case "enter":
		return tea.KeyPressMsg{Code: tea.KeyEnter}
	case "up":
		return tea.KeyPressMsg{Code: tea.KeyUp}
	case "down":
		return tea.KeyPressMsg{Code: tea.KeyDown}
	case "right":
		return tea.KeyPressMsg{Code: tea.KeyRight}
	case "backspace":
		return tea.KeyPressMsg{Code: tea.KeyBackspace}
	}
	if c, ok := strings.CutPrefix(s, "ctrl+"); ok {
		return tea.KeyPressMsg{Code: rune(c[0]), Mod: tea.ModCtrl}
	}
	if c, ok := strings.CutPrefix(s, "alt+"); ok {
		return tea.KeyPressMsg{Code: rune(c[0]), Mod: tea.ModAlt}
	}
	return tea.KeyPressMsg{Code: []rune(s)[0], Text: s}
}

func typeKeys(m *model, keys ...string) {
	for _, k := range keys {
		if len([]rune(k)) > 1 && !strings.Contains(k, "+") && k != "enter" && k != "up" && k != "down" && k != "right" && k != "backspace" {
			for _, r := range k {
				m.Update(key(string(r)))
			}
			continue
		}
		m.Update(key(k))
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

func TestMultilineContinuation(t *testing.T) {
	m := newModel(Config{NeedsMore: func(s string) bool { return strings.Count(s, `"`)%2 == 1 }})
	m.handler = func(Request) Response { return Response{} }
	typeKeys(m, `echo "a`, "enter")
	if m.running || m.text() != "echo \"a\n" {
		t.Fatalf("enter inside quote should insert newline, got %q running=%v", m.text(), m.running)
	}
	typeKeys(m, `b"`, "enter")
	if !m.running {
		t.Fatal("complete command should be accepted")
	}
}

func TestTypeaheadReplay(t *testing.T) {
	var got []string
	handler := func(r Request) Response {
		got = append(got, r.Line)
		return Response{}
	}
	m := newModel(Config{})
	m.handler = handler
	typeKeys(m, "sleep 1", "enter")
	if !m.running {
		t.Fatal("expected running after enter")
	}
	// Keys typed while the command runs are queued...
	typeKeys(m, "echo hi", "enter", "ls")
	if len(m.pending) != len("echo hi")+1+len("ls") {
		t.Fatalf("pending = %d msgs", len(m.pending))
	}
	// ...and replayed when it finishes: "echo hi" is accepted again (and runs),
	// leaving "ls" queued for the prompt after that.
	m.Update(execDoneMsg{})
	if !m.running {
		t.Fatal("replayed enter should start the next command")
	}
	m.Update(execDoneMsg{})
	if m.running || m.text() != "ls" {
		t.Fatalf("after replay: text %q running %v", m.text(), m.running)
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
	m.Update(key("ctrl+a"))
	if _, x, y = m.renderEditor(false); x != 2 || y != 0 {
		t.Fatalf("cursor after ctrl+a at (%d,%d), want (2,0)", x, y)
	}
}

// Enter typed ahead while a command ran arrives as \n (Ctrl-J), because the
// terminal was in cooked mode; it must still run the line.
func TestCtrlJAccepts(t *testing.T) {
	m := newModel(Config{})
	m.handler = func(Request) Response { return Response{} }
	typeKeys(m, "echo hi", "ctrl+j")
	if !m.running {
		t.Fatalf("ctrl+j should accept the line, got %q", m.text())
	}
}
