// Package editor is bsh's interactive line editor: syntax highlighting,
// autosuggestions, completion menus and a history search panel, drawn inline
// below the output with bsh's own terminal layer (see run.go).
package editor

import (
	"strings"
	"time"

	"github.com/bn4t/bsh/internal/history"
	"github.com/bn4t/bsh/internal/term"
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
	// PromptStart is written once before the prompt is first drawn, such
	// as terminal integration sequences; it must not move the cursor.
	PromptStart string

	History   History                                  // optional
	Complete  func(line string, cursor int) Completion // optional
	Highlight func(line string) string                 // optional; must keep widths and newlines
	// NeedsMore reports whether the text is an incomplete command, in which
	// case Enter inserts a newline instead of accepting.
	NeedsMore func(line string) bool
	// SuggestMore is asked for an autosuggestion when history has none,
	// such as a file name being typed. It returns the whole suggested line.
	SuggestMore func(line string) (string, bool)
	// EditExternal edits text in an external editor, for Ctrl-X Ctrl-E. It
	// is called with the terminal in its normal mode.
	EditExternal func(text string) (string, bool)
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

// cmd is work to run in the background, like a history search; its
// result is fed back to the model as an event.
type cmd func() any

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

// resizeMsg reports a new terminal size.
type resizeMsg struct{ width, height int }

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

	undo       []snapshot // states to go back to with Ctrl-_
	lastTyping bool       // the last edit typed a character, merged into one undo step
	ctrlX      bool       // Ctrl-X was pressed, starting a two-key binding

	// Alt-. cycles through the last arguments of previous commands.
	lastArgItems []string
	lastArgIdx   int // -1 when not cycling
	lastArgStart int
	lastArgLen   int

	wantExternal bool // Ctrl-X Ctrl-E: edit the line in an external editor

	comp   *compState
	search *searchState

	done        *Request // set when editing finished
	doneSuffix  string   // shown after the final line, like ^C
	clearScreen bool     // Ctrl-L was pressed
	pending     []any    // input that arrived after done, for the next prompt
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
	m.undo, m.lastTyping, m.ctrlX, m.lastArgIdx = nil, false, false, -1
	m.comp, m.search = nil, nil
	m.done, m.doneSuffix = nil, ""
	m.updateSuggestion()
}

// next starts the next prompt, replaying input that arrived after the
// previous line was accepted. The replay may accept a line again.
func (m *model) next(cfg Config) []cmd {
	m.reset(cfg)
	pending := m.pending
	m.pending = nil
	var cmds []cmd
	for _, ev := range pending {
		if c := m.update(ev); c != nil {
			cmds = append(cmds, c)
		}
	}
	return cmds
}

func (m *model) text() string { return string(m.buf) }

// edited is called after any change to the buffer.
func (m *model) edited() {
	m.histIdx = -1
	m.histLoaded = false
	m.updateSuggestion()
}

func (m *model) updateSuggestion() {
	m.suggestion = ""
	if len(m.buf) == 0 || m.pos != len(m.buf) {
		return
	}
	t := m.text()
	if strings.TrimSpace(t) == "" {
		return
	}
	if m.cfg.History == nil {
		// Only the fallback below.
	} else if s, ok := m.cfg.History.Suggest(t); ok && strings.HasPrefix(s, t) && len(s) > len(t) {
		m.suggestion = s
		return
	}
	if m.cfg.SuggestMore != nil {
		if s, ok := m.cfg.SuggestMore(t); ok && strings.HasPrefix(s, t) && len(s) > len(t) {
			m.suggestion = s
		}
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

// finish ends editing; the final line stays on screen, followed by suffix.
func (m *model) finish(req Request, suffix string) cmd {
	m.comp, m.search, m.suggestion = nil, nil, ""
	m.done, m.doneSuffix = &req, suffix
	return nil
}

// update handles an event and returns background work to start, if any.
func (m *model) update(ev any) cmd {
	if m.done != nil {
		switch ev.(type) {
		case term.Key, term.Paste:
			m.pending = append(m.pending, ev)
		}
		return nil
	}
	switch ev := ev.(type) {
	case resizeMsg:
		m.width, m.height = max(ev.width, 1), max(ev.height, 1)
	case searchResultMsg:
		if m.search != nil && ev.seq == m.search.seq {
			m.search.results = ev.results
			m.search.loaded = true
			if m.search.sel >= len(ev.results) {
				m.search.sel = max(0, len(ev.results)-1)
			}
		}
	case term.Paste:
		if m.search != nil {
			m.searchInsert(strings.ReplaceAll(string(ev), "\n", " "))
			return m.runSearch()
		}
		m.comp = nil
		m.insert(string(ev))
	case term.Key:
		if m.search != nil {
			return m.updateSearch(ev)
		}
		return m.updateEdit(ev)
	}
	return nil
}

type snapshot struct {
	text string
	pos  int
}

const maxUndo = 200

// updateEdit handles a key while editing, keeping the undo history.
func (m *model) updateEdit(msg term.Key) cmd {
	key := msg.String()
	if m.ctrlX {
		m.ctrlX = false
		switch key {
		case "ctrl+e":
			m.wantExternal = m.cfg.EditExternal != nil
		case "ctrl+u":
			m.undoEdit()
		}
		return nil
	}
	switch key {
	case "ctrl+x":
		m.ctrlX = true
		return nil
	case "ctrl+_", "ctrl+/":
		m.undoEdit()
		return nil
	}
	if key != "alt+." && key != "alt+_" {
		m.lastArgIdx = -1
	}
	before := snapshot{m.text(), m.pos}
	c := m.editKey(msg)
	if m.text() != before.text {
		typing := msg.Text != "" && msg.Text != " "
		if !typing || !m.lastTyping {
			m.undo = append(m.undo, before)
			if len(m.undo) > maxUndo {
				m.undo = m.undo[1:]
			}
		}
		m.lastTyping = typing
	}
	return c
}

func (m *model) undoEdit() {
	if len(m.undo) == 0 {
		return
	}
	s := m.undo[len(m.undo)-1]
	m.undo = m.undo[:len(m.undo)-1]
	m.buf, m.pos = []rune(s.text), s.pos
	m.lastTyping = false
	m.comp = nil
	m.edited()
	if m.pos != len(m.buf) {
		m.suggestion = ""
	}
}

// yankLastArg implements Alt-.: insert the last word of the previous
// command, or, pressed again, of the one before it.
func (m *model) yankLastArg() {
	if m.cfg.History == nil {
		return
	}
	if m.lastArgIdx < 0 {
		m.lastArgItems = m.cfg.History.PrefixMatches("", 100)
		m.lastArgIdx, m.lastArgStart, m.lastArgLen = 0, m.pos, 0
	} else {
		m.deleteRange(m.lastArgStart, m.lastArgStart+m.lastArgLen, false)
		m.pos = m.lastArgStart
		m.lastArgIdx++
	}
	for ; m.lastArgIdx < len(m.lastArgItems); m.lastArgIdx++ {
		words := shellWords(m.lastArgItems[m.lastArgIdx])
		if len(words) > 0 {
			w := words[len(words)-1]
			m.insert(w)
			m.lastArgLen = len([]rune(w))
			return
		}
	}
	m.lastArgIdx = len(m.lastArgItems) - 1 // stay at the oldest
	m.lastArgLen = 0
}

// shellWords splits a command line into words the way history expansion
// sees them: quotes are kept, and operators are words of their own.
func shellWords(line string) []string {
	var words []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			words = append(words, cur.String())
			cur.Reset()
		}
	}
	var quote rune
	rs := []rune(line)
	for i := 0; i < len(rs); i++ {
		c := rs[i]
		switch {
		case quote != 0:
			cur.WriteRune(c)
			if c == quote {
				quote = 0
			} else if c == '\\' && quote == '"' && i+1 < len(rs) {
				i++
				cur.WriteRune(rs[i])
			}
		case c == '\'' || c == '"':
			quote = c
			cur.WriteRune(c)
		case c == '\\' && i+1 < len(rs):
			cur.WriteRune(c)
			i++
			cur.WriteRune(rs[i])
		case c == ' ' || c == '\t' || c == '\n':
			flush()
		case strings.ContainsRune("|&;<>()", c):
			flush()
			op := string(c)
			for i+1 < len(rs) && strings.ContainsRune("|&;<>", rs[i+1]) && len(op) < 3 {
				i++
				op += string(rs[i])
			}
			words = append(words, op)
		default:
			cur.WriteRune(c)
		}
	}
	flush()
	return words
}

func (m *model) editKey(msg term.Key) cmd {
	key := msg.String()

	// Completion menu navigation.
	if m.comp != nil {
		switch key {
		case "tab", "ctrl+i":
			m.cycleCompletion(1)
			return nil
		case "shift+tab":
			m.cycleCompletion(-1)
			return nil
		case "esc", "ctrl+g":
			m.comp = nil
			return nil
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
				return nil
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
			return nil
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
		m.clearScreen = true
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
		return m.startSearch()
	case "alt+.", "alt+_":
		m.yankLastArg()
	case "esc":
		m.suggestion = ""
	default:
		if msg.Text != "" {
			m.insert(msg.Text)
		}
	}
	return nil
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

func (m *model) startSearch() cmd {
	if m.cfg.History == nil {
		return nil
	}
	m.comp = nil
	m.search = &searchState{query: []rune(m.text())}
	m.search.pos = len(m.search.query)
	return m.runSearch()
}

func (m *model) runSearch() cmd {
	s := m.search
	s.seq++
	seq, q, scope := s.seq, string(s.query), s.scope
	h := m.cfg.History
	limit := max(m.height, 50)
	return func() any {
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

func (m *model) updateSearch(msg term.Key) cmd {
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
		return nil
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
		return m.runSearch()
	// The newest match is the top row, so the keys follow the screen:
	// up moves toward newer matches, down toward older ones.
	case "up", "ctrl+p":
		if s.sel > 0 {
			s.sel--
		}
	case "down", "ctrl+n":
		if s.sel < len(s.results)-1 {
			s.sel++
		}
	case "pgup":
		s.sel = max(0, s.sel-m.searchRows())
	case "pgdown":
		s.sel = min(len(s.results)-1, s.sel+m.searchRows())
		s.sel = max(s.sel, 0)
	case "backspace", "ctrl+h":
		if s.pos > 0 {
			s.query = append(s.query[:s.pos-1], s.query[s.pos:]...)
			s.pos--
			s.sel = 0
			return m.runSearch()
		}
	case "ctrl+w":
		start := bigWordLeft(s.query, s.pos)
		s.query = append(s.query[:start], s.query[s.pos:]...)
		s.pos = start
		s.sel = 0
		return m.runSearch()
	case "ctrl+u":
		s.query = s.query[s.pos:]
		s.pos = 0
		s.sel = 0
		return m.runSearch()
	case "left", "ctrl+b":
		if s.pos > 0 {
			s.pos--
		}
	case "ctrl+a", "home":
		s.pos = 0
	case "ctrl+e", "end":
		s.pos = len(s.query)
	default:
		if msg.Text != "" {
			m.searchInsert(msg.Text)
			return m.runSearch()
		}
	}
	return nil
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
	lines := strings.Split(term.Wrap(s, width), "\n")
	y = len(lines) - 1
	x = term.StringWidth(lines[y])
	if x >= width {
		x, y = 0, y+1
	}
	return x, y
}
