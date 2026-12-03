package shell

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bn4t/bsh/internal/sh/interp"
)

// SGR color codes used by the highlighter. Styling is done by hand rather
// than with lipgloss so that widths and newlines are preserved exactly.
const (
	hlCommand  = "32"   // green: command that exists
	hlMissing  = "31"   // red: unknown command
	hlKeyword  = "35;1" // bold magenta: if, then, for, ...
	hlOperator = "35"   // magenta: | && ; > ...
	hlString   = "33"   // yellow: quoted strings
	hlVar      = "36"   // cyan: $vars, $(...)
	hlComment  = "90"   // gray: # comments
	hlAssign   = "34"   // blue: NAME= in assignments
	hlOption   = "37"   // white-ish: -flags
	hlPath     = "4"    // underlined: an existing file
)

func paint(code, s string) string {
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "\n") {
		return "\x1b[" + code + "m" + s + "\x1b[0m"
	}
	parts := strings.Split(s, "\n")
	for i, p := range parts {
		if p != "" {
			parts[i] = "\x1b[" + code + "m" + p + "\x1b[0m"
		}
	}
	return strings.Join(parts, "\n")
}

var shellKeywords = map[string]bool{
	"if": true, "then": true, "else": true, "elif": true, "fi": true,
	"for": true, "while": true, "until": true, "do": true, "done": true,
	"case": true, "esac": true, "in": true, "function": true, "select": true,
	"time": true, "{": true, "}": true, "[[": true, "]]": true, "!": true,
	"coproc": true,
}

// Keywords after which the next word is again in command position.
var cmdAfterKeyword = map[string]bool{
	"if": true, "then": true, "else": true, "elif": true, "while": true,
	"until": true, "do": true, "time": true, "{": true, "!": true,
}

func isOpChar(c rune) bool {
	return c == '|' || c == '&' || c == ';' || c == '(' || c == ')' || c == '<' || c == '>'
}

func isSpace(c rune) bool { return c == ' ' || c == '\t' }

// highlight colors a command line: fish-style green/red command names,
// strings, variables, operators and comments.
func (sh *Shell) highlight(line string) string {
	rs := []rune(line)
	var b strings.Builder
	cmdPos := true
	afterRedirect := false
	i := 0
	for i < len(rs) {
		c := rs[i]
		switch {
		case c == '\n':
			b.WriteRune(c)
			cmdPos = true
			i++
		case isSpace(c):
			b.WriteRune(c)
			i++
		case c == '#':
			j := i
			for j < len(rs) && rs[j] != '\n' {
				j++
			}
			b.WriteString(paint(hlComment, string(rs[i:j])))
			i = j
		case isOpChar(c):
			j := i + 1
			for j < len(rs) && isOpChar(rs[j]) && rs[j] != '(' && rs[j] != ')' && j-i < 3 {
				j++
			}
			op := string(rs[i:j])
			b.WriteString(paint(hlOperator, op))
			if strings.ContainsAny(op, "<>") {
				afterRedirect = true
			} else {
				cmdPos = true
			}
			i = j
		default:
			j := scanWord(rs, i)
			word := string(rs[i:j])
			// fd-prefixed redirection, like 2> or 2>&1.
			if j < len(rs) && (rs[j] == '>' || rs[j] == '<') && isDigits(word) {
				b.WriteString(paint(hlOperator, word))
				i = j
				continue
			}
			switch {
			case afterRedirect:
				b.WriteString(sh.paintWord(word, sh.pathStyle(word)))
				afterRedirect = false
			case cmdPos && shellKeywords[word]:
				b.WriteString(paint(hlKeyword, word))
				cmdPos = cmdAfterKeyword[word]
			case cmdPos && isAssignment(word):
				eq := strings.IndexByte(word, '=')
				b.WriteString(paint(hlAssign, word[:eq+1]))
				b.WriteString(sh.paintWord(word[eq+1:], ""))
				// still in command position: FOO=bar cmd
			case cmdPos:
				code := hlMissing
				if sh.commandExists(word) {
					code = hlCommand
				}
				if strings.ContainsAny(word, `$'"`+"`") {
					code = ""
				}
				b.WriteString(sh.paintWord(word, code))
				cmdPos = false
			case word == "]]" || word == "}" || word == "in" || word == "do" || word == "then":
				b.WriteString(paint(hlKeyword, word))
				cmdPos = cmdAfterKeyword[word]
			case strings.HasPrefix(word, "-"):
				b.WriteString(sh.paintWord(word, hlOption))
			default:
				b.WriteString(sh.paintWord(word, sh.pathStyle(word)))
			}
			i = j
		}
	}
	return b.String()
}

// scanWord returns the end of the shell word starting at i, skipping over
// quotes, escapes and $(...) / ${...} groups.
func scanWord(rs []rune, i int) int {
	for i < len(rs) {
		c := rs[i]
		switch {
		case isSpace(c) || c == '\n' || isOpChar(c):
			return i
		case c == '\\':
			i += 2
		case c == '\'':
			i = skipSingle(rs, i)
		case c == '"':
			i = skipDouble(rs, i)
		case c == '$' && i+1 < len(rs) && (rs[i+1] == '(' || rs[i+1] == '{'):
			i = skipGroup(rs, i+1)
		case c == '`':
			i = skipBacktick(rs, i)
		default:
			i++
		}
	}
	return min(i, len(rs))
}

func skipSingle(rs []rune, i int) int {
	for i++; i < len(rs) && rs[i] != '\''; i++ {
	}
	return min(i+1, len(rs))
}

func skipDouble(rs []rune, i int) int {
	for i++; i < len(rs) && rs[i] != '"'; i++ {
		if rs[i] == '\\' {
			i++
		} else if rs[i] == '$' && i+1 < len(rs) && (rs[i+1] == '(' || rs[i+1] == '{') {
			i = skipGroup(rs, i+1) - 1
		}
	}
	return min(i+1, len(rs))
}

func skipBacktick(rs []rune, i int) int {
	for i++; i < len(rs) && rs[i] != '`'; i++ {
		if rs[i] == '\\' {
			i++
		}
	}
	return min(i+1, len(rs))
}

// skipGroup skips a balanced ( ) or { } group starting at rs[i].
func skipGroup(rs []rune, i int) int {
	open := rs[i]
	closeR := ')'
	if open == '{' {
		closeR = '}'
	}
	depth := 0
	for ; i < len(rs); i++ {
		switch rs[i] {
		case '\\':
			i++
		case '\'':
			i = skipSingle(rs, i) - 1
		case '"':
			i = skipDouble(rs, i) - 1
		case open:
			depth++
		case closeR:
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return len(rs)
}

// paintWord colors the quoted and variable parts of a word; plain parts get
// base (which may be "" for no color).
func (sh *Shell) paintWord(word, base string) string {
	rs := []rune(word)
	var b strings.Builder
	plain := func(s string) {
		if base != "" {
			b.WriteString(paint(base, s))
		} else {
			b.WriteString(s)
		}
	}
	start := 0
	flush := func(end int) {
		if end > start {
			plain(string(rs[start:end]))
		}
	}
	for i := 0; i < len(rs); {
		c := rs[i]
		switch {
		case c == '\\':
			i = min(i+2, len(rs))
		case c == '\'':
			flush(i)
			j := skipSingle(rs, i)
			b.WriteString(paint(hlString, string(rs[i:j])))
			i, start = j, j
		case c == '"':
			flush(i)
			j := skipDouble(rs, i)
			b.WriteString(paint(hlString, string(rs[i:j])))
			i, start = j, j
		case c == '`':
			flush(i)
			j := skipBacktick(rs, i)
			b.WriteString(paint(hlVar, string(rs[i:j])))
			i, start = j, j
		case c == '$' && i+1 < len(rs):
			flush(i)
			j := i + 1
			switch {
			case rs[j] == '(' || rs[j] == '{':
				j = skipGroup(rs, j)
			case rs[j] == '\'':
				j = skipSingle(rs, j)
			case strings.ContainsRune("?!#$@*-0123456789", rs[j]):
				j++ // special parameter: $?, $1, ...
			default:
				for j < len(rs) && isNameRune(rs[j]) {
					j++
				}
			}
			b.WriteString(paint(hlVar, string(rs[i:j])))
			i, start = j, j
		default:
			i++
		}
	}
	flush(len(rs))
	return b.String()
}

func isNameRune(r rune) bool {
	return r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func isAssignment(word string) bool {
	eq := strings.IndexByte(word, '=')
	if eq <= 0 {
		return false
	}
	name := strings.TrimSuffix(word[:eq], "+")
	if i := strings.IndexByte(name, '['); i > 0 && strings.HasSuffix(name, "]") {
		name = name[:i]
	}
	for i, r := range name {
		if !isNameRune(r) || (i == 0 && r >= '0' && r <= '9') {
			return false
		}
	}
	return name != ""
}

// commandExists reports whether name would run something.
func (sh *Shell) commandExists(name string) bool {
	if name == "" {
		return false
	}
	if strings.Contains(name, "/") {
		p := expandTilde(name)
		if !filepath.IsAbs(p) {
			p = filepath.Join(sh.runner.Dir, p)
		}
		fi, err := os.Stat(p)
		return err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0
	}
	if interp.IsBuiltin(name) || shellKeywords[name] || sh.isAlias(name) {
		return true
	}
	if _, ok := sh.runner.Funcs[name]; ok {
		return true
	}
	if sh.cmdCache.has(sh.getVar("PATH"), name) {
		return true
	}
	_, ok := sh.autocd(name)
	return ok
}

// autocd implements shopt -s autocd: a line that is just the name of a
// directory, and not of a command, changes to it.
func (sh *Shell) autocd(line string) (string, bool) {
	word := strings.TrimSpace(line)
	if word == "" || strings.ContainsAny(word, " \t\n;&|<>()$`'\"\\*?[{") || !sh.runner.Shopt("autocd") {
		return "", false
	}
	if !strings.Contains(word, "/") && word != "." && word != ".." {
		if interp.IsBuiltin(word) || shellKeywords[word] || sh.isAlias(word) ||
			sh.runner.Funcs[word] != nil || sh.cmdCache.has(sh.getVar("PATH"), word) {
			return "", false
		}
	}
	p := expandTilde(word)
	if !filepath.IsAbs(p) {
		p = filepath.Join(sh.runner.Dir, p)
	}
	if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
		return "", false
	}
	return word, true
}

func expandTilde(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		return home + p[1:]
	}
	return p
}

// commandCache caches the executables found in $PATH.
type commandCache struct {
	mu      sync.Mutex
	path    string
	built   time.Time
	names   map[string]bool
	sorted  []string
	missing map[string]time.Time
}

func (c *commandCache) refresh(path string) {
	if c.names != nil && c.path == path && time.Since(c.built) < time.Minute {
		return
	}
	names := map[string]bool{}
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			dir = "."
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if names[e.Name()] {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			if info.Mode()&os.ModeSymlink != 0 {
				if info, err = os.Stat(filepath.Join(dir, e.Name())); err != nil {
					continue
				}
			}
			if !info.IsDir() && info.Mode()&0o111 != 0 {
				names[e.Name()] = true
			}
		}
	}
	c.path, c.built, c.names, c.sorted = path, time.Now(), names, nil
	c.missing = map[string]time.Time{}
}

func (c *commandCache) has(path, name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refresh(path)
	if c.names[name] {
		return true
	}
	// A program may have been installed since the scan; check directly, but
	// not on every keystroke.
	if t, ok := c.missing[name]; ok && time.Since(t) < 5*time.Second {
		return false
	}
	for _, dir := range filepath.SplitList(path) {
		if fi, err := os.Stat(filepath.Join(dir, name)); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			c.names[name] = true
			c.sorted = nil
			return true
		}
	}
	c.missing[name] = time.Now()
	return false
}

// all returns every executable name in $PATH.
func (c *commandCache) all(path string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refresh(path)
	if c.sorted == nil {
		for n := range c.names {
			c.sorted = append(c.sorted, n)
		}
	}
	return c.sorted
}

// pathStyle underlines a word naming an existing file, like fish.
func (sh *Shell) pathStyle(word string) string {
	if sh.isPath(word) {
		return hlPath
	}
	return ""
}
