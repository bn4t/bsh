package shell

import (
	"context"
	"errors"
	"strings"

	"github.com/bn4t/bsh/internal/history"
)

// histExpander performs bash's history expansion: !! (the previous command),
// !n, !-n, !prefix, !?text? and !# (the line so far), with word designators
// like !$, !^, !*, !!:2 and !!:1-3 and modifiers like :h and :s/old/new/, and
// ^old^new. It follows readline's histexpand.c.
type histExpander struct {
	hist *history.Store

	search   string // the last !?text?, for !?? and :s//new/
	match    string // the word which text was found in, for %
	old, new string // of the last substitution, for :&
}

// histResult is what became of a line.
type histResult struct {
	line      string
	changed   bool
	printOnly bool // the line has a :p modifier: show it, but don't run it
}

// expandHistory performs history expansion on an interactive line.
func (sh *Shell) expandHistory(line string) (histResult, error) {
	if sh.hist == nil || !sh.runner.Option("histexpand") ||
		!strings.Contains(line, "!") && !strings.HasPrefix(line, "^") {
		return histResult{line: line}, nil
	}
	if sh.histExpander == nil {
		sh.histExpander = &histExpander{hist: sh.hist}
	}
	return sh.histExpander.expand(line)
}

func (h *histExpander) expand(line string) (histResult, error) {
	var res histResult
	if strings.HasPrefix(line, "^") {
		line = "!!:s" + line
	}
	var out strings.Builder
	var hdocs []heredoc
	dquote := false
	start := 0 // of the text after the last reference
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case c == '\\' && i+1 < len(line):
			out.WriteByte(c)
			i++
			c = line[i]
		case c == '"':
			dquote = !dquote
		case dquote && c != '!':
		case c == '\'':
			end := singleQuoteEnd(line, i)
			out.WriteString(line[i:end])
			i = end - 1
			continue
		case c == '#' && (i == 0 || strings.IndexByte(" \t\n;&()|<>", line[i-1]) >= 0):
			// Nothing expands in a comment.
			end := i + strings.IndexByte(line[i:]+"\n", '\n')
			out.WriteString(line[i:end])
			i = end - 1
			continue
		case c == '<' && strings.HasPrefix(line[i:], "<<"):
			// Nor in here-documents, which start on the next line.
			end := i + 2
			if strings.HasPrefix(line[end:], "<") {
				end++
			} else {
				var doc heredoc
				if doc, end = scanHeredoc(line, i); doc.delim != "" {
					hdocs = append(hdocs, doc)
				}
			}
			out.WriteString(line[i:end])
			i = end - 1
			continue
		case c == '\n' && len(hdocs) > 0:
			end := i + 1
			for _, doc := range hdocs {
				end = doc.end(line, end)
			}
			hdocs = nil
			out.WriteString(line[i:end])
			i = end - 1
			continue
		case c == '!' && h.expands(line[start:], i-start, dquote):
			text, n, printOnly, err := h.event(line[i:], dquote, out.String())
			if err != nil {
				return histResult{line: line}, err
			}
			out.WriteString(text)
			start = i + n
			i = start - 1
			res.changed = true
			res.printOnly = res.printOnly || printOnly
			continue
		}
		out.WriteByte(c)
	}
	res.line = out.String()
	return res, nil
}

// singleQuoteEnd returns the end of the single-quoted string at i, or that of
// $'...', in which \' doesn't end the string.
func singleQuoteEnd(s string, i int) int {
	ansiC := i > 0 && s[i-1] == '$'
	for i++; i < len(s); i++ {
		if s[i] == '\\' && ansiC {
			i++
		} else if s[i] == '\'' {
			return i + 1
		}
	}
	return len(s)
}

type heredoc struct {
	delim string
	tabs  bool // <<-, which removes leading tabs
}

// scanHeredoc reads the << at i and its delimiter, returning where they end.
func scanHeredoc(s string, i int) (doc heredoc, end int) {
	i += 2
	if strings.HasPrefix(s[i:], "-") {
		doc.tabs = true
		i++
	}
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	end = i
	if i < len(s) && strings.IndexByte(" \t\n;&()|<>", s[i]) < 0 {
		end = history.WordEnd(s, i)
	}
	doc.delim, _ = unquotePartial(s[i:end])
	return doc, end
}

// end returns where the here-document ends whose text starts at i, or i if it
// isn't one, such as for the << in $((1<<2)).
func (doc heredoc) end(s string, i int) int {
	for start := i; start < len(s); {
		line, _, _ := strings.Cut(s[start:], "\n")
		start = min(start+len(line)+1, len(s))
		if doc.tabs {
			line = strings.TrimLeft(line, "\t")
		}
		if line == doc.delim {
			if start < len(s) {
				start-- // the newline may start another one
			}
			return start
		}
	}
	return i
}

// expands reports whether the ! at i starts a history reference. It doesn't
// in $!, ${!name}, [!a-z] and !(pattern), or before space, = and operators.
func (h *histExpander) expands(s string, i int, dquote bool) bool {
	if i+1 >= len(s) || strings.IndexByte(" \t\n\r=;&|()<>", s[i+1]) >= 0 {
		return false
	}
	rest := s[i+1:]
	return !(dquote && rest[0] == '"' ||
		i > 0 && s[i-1] == '$' ||
		i > 0 && s[i-1] == '[' && strings.Contains(rest, "]") ||
		i > 1 && s[i-2:i] == "${" && strings.Contains(rest, "}"))
}

func histError(ref, msg string) error { return errors.New(ref + ": " + msg) }

// event expands the history reference at the start of s, returning the text
// and how many bytes of s it used. before is the line so far, for !#.
func (h *histExpander) event(s string, dquote bool, before string) (text string, n int, printOnly bool, err error) {
	i := 1
	ok := true
	switch c := s[1]; {
	case strings.IndexByte(":$*%^", c) >= 0:
		// !$ and the like refer to the previous command.
		text, ok = h.nth(1)
	case c == '#':
		text = before
		i++
	case c == '!':
		text, ok = h.nth(1)
		i++
	case c >= '0' && c <= '9', c == '-' && len(s) > 2 && s[2] >= '0' && s[2] <= '9':
		i++
		num, end := parseDigits(s, i)
		if c != '-' {
			num, end = parseDigits(s, 1)
		}
		i = end
		if c == '-' {
			text, ok = h.nth(num)
		} else {
			var e history.Entry
			e, ok = h.hist.Get(context.Background(), int64(num))
			text = e.Command
		}
	case c == '?':
		what := s[2:]
		if end := strings.IndexAny(what, "?\n"); end >= 0 {
			what = what[:end]
		}
		i += 1 + len(what)
		if i < len(s) && s[i] == '?' {
			i++
		}
		if what == "" {
			what = h.search
		}
		at := -1
		if what != "" {
			text, ok = h.find(func(cmd string) bool { at = strings.Index(cmd, what); return at >= 0 })
		}
		if ok = ok && at >= 0; ok {
			h.search, h.match = what, wordAround(text, at)
		}
	default:
		delims := " \t\n\r:;&|()<>^$*%"
		if dquote {
			delims += `"`
		}
		for i < len(s) && strings.IndexByte(delims, s[i]) < 0 && !(s[i] == '-' && i > 1) {
			i++
		}
		prefix := s[1:i]
		text, ok = h.find(func(cmd string) bool { return prefix != "" && strings.HasPrefix(cmd, prefix) })
	}
	if !ok {
		return "", 0, false, histError(s[:i], "event not found")
	}

	if text, i, err = h.selectWords(s, i, text); err != nil {
		return "", 0, false, err
	}
	start, quote, global, byWords := i, byte(0), false, false
	for i < len(s) && s[i] == ':' {
		mod := byte(0)
		if i+1 < len(s) {
			mod = s[i+1]
		}
		if mod == 'g' || mod == 'a' || mod == 'G' {
			global, byWords = global || mod != 'G', byWords || mod == 'G'
			i++
			mod = 0
			if i+1 < len(s) {
				mod = s[i+1]
			}
		}
		i += 2
		switch mod {
		case 'h':
			if k := strings.LastIndexByte(text, '/'); k >= 0 {
				text = text[:k]
			}
		case 't':
			text = text[strings.LastIndexByte(text, '/')+1:]
		case 'r':
			if k := strings.LastIndexByte(text, '.'); k >= 0 {
				text = text[:k]
			}
		case 'e':
			if k := strings.LastIndexByte(text, '.'); k >= 0 {
				text = text[k:]
			}
		case 'p':
			printOnly = true
		case 'q', 'x':
			quote = mod
		case 's', '&':
			if mod == 's' {
				if i >= len(s) {
					break
				}
				i = h.parseSubst(s, i)
			}
			if h.old == "" {
				return "", 0, false, histError(s[start:i], "no previous substitution")
			}
			if text, ok = h.substitute(text, global, byWords); !ok {
				return "", 0, false, histError(s[start:i], "substitution failed")
			}
			global = false
		default:
			end := min(i, len(s))
			return "", 0, false, histError(s[min(i-1, end):end], "unrecognized history modifier")
		}
	}
	switch quote {
	case 'q':
		text = "'" + strings.ReplaceAll(text, "'", `'\''`) + "'"
	case 'x':
		text = "'" + strings.NewReplacer("'", `'\''`, " ", "' '", "\t", "'\t'", "\n", "'\n'").Replace(text) + "'"
	}
	return text, i, printOnly, nil
}

// find returns the newest command for which match returns true.
func (h *histExpander) find(match func(cmd string) bool) (found string, ok bool) {
	h.hist.Previous(func(e history.Entry) bool {
		found, ok = e.Command, match(e.Command)
		return !ok
	})
	return found, ok
}

// nth returns the nth last command.
func (h *histExpander) nth(n int) (string, bool) {
	return h.find(func(string) bool { n--; return n == 0 })
}

func parseDigits(s string, i int) (n, end int) {
	for ; i < len(s) && s[i] >= '0' && s[i] <= '9'; i++ {
		n = min(n*10+int(s[i]-'0'), 1<<40)
	}
	return n, i
}

// wordAround returns the word of a command which has something at an offset.
func wordAround(cmd string, at int) string {
	end := 0
	for _, w := range history.Words(cmd) {
		start := end + strings.Index(cmd[end:], w)
		if end = start + len(w); at < end {
			return w
		}
	}
	return ""
}

// selectWords applies the word designator at s[i:], if there is one, like :0,
// :2, $, ^, *, :1-3 or :2*. It returns the words and where the designator ends.
func (h *histExpander) selectWords(s string, i int, cmd string) (string, int, error) {
	start := i
	colon := i < len(s) && s[i] == ':'
	if colon {
		i++
	}
	at := func(i int) byte {
		if i < len(s) {
			return s[i]
		}
		return 0
	}
	digit := func(c byte) bool { return c >= '0' && c <= '9' }
	words := history.Words(cmd)
	last := len(words) - 1
	var a, b int
	switch c := at(i); {
	case c == '%':
		return h.match, i + 1, nil
	case c == '*':
		return strings.Join(words[min(1, len(words)):], " "), i + 1, nil
	case c == '$':
		a, b = last, last
		i++
	case c == '-' || c == '^' || colon && digit(c):
		if c == '^' {
			a = 1
			i++
		} else {
			a, i = parseDigits(s, i)
		}
		switch at(i) {
		case '*':
			b = last
			i++
		case '^':
			b = 1
			i++
		case '-':
			i++
			switch c := at(i); {
			case digit(c):
				b, i = parseDigits(s, i)
			case c == '$':
				b = last
				i++
			case c == '^':
				b = 1
				i++
			default:
				b = last - 1 // like bash, "x-" leaves out the last word
			}
		default:
			b = a
		}
	default:
		return cmd, start, nil
	}
	if a < 0 || a > last || b > last || a > b+1 {
		return "", i, histError(s[start:i], "bad word specifier")
	}
	return strings.Join(words[a:b+1], " "), i, nil
}

// parseSubst reads the /old/new/ of a substitution at s[i:], which may use any
// delimiter and leave out the last one, and returns where it ends.
func (h *histExpander) parseSubst(s string, i int) int {
	r := []rune(s[i:])
	delim, n := r[0], 1
	pattern := func() string {
		var b strings.Builder
		for ; n < len(r) && r[n] != delim; n++ {
			if r[n] == '\\' && n+1 < len(r) && r[n+1] == delim {
				n++
			}
			b.WriteRune(r[n])
		}
		n = min(n+1, len(r))
		return b.String()
	}
	if old := pattern(); old != "" {
		h.old = old
	} else if h.old == "" {
		h.old = h.search
	}
	// & is the old text, and \& an ampersand.
	h.new = strings.NewReplacer(`\&`, "&", "&", h.old).Replace(pattern())
	return i + len(string(r[:n]))
}

// substitute replaces the first occurrence in text, all, or the first in each
// word. It reports whether there was one.
func (h *histExpander) substitute(text string, global, byWords bool) (string, bool) {
	if !strings.Contains(text, h.old) {
		return "", false
	}
	switch {
	case global:
		return strings.ReplaceAll(text, h.old, h.new), true
	case !byWords:
		return strings.Replace(text, h.old, h.new, 1), true
	}
	var b strings.Builder
	for i := 0; i < len(text); {
		end := i + 1
		if strings.IndexByte(" \t\n", text[i]) < 0 {
			end = history.WordEnd(text, i)
		}
		b.WriteString(strings.Replace(text[i:end], h.old, h.new, 1))
		i = end
	}
	return b.String(), true
}
