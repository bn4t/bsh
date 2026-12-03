// Package editor is bsh's interactive line editor, built on Bubble Tea.
//
// Each call to ReadLine runs a short-lived inline Bubble Tea program that
// owns the terminal only while a line is being edited, so commands run with
// the terminal in its normal (cooked) state.
package editor

import (
	"io"
	"os"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/bn4t/bsh/internal/history"
)

// History is the editor's view of command history.
type History interface {
	// Suggest returns a full command extending prefix, for autosuggestions.
	Suggest(prefix string) (string, bool)
	// PrefixMatches returns distinct commands starting with prefix, newest first.
	PrefixMatches(prefix string, limit int) []string
	// Search returns entries matching query in scope, newest first.
	Search(query string, scope history.Scope, limit int) []history.Entry
}

// Candidate is one completion choice.
type Candidate struct {
	Value   string // text inserted into the buffer (already quoted)
	Display string // text shown in the menu
	Suffix  string // appended when the candidate is accepted alone (" " or "")
}

// Completion is the result of a completion request: the rune range
// [Start, End) of the buffer to replace and the possible replacements.
type Completion struct {
	Start, End int
	Candidates []Candidate
}

// Config configures a ReadLine call.
type Config struct {
	Prompt     string // rendered prompt; may contain ANSI styles and newlines
	ContPrompt string // prompt for continuation lines of a multi-line command
	Initial    string // initial buffer contents

	History   History                                  // optional
	Complete  func(line string, cursor int) Completion // optional
	Highlight func(line string) string                 // optional; must keep widths and newlines
	// NeedsMore reports whether the text is an incomplete command, in which
	// case Enter inserts a newline instead of accepting.
	NeedsMore func(line string) bool
}

// Request is handed to the shell when the user finishes editing.
type Request struct {
	Line        string
	Interrupted bool // Ctrl-C: the line was abandoned
	EOF         bool // Ctrl-D on an empty line
}

// Response tells the editor what to do after a request was handled.
type Response struct {
	Next Config // configuration for the next prompt
	Exit bool   // stop the editor; Run returns
}

// Handler runs a request. It is called with the terminal released (cooked
// mode, cursor on a fresh line), so it can run commands that use the
// terminal freely.
type Handler func(Request) Response

// Run runs the interactive editor until the handler asks it to exit.
//
// A single Bubble Tea program lives for the whole session. Commands run via
// tea.Exec, which hands the terminal back while they run; keys typed in the
// meantime that the program already read are queued and replayed at the
// next prompt, so typeahead is never lost.
func Run(cfg Config, h Handler) error {
	m := newModel(cfg)
	m.handler = h
	p := tea.NewProgram(m,
		tea.WithoutSignalHandler(),
		tea.WithInput(os.Stdin),
		tea.WithOutput(os.Stdout),
	)
	_, err := p.Run()
	return err
}

// execRequest adapts a Handler call to tea.ExecCommand.
type execRequest struct {
	h    Handler
	req  Request
	resp Response
}

func (e *execRequest) Run() error          { e.resp = e.h(e.req); return nil }
func (e *execRequest) SetStdin(io.Reader)  {}
func (e *execRequest) SetStdout(io.Writer) {}
func (e *execRequest) SetStderr(io.Writer) {}

type execDoneMsg struct {
	resp Response
}

type compState struct {
	start, end int
	cands      []Candidate
	sel        int // -1: nothing selected yet
}

type searchState struct {
	query   []rune
	pos     int
	scope   history.Scope
	results []history.Entry
	sel     int
	seq     int
	loaded  bool
}

type searchResultMsg struct {
	seq     int
	results []history.Entry
}

type model struct {
	cfg Config

	buf []rune
	pos int

	width, height int

	suggestion string

	// Up/Down history navigation.
	histItems  []string
	histIdx    int // -1 when not navigating
	histSaved  string
	histLoaded bool

	killed string // last killed text, for Ctrl-Y

	comp   *compState
	search *searchState

	handler Handler
	running bool      // a request is being handled; the terminal is released
	pending []tea.Msg // input received while running, replayed afterwards
	exiting bool
}

func newModel(cfg Config) *model {
	m := &model{histIdx: -1, width: 80, height: 24}
	m.reset(cfg)
	return m
}

// reset prepares the model for a new prompt.
func (m *model) reset(cfg Config) {
	m.cfg = cfg
	m.buf = []rune(cfg.Initial)
	m.pos = len(m.buf)
	m.histIdx, m.histLoaded, m.histItems = -1, false, nil
	m.comp, m.search = nil, nil
	m.updateSuggestion()
}

func (m *model) Init() tea.Cmd { return nil }

func (m *model) text() string { return string(m.buf) }

// edited is called after any change to the buffer.
func (m *model) edited() {
	m.histIdx = -1
	m.histLoaded = false
	m.updateSuggestion()
}

func (m *model) updateSuggestion() {
	m.suggestion = ""
	if m.cfg.History == nil || len(m.buf) == 0 || m.pos != len(m.buf) {
		return
	}
	t := m.text()
	if strings.TrimSpace(t) == "" {
		return
	}
	if s, ok := m.cfg.History.Suggest(t); ok && strings.HasPrefix(s, t) && len(s) > len(t) {
		m.suggestion = s
	}
}

func (m *model) ghost() string {
	if m.suggestion == "" || m.pos != len(m.buf) || m.comp != nil || m.search != nil {
		return ""
	}
	return m.suggestion[len(m.text()):]
}

func (m *model) insert(s string) {
	r := []rune(s)
	nb := make([]rune, 0, len(m.buf)+len(r))
	nb = append(nb, m.buf[:m.pos]...)
	nb = append(nb, r...)
	nb = append(nb, m.buf[m.pos:]...)
	m.buf = nb
	m.pos += len(r)
	m.edited()
}

// deleteRange removes [a, b) and remembers it for yanking if kill is set.
func (m *model) deleteRange(a, b int, kill bool) {
	if a < 0 {
		a = 0
	}
	if b > len(m.buf) {
		b = len(m.buf)
	}
	if a >= b {
		return
	}
	if kill {
		m.killed = string(m.buf[a:b])
	}
	m.buf = append(m.buf[:a:a], m.buf[b:]...)
	if m.pos > b {
		m.pos -= b - a
	} else if m.pos > a {
		m.pos = a
	}
	m.edited()
}

func (m *model) setBuffer(s string) {
	m.buf = []rune(s)
	m.pos = len(m.buf)
}

// finish ends editing: it leaves the final line on screen, then hands the
// request to the shell with the terminal released.
func (m *model) finish(req Request, suffix string) (tea.Model, tea.Cmd) {
	m.comp, m.search, m.suggestion = nil, nil, ""
	var cmds []tea.Cmd
	final, _, _ := m.renderEditor(true)
	cmds = append(cmds, tea.Println(final+suffix))
	m.running = true
	e := &execRequest{h: m.handler, req: req}
	cmds = append(cmds, tea.Exec(e, func(error) tea.Msg { return execDoneMsg{resp: e.resp} }))
	return m, tea.Sequence(cmds...)
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case execDoneMsg:
		m.running = false
		if msg.resp.Exit {
			m.exiting = true
			return m, tea.Quit
		}
		m.reset(msg.resp.Next)
		// Replay typeahead. Anything after another Enter is queued again.
		pending := m.pending
		m.pending = nil
		var cmds []tea.Cmd
		for _, pm := range pending {
			_, c := m.Update(pm)
			cmds = append(cmds, c)
		}
		return m, tea.Sequence(cmds...)
	case tea.KeyPressMsg, tea.PasteMsg:
		if m.running {
			m.pending = append(m.pending, msg)
			return m, nil
		}
	}

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		if m.width <= 0 {
			m.width = 80
		}
		return m, nil
	case searchResultMsg:
		if m.search != nil && msg.seq == m.search.seq {
			m.search.results = msg.results
			m.search.loaded = true
			if m.search.sel >= len(msg.results) {
				m.search.sel = max(0, len(msg.results)-1)
			}
		}
		return m, nil
	case tea.PasteMsg:
		if m.search != nil {
			m.searchInsert(strings.ReplaceAll(msg.Content, "\n", " "))
			return m, m.runSearch()
		}
		m.comp = nil
		m.insert(strings.ReplaceAll(msg.Content, "\r\n", "\n"))
		return m, nil
	case tea.KeyPressMsg:
		if m.search != nil {
			return m.updateSearch(msg)
		}
		return m.updateEdit(msg)
	}
	return m, nil
}

func (m *model) updateEdit(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.String()

	// Completion menu navigation.
	if m.comp != nil {
		switch key {
		case "tab", "ctrl+i":
			m.cycleCompletion(1)
			return m, nil
		case "shift+tab":
			m.cycleCompletion(-1)
			return m, nil
		case "esc", "ctrl+g":
			m.comp = nil
			return m, nil
		case "enter":
			// Accept the highlighted candidate instead of running the line.
			if m.comp.sel >= 0 {
				c := m.comp.cands[m.comp.sel]
				m.comp = nil
				if c.Suffix != "" {
					m.insert(c.Suffix)
				} else {
					m.edited()
				}
				return m, nil
			}
			m.comp = nil
		default:
			m.comp = nil
		}
	}

	switch key {
	case "enter", "ctrl+m", "ctrl+j":
		// Ctrl-J is a newline character: what Enter sends when it was typed
		// ahead while a command ran, as the terminal then turns \r into \n.
		t := m.text()
		if m.cfg.NeedsMore != nil && m.cfg.NeedsMore(t) {
			m.insert("\n")
			return m, nil
		}
		return m.finish(Request{Line: t}, "")
	case "alt+enter", "shift+enter":
		m.insert("\n")
	case "ctrl+c":
		return m.finish(Request{Interrupted: true}, "^C")
	case "ctrl+d":
		if len(m.buf) == 0 {
			return m.finish(Request{EOF: true}, "exit")
		}
		m.deleteRange(m.pos, m.pos+1, false)
	case "backspace", "ctrl+h":
		m.deleteRange(m.pos-1, m.pos, false)
	case "delete":
		m.deleteRange(m.pos, m.pos+1, false)
	case "left", "ctrl+b":
		if m.pos > 0 {
			m.pos--
		}
		m.suggestion = ""
	case "right", "ctrl+f":
		if g := m.ghost(); g != "" {
			m.acceptSuggestion(len([]rune(g)))
		} else if m.pos < len(m.buf) {
			m.pos++
		}
	case "home", "ctrl+a":
		m.pos, _ = lineBounds(m.buf, m.pos)
		m.suggestion = ""
	case "end", "ctrl+e":
		if g := m.ghost(); g != "" {
			m.acceptSuggestion(len([]rune(g)))
		} else {
			_, m.pos = lineBounds(m.buf, m.pos)
		}
	case "alt+b", "ctrl+left", "alt+left":
		m.pos = wordLeft(m.buf, m.pos)
		m.suggestion = ""
	case "alt+f", "ctrl+right", "alt+right":
		if g := m.ghost(); g != "" {
			gr := []rune(g)
			m.acceptSuggestion(wordRight(gr, 0))
		} else {
			m.pos = wordRight(m.buf, m.pos)
		}
	case "ctrl+w":
		m.deleteRange(bigWordLeft(m.buf, m.pos), m.pos, true)
	case "alt+backspace", "ctrl+backspace":
		m.deleteRange(wordLeft(m.buf, m.pos), m.pos, true)
	case "alt+d", "ctrl+delete", "alt+delete":
		m.deleteRange(m.pos, wordRight(m.buf, m.pos), true)
	case "ctrl+u":
		start, _ := lineBounds(m.buf, m.pos)
		m.deleteRange(start, m.pos, true)
	case "ctrl+k":
		_, end := lineBounds(m.buf, m.pos)
		m.deleteRange(m.pos, end, true)
	case "ctrl+y":
		if m.killed != "" {
			m.insert(m.killed)
		}
	case "ctrl+t":
		// Transpose the two characters before the cursor (or around it).
		if len(m.buf) >= 2 && m.pos > 0 {
			p := m.pos
			if p == len(m.buf) {
				p--
			}
			m.buf[p-1], m.buf[p] = m.buf[p], m.buf[p-1]
			m.pos = p + 1
			m.edited()
		}
	case "ctrl+l":
		return m, tea.ClearScreen
	case "up", "ctrl+p":
		if line, col := lineCol(m.buf, m.pos); line > 0 && m.histIdx < 0 {
			m.pos = posOf(m.buf, line-1, col)
		} else {
			m.historyUp()
		}
	case "down", "ctrl+n":
		if line, col := lineCol(m.buf, m.pos); line < countLines(m.buf)-1 && m.histIdx < 0 {
			m.pos = posOf(m.buf, line+1, col)
		} else {
			m.historyDown()
		}
	case "tab", "ctrl+i":
		m.complete()
	case "ctrl+r":
		return m, m.startSearch()
	case "esc":
		m.suggestion = ""
	default:
		if msg.Text != "" && !msg.Mod.Contains(tea.ModCtrl) && !msg.Mod.Contains(tea.ModAlt) {
			m.insert(msg.Text)
		}
	}
	return m, nil
}

func (m *model) acceptSuggestion(n int) {
	g := []rune(m.ghost())
	if n > len(g) {
		n = len(g)
	}
	m.buf = append(m.buf, g[:n]...)
	m.pos = len(m.buf)
	sugg := m.suggestion
	m.edited()
	if m.suggestion == "" && strings.HasPrefix(sugg, m.text()) && len(sugg) > len(m.text()) {
		m.suggestion = sugg // keep the rest visible after a partial accept
	}
}

// --- history navigation ---

func (m *model) historyUp() {
	if m.cfg.History == nil {
		return
	}
	if m.histIdx < 0 {
		if !m.histLoaded {
			prefix := m.text()
			m.histSaved = prefix
			m.histItems = nil
			for _, it := range m.cfg.History.PrefixMatches(prefix, 1000) {
				if it != prefix {
					m.histItems = append(m.histItems, it)
				}
			}
			m.histLoaded = true
		}
		if len(m.histItems) == 0 {
			return
		}
		m.histIdx = 0
	} else if m.histIdx < len(m.histItems)-1 {
		m.histIdx++
	} else {
		return
	}
	m.setBuffer(m.histItems[m.histIdx])
	m.suggestion = ""
}

func (m *model) historyDown() {
	if m.histIdx < 0 {
		return
	}
	if m.histIdx == 0 {
		m.histIdx = -1
		m.setBuffer(m.histSaved)
		m.updateSuggestion()
		return
	}
	m.histIdx--
	m.setBuffer(m.histItems[m.histIdx])
	m.suggestion = ""
}

// --- completion ---

func (m *model) replaceRange(a, b int, s string) int {
	r := []rune(s)
	nb := make([]rune, 0, len(m.buf)-(b-a)+len(r))
	nb = append(nb, m.buf[:a]...)
	nb = append(nb, r...)
	nb = append(nb, m.buf[b:]...)
	m.buf = nb
	m.pos = a + len(r)
	return a + len(r)
}

func (m *model) complete() {
	if m.cfg.Complete == nil {
		return
	}
	c := m.cfg.Complete(m.text(), m.pos)
	if c.Start < 0 || c.End > len(m.buf) || c.Start > c.End {
		return
	}
	switch len(c.Candidates) {
	case 0:
		return
	case 1:
		cand := c.Candidates[0]
		m.replaceRange(c.Start, c.End, cand.Value+cand.Suffix)
		m.edited()
		return
	}
	values := make([]string, len(c.Candidates))
	for i, cand := range c.Candidates {
		values[i] = cand.Value
	}
	lcp := commonPrefix(values)
	cur := string(m.buf[c.Start:c.End])
	end := c.End
	if len([]rune(lcp)) > len([]rune(cur)) && strings.HasPrefix(lcp, cur) {
		end = m.replaceRange(c.Start, c.End, lcp)
	} else if lcp != cur && len([]rune(lcp)) > len([]rune(cur)) {
		end = m.replaceRange(c.Start, c.End, lcp)
	}
	m.comp = &compState{start: c.Start, end: end, cands: c.Candidates, sel: -1}
	m.histIdx = -1
	m.suggestion = ""
}

func (m *model) cycleCompletion(dir int) {
	c := m.comp
	n := len(c.cands)
	if c.sel < 0 {
		if dir > 0 {
			c.sel = 0
		} else {
			c.sel = n - 1
		}
	} else {
		c.sel = (c.sel + dir + n) % n
	}
	c.end = m.replaceRange(c.start, c.end, c.cands[c.sel].Value)
}

// --- Ctrl-R search ---

func (m *model) startSearch() tea.Cmd {
	if m.cfg.History == nil {
		return nil
	}
	m.comp = nil
	m.search = &searchState{query: []rune(m.text())}
	m.search.pos = len(m.search.query)
	return m.runSearch()
}

func (m *model) runSearch() tea.Cmd {
	s := m.search
	s.seq++
	seq, q, scope := s.seq, string(s.query), s.scope
	h := m.cfg.History
	limit := max(m.height, 50)
	return func() tea.Msg {
		return searchResultMsg{seq: seq, results: h.Search(q, scope, limit)}
	}
}

func (m *model) searchInsert(t string) {
	s := m.search
	r := []rune(t)
	s.query = append(s.query[:s.pos], append(r, s.query[s.pos:]...)...)
	s.pos += len(r)
	s.sel = 0
}

func (m *model) updateSearch(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	s := m.search
	selected := func() (string, bool) {
		if s.sel < len(s.results) {
			return s.results[s.sel].Command, true
		}
		return "", false
	}
	switch msg.String() {
	case "esc", "ctrl+g", "ctrl+c":
		m.search = nil
		return m, nil
	case "enter", "ctrl+m", "ctrl+j":
		if cmd, ok := selected(); ok {
			m.setBuffer(cmd)
			m.search = nil
			return m.finish(Request{Line: cmd}, "")
		}
		m.search = nil
	case "tab", "right", "ctrl+f":
		// Put the match on the line for editing.
		if cmd, ok := selected(); ok {
			m.setBuffer(cmd)
			m.edited()
		}
		m.search = nil
	case "ctrl+r":
		s.scope = s.scope.Next()
		s.sel = 0
		return m, m.runSearch()
	case "up", "ctrl+p":
		if s.sel < len(s.results)-1 {
			s.sel++
		}
	case "down", "ctrl+n":
		if s.sel > 0 {
			s.sel--
		}
	case "pgup":
		s.sel = min(len(s.results)-1, s.sel+m.searchRows())
		s.sel = max(s.sel, 0)
	case "pgdown":
		s.sel = max(0, s.sel-m.searchRows())
	case "backspace", "ctrl+h":
		if s.pos > 0 {
			s.query = append(s.query[:s.pos-1], s.query[s.pos:]...)
			s.pos--
			s.sel = 0
			return m, m.runSearch()
		}
	case "ctrl+w":
		start := bigWordLeft(s.query, s.pos)
		s.query = append(s.query[:start], s.query[s.pos:]...)
		s.pos = start
		s.sel = 0
		return m, m.runSearch()
	case "ctrl+u":
		s.query = s.query[s.pos:]
		s.pos = 0
		s.sel = 0
		return m, m.runSearch()
	case "left", "ctrl+b":
		if s.pos > 0 {
			s.pos--
		}
	case "ctrl+a", "home":
		s.pos = 0
	case "ctrl+e", "end":
		s.pos = len(s.query)
	default:
		if msg.Text != "" && !msg.Mod.Contains(tea.ModCtrl) && !msg.Mod.Contains(tea.ModAlt) {
			m.searchInsert(msg.Text)
			return m, m.runSearch()
		}
	}
	return m, nil
}

func (m *model) searchRows() int {
	rows := m.height - countLines(m.buf) - 3
	return max(3, min(rows, 12))
}

// relTime formats t relative to now, compactly.
func relTime(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return itoa(int(d.Minutes())) + "m"
	case d < 24*time.Hour:
		return itoa(int(d.Hours())) + "h"
	case d < 30*24*time.Hour:
		return itoa(int(d.Hours()/24)) + "d"
	case d < 365*24*time.Hour:
		return itoa(int(d.Hours()/24/30)) + "mo"
	default:
		return itoa(int(d.Hours()/24/365)) + "y"
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// wrapCursor returns the cell position at the end of s once wrapped at width.
func wrapCursor(s string, width int) (x, y int) {
	lines := strings.Split(ansi.Hardwrap(s, width, true), "\n")
	y = len(lines) - 1
	x = ansi.StringWidth(lines[y])
	if x >= width {
		x, y = 0, y+1
	}
	return x, y
}
