package editor

import (
	"os"
	"path/filepath"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/bn4t/bsh/internal/history"
)

var (
	ghostStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	menuStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("7"))
	menuSelStyle   = lipgloss.NewStyle().Reverse(true)
	dimStyle       = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	searchLabel    = lipgloss.NewStyle().Foreground(lipgloss.Color("5")).Bold(true)
	selRowStyle    = lipgloss.NewStyle().Background(lipgloss.Color("236")).Bold(true)
	matchStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("3")).Bold(true)
	failStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
	selMarkerStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("5")).Bold(true)
)

func (m *model) View() tea.View {
	if m.running || m.exiting {
		return tea.NewView("")
	}
	var b strings.Builder
	edit, cx, cy := m.renderEditor(false)
	b.WriteString(edit)
	switch {
	case m.search != nil:
		panel, sx, sy := m.renderSearch()
		b.WriteString("\n")
		b.WriteString(panel)
		cx, cy = sx, strings.Count(edit, "\n")+1+sy
	case m.comp != nil:
		b.WriteString("\n")
		b.WriteString(m.renderMenu())
	}
	v := tea.NewView(b.String())
	v.Cursor = tea.NewCursor(cx, cy)
	return v
}

// renderEditor renders prompt + buffer (+ ghost suggestion), wrapped to the
// terminal width, and returns the cursor's cell position within it.
func (m *model) renderEditor(final bool) (string, int, int) {
	text := m.text()
	hl := text
	if m.cfg.Highlight != nil {
		hl = m.cfg.Highlight(text)
	}
	hlLines := strings.Split(hl, "\n")
	plainLines := strings.Split(text, "\n")
	if len(hlLines) != len(plainLines) {
		hlLines = plainLines // highlighter broke the line structure; ignore it
	}
	cont := m.cfg.ContPrompt
	if cont == "" {
		cont = dimStyle.Render("> ")
	}

	curLine, curCol := lineCol(m.buf, m.pos)
	width := max(m.width, 1)

	var out []string
	cx, cy := 0, 0
	rowsBefore := 0
	for i, line := range hlLines {
		prefix := cont
		if i == 0 {
			prefix = m.cfg.Prompt
		}
		// The prompt itself may span several lines.
		if i == curLine {
			plainBefore := string([]rune(plainLines[i])[:curCol])
			lastPrefixLine := prefix
			extra := 0
			if k := strings.LastIndex(prefix, "\n"); k >= 0 {
				lastPrefixLine = prefix[k+1:]
				extra = len(strings.Split(ansi.Hardwrap(prefix[:k], width, true), "\n"))
			}
			x, y := wrapCursor(lastPrefixLine+plainBefore, width)
			cx, cy = x, rowsBefore+extra+y
		}
		rendered := prefix + line
		if i == len(hlLines)-1 && !final {
			if g := m.ghost(); g != "" {
				if k := strings.IndexByte(g, '\n'); k >= 0 {
					g = g[:k] + " …"
				}
				rendered += ghostStyle.Render(g)
			}
		}
		if i == curLine && !final && curCol == len([]rune(plainLines[i])) {
			rendered += " " // room for the cursor at the end of the line
		}
		wrapped := ansi.Hardwrap(rendered, width, true)
		rowsBefore += strings.Count(wrapped, "\n") + 1
		out = append(out, wrapped)
	}
	return strings.Join(out, "\n"), cx, cy
}

// renderMenu renders completion candidates in a grid.
func (m *model) renderMenu() string {
	c := m.comp
	width := max(m.width, 20)
	colW := 0
	for _, cand := range c.cands {
		colW = max(colW, ansi.StringWidth(cand.Display))
	}
	colW = min(colW+2, width)
	cols := max(1, width/colW)
	rows := (len(c.cands) + cols - 1) / cols
	maxRows := max(3, min(10, m.height-countLines(m.buf)-3))

	// Scroll so the selection stays visible.
	firstRow := 0
	if c.sel >= 0 && c.sel/cols >= maxRows {
		firstRow = c.sel/cols - maxRows + 1
	}
	var lines []string
	for r := firstRow; r < rows && r < firstRow+maxRows; r++ {
		var line strings.Builder
		for col := range cols {
			i := r*cols + col
			if i >= len(c.cands) {
				break
			}
			d := ansi.Truncate(c.cands[i].Display, colW-1, "…")
			cell := d + strings.Repeat(" ", max(0, colW-ansi.StringWidth(d)))
			if i == c.sel {
				line.WriteString(menuSelStyle.Render(strings.TrimRight(cell, " ")))
				line.WriteString(strings.Repeat(" ", max(0, colW-ansi.StringWidth(d))))
			} else {
				line.WriteString(menuStyle.Render(cell))
			}
		}
		lines = append(lines, strings.TrimRight(line.String(), " "))
	}
	if hidden := rows - maxRows; hidden > 0 {
		lines = append(lines, dimStyle.Render("… "+itoa(len(c.cands))+" candidates"))
	}
	return strings.Join(lines, "\n")
}

// renderSearch renders the Ctrl-R panel and the cursor position in it.
func (m *model) renderSearch() (string, int, int) {
	s := m.search
	width := max(m.width, 20)
	label := searchLabel.Render("history") + dimStyle.Render(" ("+s.scope.String()+") ") + "› "
	q := string(s.query)
	count := ""
	if s.loaded {
		count = itoa(min(s.sel+1, len(s.results))) + "/" + itoa(len(s.results))
	}
	header := label + q
	pad := width - ansi.StringWidth(header) - ansi.StringWidth(count) - 1
	if pad > 0 {
		header += strings.Repeat(" ", pad) + dimStyle.Render(count)
	}
	cx := ansi.StringWidth(label) + ansi.StringWidth(string(s.query[:s.pos]))

	rows := m.searchRows()
	first := 0
	if s.sel >= rows {
		first = s.sel - rows + 1
	}
	var lines []string
	lines = append(lines, header)
	if s.loaded && len(s.results) == 0 {
		lines = append(lines, dimStyle.Render("  no matches"))
	}
	terms := strings.Fields(strings.ToLower(q))
	for i := first; i < len(s.results) && i < first+rows; i++ {
		e := s.results[i]
		cmd := strings.ReplaceAll(e.Command, "\n", " ⏎ ")
		meta := relTime(e.StartedAt)
		if e.Cwd != "" && s.scope != history.ScopeCwd {
			meta = shortDir(e.Cwd) + "  " + meta
		}
		metaW := ansi.StringWidth(meta)
		avail := width - 4 - metaW
		if avail < 10 {
			meta, metaW, avail = "", 0, width-3
		}
		cmd = ansi.Truncate(cmd, avail, "…")
		cmdW := ansi.StringWidth(cmd)
		styledCmd := highlightTerms(cmd, terms)
		if e.ExitCode != 0 {
			styledCmd = failStyle.Render("✗ ") + styledCmd
			cmdW += 2
		}
		gap := strings.Repeat(" ", max(1, width-3-cmdW-metaW))
		if i == s.sel {
			lines = append(lines, selMarkerStyle.Render("▌ ")+selRowStyle.Render(ansi.Strip(styledCmd))+gap+dimStyle.Render(meta))
		} else {
			lines = append(lines, "  "+styledCmd+gap+dimStyle.Render(meta))
		}
	}
	lines = append(lines, dimStyle.Render("  ↑↓ select · enter run · tab edit · ctrl-r scope · esc cancel"))
	return strings.Join(lines, "\n"), cx, 0
}

// highlightTerms emphasizes case-insensitive occurrences of terms in s.
func highlightTerms(s string, terms []string) string {
	if len(terms) == 0 {
		return s
	}
	lower := strings.ToLower(s)
	if len(lower) != len(s) {
		return s // non-ASCII case folding changed lengths; skip highlighting
	}
	mark := make([]bool, len(s))
	for _, t := range terms {
		for i := 0; ; {
			k := strings.Index(lower[i:], t)
			if k < 0 {
				break
			}
			for j := i + k; j < i+k+len(t); j++ {
				mark[j] = true
			}
			i += k + len(t)
		}
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		j := i
		for j < len(s) && mark[j] == mark[i] {
			j++
		}
		if mark[i] {
			b.WriteString(matchStyle.Render(s[i:j]))
		} else {
			b.WriteString(s[i:j])
		}
		i = j
	}
	return b.String()
}

func shortDir(dir string) string {
	if home := homeDir(); home != "" && (dir == home || strings.HasPrefix(dir, home+"/")) {
		dir = "~" + dir[len(home):]
	}
	if ansi.StringWidth(dir) > 24 {
		dir = "…/" + filepath.Base(dir)
	}
	return dir
}

var cachedHome = func() string {
	h, _ := os.UserHomeDir()
	return h
}()

func homeDir() string { return cachedHome }
