package shell

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/syntax"

	"github.com/bn4t/bsh/internal/editor"
	"github.com/bn4t/bsh/internal/history"
)

// wordAt describes the shell word being completed.
type wordAt struct {
	start   int      // rune offset of the word in the line
	raw     string   // the word as typed, up to the cursor
	text    string   // the word with quotes and escapes removed
	quote   rune     // open quote character, if the word is inside one
	cmdPos  bool     // the word is in command position
	command string   // the command this word is an argument of
	args    []string // the command's arguments before this word
}

// currentWord finds the word that ends at the cursor.
func currentWord(rs []rune) wordAt {
	w := wordAt{cmdPos: true}
	cmdPos, afterRedirect := true, false
	command := ""
	var args []string
	i := 0
	for i < len(rs) {
		c := rs[i]
		switch {
		case isSpace(c) || c == '\n':
			if c == '\n' {
				cmdPos = true
			}
			i++
		case isOpChar(c):
			j := i + 1
			for j < len(rs) && isOpChar(rs[j]) && rs[j] != '(' && rs[j] != ')' {
				j++
			}
			if strings.ContainsAny(string(rs[i:j]), "<>") {
				afterRedirect = true
			} else {
				cmdPos, command, args = true, "", nil
			}
			i = j
		default:
			j := scanWord(rs, i)
			if j >= len(rs) {
				// This is the word under the cursor.
				w.start = i
				w.raw = string(rs[i:])
				w.cmdPos = cmdPos && !afterRedirect
				w.command = command
				w.args = args
				w.text, w.quote = unquotePartial(w.raw)
				return w
			}
			word := string(rs[i:j])
			switch {
			case afterRedirect:
				afterRedirect = false
			case cmdPos && shellKeywords[word]:
				cmdPos = cmdAfterKeyword[word]
			case cmdPos && isAssignment(word):
			case cmdPos:
				cmdPos, command = false, word
			default:
				text, _ := unquotePartial(word)
				args = append(args, text)
			}
			i = j
		}
	}
	// Cursor after whitespace or an operator: completing an empty word.
	w.start = len(rs)
	w.cmdPos = cmdPos && !afterRedirect
	w.command = command
	w.args = args
	return w
}

// unquotePartial removes quoting from a possibly unterminated word and
// reports the quote that is still open.
func unquotePartial(s string) (string, rune) {
	var b strings.Builder
	var quote rune
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		c := rs[i]
		switch {
		case quote == 0 && (c == '\'' || c == '"'):
			quote = c
		case quote != 0 && c == quote:
			quote = 0
		case c == '\\' && quote != '\'' && i+1 < len(rs):
			i++
			b.WriteRune(rs[i])
		default:
			b.WriteRune(c)
		}
	}
	return b.String(), quote
}

// quoteWord escapes s for use as a shell word, inside quote if open.
func quoteWord(s string, quote rune) string {
	special := " \t'\"\\$`&|;<>()*?[]{}!#~"
	switch {
	case quote == '\'':
		return "'" + strings.ReplaceAll(s, "'", `'\''`)
	case quote == '"':
		special = "\\\"$`"
	case strings.ContainsFunc(s, unicode.IsControl):
		// A backslash before a newline would remove both.
		if q, err := syntax.Quote(s, syntax.LangBash); err == nil {
			return q
		}
	}
	if !strings.ContainsAny(s, special) && quote == 0 {
		return s
	}
	var b strings.Builder
	if quote != 0 {
		b.WriteRune(quote)
	}
	for _, r := range s {
		if strings.ContainsRune(special, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// complete is the editor's completion callback.
func (sh *Shell) complete(line string, cursor int) editor.Completion {
	rs := []rune(line)
	if cursor > len(rs) {
		cursor = len(rs)
	}
	w := currentWord(rs[:cursor])
	comp := editor.Completion{Start: w.start, End: cursor}

	if i, ok := variableAt(w); ok {
		comp.Start += len([]rune(w.raw[:i]))
		comp.Candidates = sh.completeVars(w.raw[i:])
		return comp
	}
	switch {
	case w.cmdPos && isAssignment(w.raw):
		comp.Start, comp.Candidates = sh.completePath(w, false, 0)
	case w.cmdPos && !strings.ContainsRune(w.text, '/') && !strings.HasPrefix(w.text, "~"):
		if comp.Candidates = sh.completeCommands(w.text); len(comp.Candidates) == 0 {
			comp.Start, comp.Candidates = sh.completePath(w, true, 0)
		}
	default:
		if cands, ok := sh.completeWithSpec(w, line, cursor); ok {
			comp.Candidates = cands
			break
		}
		if cands, ok := sh.completeArgs(w); ok {
			comp.Candidates = cands
			break
		}
		dirsOnly := w.command == "cd" || w.command == "pushd" || w.command == "rmdir"
		comp.Start, comp.Candidates = sh.completePath(w, dirsOnly, 0)
	}
	return comp
}

// variableAt returns where a variable starts whose name is being typed.
func variableAt(w wordAt) (int, bool) {
	i := strings.LastIndexByte(w.raw, '$')
	if i < 0 || w.quote == '\'' {
		return 0, false
	}
	escapes := i - len(strings.TrimRight(w.raw[:i], `\`))
	name := strings.TrimPrefix(w.raw[i+1:], "{")
	return i, escapes%2 == 0 && strings.IndexFunc(name, func(r rune) bool { return !isNameRune(r) }) < 0
}

func (sh *Shell) completeCommands(prefix string) []editor.Candidate {
	seen := map[string]bool{}
	var names []string
	add := func(n string) {
		if strings.HasPrefix(n, prefix) && !seen[n] && !strings.HasPrefix(n, "__bsh") {
			seen[n] = true
			names = append(names, n)
		}
	}
	for _, a := range sh.runner.Aliases() {
		add(a)
	}
	for f := range sh.runner.Funcs {
		add(f)
	}
	for _, b := range builtinNames {
		add(b)
	}
	sh.cmdCache.find(sh.getVar("PATH"), prefix, nil, add)
	sort.Strings(names)
	out := make([]editor.Candidate, len(names))
	for i, n := range names {
		out[i] = editor.Candidate{Value: quoteWord(n, 0), Display: n, Suffix: " "}
	}
	return out
}

var builtinNames = []string{
	"alias", "bg", "cd", "command", "false", "fg", "getopts", "hash", "jobs",
	"kill", "pwd", "read", "true", "umask", "unalias", "wait", "break",
	"continue", "eval", "exec", "exit", "export", "readonly", "return", "set",
	"shift", "trap", "unset", "source", "builtin", "declare", "typeset",
	"dirs", "history", "let", "local", "logout", "mapfile", "readarray",
	"popd", "pushd", "shopt", "type", "echo", "printf", "test",
}

func (sh *Shell) completeVars(raw string) []editor.Candidate {
	prefix, open, close := strings.TrimPrefix(raw, "$"), "$", ""
	if strings.HasPrefix(prefix, "{") {
		prefix, open, close = prefix[1:], "${", "}"
	}
	seen := map[string]bool{}
	var names []string
	addVar := func(name string, vr expand.Variable) bool {
		if vr.IsSet() && strings.HasPrefix(name, prefix) && !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
		return true
	}
	for name, vr := range sh.runner.Vars {
		addVar(name, vr)
	}
	sh.runner.Env.Each(func(name string, vr expand.Variable) bool {
		if _, shadowed := sh.runner.Vars[name]; shadowed {
			return true // the shell variable (possibly unset) wins
		}
		return addVar(name, vr)
	})
	sort.Strings(names)
	out := make([]editor.Candidate, len(names))
	for i, n := range names {
		out[i] = editor.Candidate{Value: open + n + close, Display: n, Suffix: ""}
	}
	return out
}

// completePath completes a file name, and says where in the line it starts:
// like in bash, one can also follow a = or : in the word.
func (sh *Shell) completePath(w wordAt, dirsOnly bool, limit int) (start int, cands []editor.Candidate) {
	cands = sh.findFiles(w, dirsOnly, limit)
	if len(cands) > 0 {
		return w.start, cands
	}
	after := 0
	for i := 0; i < len(w.raw); i++ {
		switch w.raw[i] {
		case '\\':
			i++
		case '\'', '"':
			quote := w.raw[i]
			for i++; i < len(w.raw) && w.raw[i] != quote; i++ {
				if w.raw[i] == '\\' && quote == '"' {
					i++
				}
			}
		case '=', ':':
			after = i + 1
		}
	}
	if after == 0 {
		return w.start, nil
	}
	w.start += len([]rune(w.raw[:after]))
	w.raw = w.raw[after:]
	w.text, w.quote = unquotePartial(w.raw)
	return w.start, sh.findFiles(w, dirsOnly, limit)
}

func (sh *Shell) completeFiles(w wordAt, dirsOnly bool) []editor.Candidate {
	return sh.findFiles(w, dirsOnly, 0)
}

// findFiles returns the files a word may be the start of, or just some if there
// are more than limit.
func (sh *Shell) findFiles(w wordAt, dirsOnly bool, limit int) []editor.Candidate {
	if w.raw == "~" {
		// Complete "~" to the home directory itself.
		return []editor.Candidate{{Value: "~/", Display: "~/"}}
	}
	filePrefix := w.text[strings.LastIndexByte(w.text, '/')+1:]
	typedDir := w.raw[:strings.LastIndexByte(w.raw, '/')+1]
	listDir, ok := sh.expandDir(typedDir)
	if !ok {
		return nil
	}
	if !filepath.IsAbs(listDir) {
		listDir = filepath.Join(sh.runner.Dir, listDir)
	}
	_, dirQuote := unquotePartial(typedDir)

	sh.files.mu.Lock()
	defer sh.files.mu.Unlock()
	var out []editor.Candidate
	for _, e := range withPrefix(sh.files.list(listDir), filePrefix) {
		if strings.HasPrefix(e.name, ".") && !strings.HasPrefix(filePrefix, ".") {
			continue
		}
		isDir := e.typ.IsDir()
		if e.typ&os.ModeSymlink != 0 {
			if fi, err := os.Stat(filepath.Join(listDir, e.name)); err == nil {
				isDir = fi.IsDir()
			}
		}
		if dirsOnly && !isDir {
			continue
		}
		quote := w.quote
		if quote == '"' && dirQuote == 0 && strings.Contains(e.name, "!") {
			quote = 0 // history expansion works in double quotes
		}
		c := editor.Candidate{Value: quoteWord(e.name, quote), Display: e.name}
		if dirQuote != 0 {
			c.Value = strings.TrimPrefix(c.Value, string(dirQuote)) // already open
		}
		c.Value = typedDir + c.Value // exactly as typed, like ~/
		switch {
		case isDir:
			c.Value += "/"
			c.Display += "/"
		case quote != 0:
			c.Suffix = string(quote) + " "
		default:
			c.Suffix = " "
		}
		if out = append(out, c); len(out) == limit {
			break
		}
	}
	slices.SortFunc(out, func(a, b editor.Candidate) int { return strings.Compare(a.Display, b.Display) })
	return out
}

// expandDir returns the directory which part of a word refers to. It fails if
// that takes running a command.
func (sh *Shell) expandDir(raw string) (string, bool) {
	var b strings.Builder
	if raw == "~" || strings.HasPrefix(raw, "~/") {
		b.WriteString(sh.home())
		raw = raw[1:]
	}
	quote := byte(0)
	for i := 0; i < len(raw); i++ {
		switch c := raw[i]; {
		case quote == 0 && (c == '\'' || c == '"'):
			quote = c
		case quote != 0 && c == quote:
			quote = 0
		case c == '\\' && quote != '\'' && i+1 < len(raw):
			i++
			b.WriteByte(raw[i])
		case c == '`' && quote != '\'':
			return "", false
		case c == '$' && quote != '\'':
			name := strings.TrimPrefix(raw[i+1:], "{")
			braces := len(raw) - i - 1 - len(name)
			n := strings.IndexFunc(name, func(r rune) bool { return !isNameRune(r) })
			if n <= 0 || braces > 0 && name[n] != '}' {
				return "", false
			}
			b.WriteString(sh.getVar(name[:n]))
			i += n + 2*braces
		default:
			b.WriteByte(c)
		}
	}
	return b.String(), true
}

// historyAdapter exposes the store to the editor with the shell's context.
type historyAdapter struct {
	sh *Shell
}

func (sh *Shell) editorHistory() editor.History {
	if sh.hist == nil {
		return nil
	}
	return historyAdapter{sh}
}

func (h historyAdapter) ctx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 500*time.Millisecond)
}

func (h historyAdapter) Suggest(prefix string) (string, bool) {
	ctx, cancel := h.ctx()
	defer cancel()
	return h.sh.hist.Suggest(ctx, prefix, h.sh.runner.Dir)
}

func (h historyAdapter) PrefixMatches(prefix string, limit int) []string {
	ctx, cancel := h.ctx()
	defer cancel()
	res, _ := h.sh.hist.PrefixMatches(ctx, prefix, limit)
	return res
}

func (h historyAdapter) Search(query string, scope history.Scope, limit int) []history.Entry {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	res, _ := h.sh.hist.Search(ctx, history.Query{
		Text:    query,
		Scope:   scope,
		Cwd:     h.sh.runner.Dir,
		Session: h.sh.hist.Session,
		Limit:   limit,
		Dedupe:  true,
	})
	return res
}
