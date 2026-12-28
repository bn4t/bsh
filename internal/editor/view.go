package editor

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/bn4t/bsh/internal/history"
	"github.com/bn4t/bsh/internal/term"
)

var (
	ghostStyle     = term.Gray
	menuStyle      = term.White
	menuSelStyle   = term.Reverse
	dimStyle       = term.Gray
	searchLabel    = term.Magenta.With(term.Bold)
	selRowStyle    = term.Style("48;5;236").With(term.Bold)
	matchStyle     = term.Yellow.With(term.Bold)
	failStyle      = term.Red
	selMarkerStyle = term.Magenta.With(term.Bold)
)

// view renders everything below the output: the prompt and line, and the
// completion menu or search panel. Rows are separated by newlines and
// already wrapped to the terminal width; cx, cy is the cursor's position.
// The final view is the accepted line alone.
func (m *model) view(final bool) (string, int, int) {
	var b strings.Builder
	edit, cx, cy := m.renderEditor(final)
	b.WriteString(edit)
	if final {
		b.WriteString(m.doneSuffix)
		return b.String(), cx, cy
	}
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
	return clip(b.String(), cx, cy, m.height)
}

// clip returns the rows of a view which fit on the screen, around the cursor.
func clip(view string, cx, cy, height int) (string, int, int) {
	rows := strings.Split(view, "\n")
	if len(rows) <= height {
		return view, cx, cy
	}
	first := max(0, cy-height+1)
	above := strings.Join(rows[:first], "")
	return term.Styles(above) + strings.Join(rows[first:first+height], "\n"), cx, cy - first
}

// renderEditor renders prompt + buffer (+ ghost suggestion), wrapped to the
// terminal width, and returns the cursor's cell position within it.
func (m *model) renderEditor(final bool) (string, int, int) {
	text := term.MarkControls(m.text())
	hl := text
	if m.cfg.Highlight != nil {
		if hl = m.cfg.Highlight(text); strings.Count(hl, "\n") != strings.Count(text, "\n") {
			hl = text // highlighter broke the line structure; ignore it
		}
	}
	cont := m.cfg.ContPrompt
	if cont == "" {
		cont = dimStyle.Render("> ")
	}

	curLine, curCol := lineCol(m.buf, m.pos)
	w := term.NewWrapper(m.width)
	w.Write(m.cfg.Prompt) // which may span several lines
	for i := 0; ; i++ {
		line, rest, more := strings.Cut(hl, "\n")
		if i == curLine {
			w.Mark(curCol)
		}
		w.Write(line)
		if !more {
			break
		}
		if i == curLine && !final {
			w.EndMark()
		}
		w.Write("\n")
		w.Write(cont)
		hl = rest
	}
	if !final {
		// The cursor goes on the first character of the suggestion.
		if g := m.ghost(); g != "" {
			if k := strings.IndexByte(g, '\n'); k >= 0 {
				g = g[:k] + " …"
			}
			w.Write(ghostStyle.Render(term.MarkControls(g)))
		}
		w.EndMark()
	}
	cx, cy := w.Cursor()
	return w.String(), cx, cy
}

// renderMenu renders completion candidates in a grid.
func (m *model) renderMenu() string {
	c := m.comp
	width := m.width
	colW := min(c.width+2, width)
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
			d := term.Truncate(c.labels[i], max(colW-1, 1), "…")
			cell := d + strings.Repeat(" ", max(0, colW-term.StringWidth(d)))
			if i == c.sel {
				line.WriteString(menuSelStyle.Render(strings.TrimRight(cell, " ")))
				line.WriteString(strings.Repeat(" ", max(0, colW-term.StringWidth(d))))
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
	width := m.width
	label := searchLabel.Render("history") + dimStyle.Render(" ("+s.scope.String()+") ") + "› "
	labelW := term.StringWidth(label)
	// Scroll a long query so that the cursor stays visible.
	avail := max(1, width-labelW-1)
	from := 0
	for from < s.pos && term.StringWidth(term.Visible(string(s.query[from:s.pos]))) > avail {
		from = charRight(s.query, from)
	}
	cx := labelW + term.StringWidth(term.Visible(string(s.query[from:s.pos])))
	q := string(s.query)
	count := ""
	if s.loaded {
		count = itoa(min(s.sel+1, len(s.results))) + "/" + itoa(len(s.results))
	}
	header := label + term.Truncate(term.Visible(string(s.query[from:])), avail, "")
	pad := width - term.StringWidth(header) - term.StringWidth(count) - 1
	if pad > 0 {
		header += strings.Repeat(" ", pad) + dimStyle.Render(count)
	}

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
		cmd := term.Visible(strings.ReplaceAll(e.Command, "\n", " ⏎ "))
		meta := relTime(e.StartedAt)
		if e.Cwd != "" && s.scope != history.ScopeCwd {
			meta = shortDir(e.Cwd) + "  " + meta
		}
		metaW := term.StringWidth(meta)
		avail := width - 4 - metaW
		if avail < 10 {
			meta, metaW, avail = "", 0, width-3
		}
		cmd = term.Truncate(cmd, avail, "…")
		cmdW := term.StringWidth(cmd)
		styledCmd := highlightTerms(cmd, terms)
		if e.ExitCode != 0 {
			styledCmd = failStyle.Render("✗ ") + styledCmd
			cmdW += 2
		}
		gap := strings.Repeat(" ", max(1, width-3-cmdW-metaW))
		if i == s.sel {
			lines = append(lines, selMarkerStyle.Render("▌ ")+selRowStyle.Render(term.Strip(styledCmd))+gap+dimStyle.Render(meta))
		} else {
			lines = append(lines, "  "+styledCmd+gap+dimStyle.Render(meta))
		}
	}
	lines = append(lines, dimStyle.Render("  ↑↓ select · enter run · tab edit · ctrl-r scope · esc cancel"))
	for i, line := range lines {
		lines[i] = term.Truncate(line, width, "")
	}
	return strings.Join(lines, "\n"), min(cx, width-1), 0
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
	dir = term.Visible(dir)
	if term.StringWidth(dir) > 24 {
		dir = "…/" + filepath.Base(dir)
	}
	return dir
}

var cachedHome = func() string {
	h, _ := os.UserHomeDir()
	return h
}()

func homeDir() string { return cachedHome }
