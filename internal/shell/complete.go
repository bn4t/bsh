package shell

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bn4t/bsh/internal/sh/expand"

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
	switch quote {
	case '\'':
		return "'" + strings.ReplaceAll(s, "'", `'\''`)
	case '"':
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`").Replace(s)
	}
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune(" \t\n'\"\\$`&|;<>()*?[]{}!#~", r) {
			b.WriteRune('\\')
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

	switch {
	case strings.HasPrefix(w.raw, "$") && w.quote != '\'':
		comp.Candidates = sh.completeVars(w.raw)
	case w.cmdPos && !strings.ContainsRune(w.text, '/') && !strings.HasPrefix(w.text, "~"):
		comp.Candidates = sh.completeCommands(w.text)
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
		comp.Candidates = sh.completeFiles(w, dirsOnly)
	}
	return comp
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
	for _, n := range sh.cmdCache.all(sh.getVar("PATH")) {
		add(n)
	}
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

func (sh *Shell) completeFiles(w wordAt, dirsOnly bool) []editor.Candidate {
	text := w.text
	dirPart, filePrefix := "", text
	if i := strings.LastIndexByte(text, '/'); i >= 0 {
		dirPart, filePrefix = text[:i+1], text[i+1:]
	}
	listDir := expandTilde(dirPart)
	if text == "~" {
		// Complete "~" to the home directory itself.
		return []editor.Candidate{{Value: "~/", Display: "~/"}}
	}
	if listDir == "" {
		listDir = "."
	}
	if !filepath.IsAbs(listDir) {
		listDir = filepath.Join(sh.runner.Dir, listDir)
	}
	entries, err := os.ReadDir(listDir)
	if err != nil {
		return nil
	}
	var out []editor.Candidate
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, filePrefix) {
			continue
		}
		if strings.HasPrefix(name, ".") && !strings.HasPrefix(filePrefix, ".") {
			continue
		}
		isDir := e.IsDir()
		if e.Type()&os.ModeSymlink != 0 {
			if fi, err := os.Stat(filepath.Join(listDir, name)); err == nil {
				isDir = fi.IsDir()
			}
		}
		if dirsOnly && !isDir {
			continue
		}
		c := editor.Candidate{Display: name}
		// Keep the directory part exactly as typed (e.g. "~/").
		typedDir := ""
		if i := strings.LastIndexByte(w.raw, '/'); i >= 0 {
			typedDir = w.raw[:i+1]
		}
		if w.quote != 0 && !strings.ContainsRune(typedDir, w.quote) {
			// The quote opens in the file part; re-quote the whole word.
			c.Value = quoteWord(dirPart+name, w.quote)
		} else if w.quote != 0 {
			c.Value = typedDir + strings.TrimPrefix(quoteWord(name, w.quote), string(w.quote))
		} else {
			c.Value = typedDir + quoteWord(name, 0)
		}
		if isDir {
			c.Value += "/"
			c.Display += "/"
		} else {
			if w.quote != 0 {
				c.Suffix = string(w.quote) + " "
			} else {
				c.Suffix = " "
			}
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Display < out[j].Display })
	return out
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
