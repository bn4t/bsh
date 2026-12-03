package shell

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/bn4t/bsh/internal/history"
)

// expandHistory performs bash's history expansion on an interactive line:
// !! (the previous command), !n, !-n, !prefix, !?text?, with word
// designators like !$, !^, !*, !!:2 and !!:1-3, modifiers :h :t :r :e,
// and ^old^new. It reports whether the line changed.
func (sh *Shell) expandHistory(line string) (string, bool, error) {
	if sh.hist == nil || !sh.runner.Option("histexpand") ||
		(!strings.Contains(line, "!") && !strings.HasPrefix(line, "^")) {
		return line, false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var recent []history.Entry
	loaded := false
	prev := func() []history.Entry {
		if !loaded {
			recent, _ = sh.hist.Search(ctx, history.Query{Limit: 2000})
			loaded = true
		}
		return recent
	}

	if strings.HasPrefix(line, "^") {
		// ^old^new^ is !!:s/old/new/.
		parts := strings.SplitN(line[1:], "^", 3)
		if len(parts) < 2 {
			return line, false, errors.New(line + ": substitution failed")
		}
		r := prev()
		if len(r) == 0 {
			return line, false, errors.New("!!: event not found")
		}
		last := r[0].Command
		if !strings.Contains(last, parts[0]) {
			return line, false, errors.New(":s" + line + ": substitution failed")
		}
		out := strings.Replace(last, parts[0], parts[1], 1)
		if len(parts) == 3 {
			out += parts[2]
		}
		return out, true, nil
	}

	var b strings.Builder
	changed := false
	var quote byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			}
			b.WriteByte(c)
			continue
		case c == '\\' && i+1 < len(line):
			b.WriteByte(c)
			i++
			b.WriteByte(line[i])
			continue
		case c == '\'' && quote == 0:
			quote = '\''
		case c == '"':
			if quote == '"' {
				quote = 0
			} else if quote == 0 {
				quote = '"'
			}
		}
		if c != '!' || i+1 >= len(line) || strings.IndexByte(" \t\n=(;&|)<>'\"", line[i+1]) >= 0 ||
			(i > 0 && line[i-1] == '$') || (i > 1 && line[i-1] == '{' && line[i-2] == '$') {
			// Not a history reference: $!, ${!name}, a lone !, or ! before
			// an operator.
			b.WriteByte(c)
			continue
		}
		out, n, err := expandEvent(line[i:], prev)
		if err != nil {
			return line, false, err
		}
		b.WriteString(out)
		i += n - 1
		changed = true
	}
	return b.String(), changed, nil
}

// expandEvent expands the history reference at the start of s, returning
// the text and how many bytes of s it used.
func expandEvent(s string, prev func() []history.Entry) (string, int, error) {
	i := 1 // after the !
	var event string
	var err error
	find := func(pred func(string) bool) (string, error) {
		for _, e := range prev() {
			if pred(e.Command) {
				return e.Command, nil
			}
		}
		return "", errors.New(s[:i] + ": event not found")
	}
	nth := func(n int) (string, error) {
		r := prev()
		if n < 1 || n > len(r) {
			return "", errors.New(s[:i] + ": event not found")
		}
		return r[n-1].Command, nil
	}
	designator := ""
	switch c := s[i]; {
	case c == '!':
		i++
		event, err = nth(1)
	case c == '$' || c == '^' || c == '*' || c == ':':
		// !$ and friends refer to the previous command.
		event, err = nth(1)
		if c != ':' {
			designator = string(c)
			i++
		}
	case c == '-' || (c >= '0' && c <= '9'):
		j := i + 1
		for j < len(s) && s[j] >= '0' && s[j] <= '9' {
			j++
		}
		n, convErr := strconv.Atoi(s[i:j])
		i = j
		if convErr != nil {
			return "", 0, errors.New(s[:i] + ": event not found")
		}
		if n < 0 {
			event, err = nth(-n)
		} else {
			event, err = findByID(prev, int64(n), s[:i])
		}
	case c == '?':
		end := strings.IndexByte(s[i+1:], '?')
		var text string
		if end < 0 {
			text, i = s[i+1:], len(s)
		} else {
			text, i = s[i+1:i+1+end], i+2+end
		}
		event, err = find(func(cmd string) bool { return strings.Contains(cmd, text) })
	default:
		j := i
		for j < len(s) && strings.IndexByte(" \t\n:;&|()<>\"'", s[j]) < 0 {
			j++
		}
		prefix := s[i:j]
		i = j
		event, err = find(func(cmd string) bool { return strings.HasPrefix(cmd, prefix) })
	}
	if err != nil {
		return "", 0, err
	}
	if designator == "" && i < len(s) && s[i] == ':' && i+1 < len(s) && strings.IndexByte("0123456789^$*-", s[i+1]) >= 0 {
		j := i + 1
		for j < len(s) && strings.IndexByte("0123456789^$*-", s[j]) >= 0 {
			j++
		}
		designator, i = s[i+1:j], j
	}
	out := event
	if designator != "" {
		if out, err = selectWords(event, designator); err != nil {
			return "", 0, errors.New(s[:i] + ": bad word specifier")
		}
	}
	// Modifiers: :h head, :t tail, :r remove suffix, :e suffix only, :p (ignored).
	for i+1 < len(s) && s[i] == ':' && strings.IndexByte("htrep", s[i+1]) >= 0 {
		switch s[i+1] {
		case 'h':
			if k := strings.LastIndexByte(out, '/'); k > 0 {
				out = out[:k]
			}
		case 't':
			if k := strings.LastIndexByte(out, '/'); k >= 0 {
				out = out[k+1:]
			}
		case 'r':
			if k := strings.LastIndexByte(out, '.'); k > strings.LastIndexByte(out, '/') {
				out = out[:k]
			}
		case 'e':
			if k := strings.LastIndexByte(out, '.'); k > strings.LastIndexByte(out, '/') {
				out = out[k+1:]
			}
		}
		i += 2
	}
	return out, i, nil
}

func findByID(prev func() []history.Entry, id int64, ref string) (string, error) {
	for _, e := range prev() {
		if e.ID == id {
			return e.Command, nil
		}
	}
	return "", errors.New(ref + ": event not found")
}

// selectWords applies a word designator like 0, 2, $, ^, *, 1-3 or 2*.
func selectWords(cmd, des string) (string, error) {
	words := splitHistWords(cmd)
	last := len(words) - 1
	index := func(s string) (int, error) {
		switch s {
		case "^":
			return 1, nil
		case "$":
			return last, nil
		case "":
			return 0, nil
		}
		return strconv.Atoi(s)
	}
	pick := func(a, b int) (string, error) {
		if a < 0 || b > last || a > b+1 {
			return "", errors.New("bad word specifier")
		}
		if a > b {
			return "", nil
		}
		return strings.Join(words[a:b+1], " "), nil
	}
	switch {
	case des == "*":
		return pick(1, last)
	case strings.HasSuffix(des, "*"):
		a, err := index(strings.TrimSuffix(des, "*"))
		if err != nil {
			return "", err
		}
		return pick(a, last)
	case strings.Contains(des[1:], "-"):
		k := strings.Index(des[1:], "-") + 1
		a, err := index(des[:k])
		if err != nil {
			return "", err
		}
		b := last
		if des[k+1:] != "" {
			if b, err = index(des[k+1:]); err != nil {
				return "", err
			}
		} else {
			b = last - 1 // like bash, "x-" omits the last word
		}
		return pick(a, b)
	case strings.HasPrefix(des, "-"):
		b, err := index(des[1:])
		if err != nil {
			return "", err
		}
		return pick(0, b)
	}
	n, err := index(des)
	if err != nil {
		return "", err
	}
	return pick(n, n)
}

// splitHistWords splits a command into words the way history expansion
// does: quoted strings stay whole, and operators are words of their own.
func splitHistWords(line string) []string {
	var words []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			words = append(words, cur.String())
			cur.Reset()
		}
	}
	var quote byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case quote != 0:
			cur.WriteByte(c)
			if c == quote {
				quote = 0
			} else if c == '\\' && quote == '"' && i+1 < len(line) {
				i++
				cur.WriteByte(line[i])
			}
		case c == '\'' || c == '"':
			quote = c
			cur.WriteByte(c)
		case c == '\\' && i+1 < len(line):
			cur.WriteByte(c)
			i++
			cur.WriteByte(line[i])
		case c == ' ' || c == '\t' || c == '\n':
			flush()
		case strings.IndexByte("|&;<>()", c) >= 0:
			flush()
			j := i + 1
			for j < len(line) && strings.IndexByte("|&;<>", line[j]) >= 0 && j-i < 3 {
				j++
			}
			words = append(words, line[i:j])
			i = j - 1
		default:
			cur.WriteByte(c)
		}
	}
	flush()
	return words
}
