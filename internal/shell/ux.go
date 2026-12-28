package shell

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bn4t/bsh/internal/editor"
	"github.com/bn4t/bsh/internal/sh/syntax"
	"github.com/bn4t/bsh/internal/term"
)

// suggestMore suggests completing the file or command name being typed
// when history has nothing, like fish: only when there is exactly one way
// to continue it.
func (sh *Shell) suggestMore(line string) (string, bool) {
	rs := []rune(line)
	w := currentWord(rs)
	if w.raw == "" || strings.HasPrefix(w.raw, "$") || strings.HasPrefix(w.raw, "-") {
		return "", false
	}
	var cands []editor.Candidate
	start := w.start
	if w.cmdPos && !strings.ContainsAny(w.text, "/~=") {
		if len([]rune(w.text)) < 2 {
			return "", false // too many commands start with one letter
		}
		cands = sh.completeCommands(w.text)
	} else {
		start, cands = sh.completePath(w, w.command == "cd" || w.command == "pushd", 2)
	}
	if len(cands) != 1 {
		return "", false
	}
	out := string(rs[:start]) + cands[0].Value
	return out, strings.HasPrefix(out, line) && len(out) > len(line)
}

// editExternal opens text in $VISUAL or $EDITOR, for Ctrl-X Ctrl-E.
func (sh *Shell) editExternal(text string) (string, bool) {
	f, err := os.CreateTemp("", "bsh-edit-*.sh")
	if err != nil {
		fmt.Fprintf(os.Stderr, "bsh: %v\n", err)
		return "", false
	}
	name := f.Name()
	defer os.Remove(name)
	_, err = f.WriteString(text + "\n")
	f.Close()
	if err != nil {
		fmt.Fprintf(os.Stderr, "bsh: %v\n", err)
		return "", false
	}
	quoted := "'" + strings.ReplaceAll(name, "'", `'\''`) + "'"
	file, err := syntax.NewParser().Parse(strings.NewReader(`${VISUAL:-${EDITOR:-vi}} `+quoted), "")
	if err != nil {
		return "", false
	}
	if err := sh.runner.Run(context.Background(), file.Stmts[0]); err != nil {
		return "", false // like bash, a failed editor runs nothing
	}
	data, err := os.ReadFile(name)
	if err != nil {
		return "", false
	}
	return string(data), true
}

// Terminal integration: OSC 133 marks prompts and command output for
// terminals that let you jump between them (Ghostty, iTerm2, WezTerm,
// kitty, VS Code), OSC 7 reports the directory so that new tabs open in
// it, and OSC 2 sets the window title.
func (sh *Shell) integrate() bool {
	return sh.termIntegration
}

func osc(s string) string { return "\x1b]" + s + "\x1b\\" }

// promptStart is written before each prompt.
func (sh *Shell) promptStart() string {
	if !sh.integrate() {
		return ""
	}
	host, _ := os.Hostname()
	seq := osc("133;A") + osc("7;file://"+escapeURL(host)+escapeURL(sh.runner.Dir))
	if sh.getVar("BSH_TITLE") != "0" {
		seq += osc("2;" + term.Visible(sh.tildePath(sh.runner.Dir)))
	}
	return seq
}

// escapeURL escapes a host name or path for use in a URL. It is done by hand as
// net/url brings a lot of code, which slows down every start of the shell.
func escapeURL(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("-._~/", c) >= 0 {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		}
	}
	return b.String()
}

// promptEnd marks where the command line starts, after the prompt.
func (sh *Shell) promptEnd() string {
	if !sh.integrate() {
		return ""
	}
	return osc("133;B")
}

// commandStart is written when a command line starts running.
func (sh *Shell) commandStart(line string) {
	if !sh.integrate() {
		return
	}
	seq := osc("133;C")
	if sh.getVar("BSH_TITLE") != "0" {
		title, _, _ := strings.Cut(strings.TrimSpace(line), "\n")
		seq += osc("2;" + term.Truncate(term.Visible(title), 60, "…"))
	}
	os.Stdout.WriteString(seq)
}

// commandEnd is written when a command line finished.
func (sh *Shell) commandEnd(status int) {
	if sh.integrate() {
		fmt.Fprint(os.Stdout, osc(fmt.Sprintf("133;D;%d", status)))
	}
}

// notFoundHint suggests what may have been meant by an unknown command.
func (sh *Shell) notFoundHint(name string) string {
	alt := sh.closestCommand(name)
	if alt == "" {
		return ""
	}
	return term.Gray.Render("; did you mean ") + term.Bold.Render(alt) + term.Gray.Render("?")
}

// closestCommand finds a command name within a small edit distance of name.
func (sh *Shell) closestCommand(name string) string {
	if len(name) < 2 {
		return ""
	}
	best, bestDist := "", 3
	if len(name) <= 4 {
		bestDist = 2
	}
	consider := func(c string) {
		if c == name || c == "" || strings.HasPrefix(c, "__") {
			return
		}
		if d := editDistance(name, c, bestDist); d < bestDist {
			best, bestDist = c, d
		}
	}
	closer := func(c string) bool { return c != name && editDistance(name, c, bestDist) < bestDist }
	for _, c := range sh.runner.Aliases() {
		consider(c)
	}
	for c := range sh.runner.Funcs {
		consider(c)
	}
	for _, c := range builtinNames {
		consider(c)
	}
	sh.cmdCache.find(sh.getVar("PATH"), "", closer, consider)
	return best
}

// editDistance is the Damerau-Levenshtein distance (with adjacent
// transpositions) between a and b, or limit if it is at least limit.
func editDistance(a, b string, limit int) int {
	ra, rb := []rune(a), []rune(b)
	if d := len(ra) - len(rb); d >= limit || -d >= limit {
		return limit
	}
	prev2 := make([]int, len(rb)+1)
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur[0] = i
		rowMin := cur[0]
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
			if i > 1 && j > 1 && ra[i-1] == rb[j-2] && ra[i-2] == rb[j-1] {
				cur[j] = min(cur[j], prev2[j-2]+1)
			}
			rowMin = min(rowMin, cur[j])
		}
		if rowMin >= limit {
			return limit
		}
		prev2, prev, cur = prev, cur, prev2
	}
	return min(prev[len(rb)], limit)
}

// pathCache remembers which words name existing files, for highlighting.
type pathCache struct {
	mu   sync.Mutex
	seen map[string]pathSeen
}

type pathSeen struct {
	exists bool
	at     time.Time
}

func (c *pathCache) exists(path string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s, ok := c.seen[path]; ok && time.Since(s.at) < 2*time.Second {
		return s.exists
	}
	if c.seen == nil || len(c.seen) > 1000 {
		c.seen = map[string]pathSeen{}
	}
	_, err := os.Stat(path)
	c.seen[path] = pathSeen{err == nil, time.Now()}
	return err == nil
}

// isPath reports whether a plain argument word names an existing file.
func (sh *Shell) isPath(word string) bool {
	if word == "" || strings.ContainsAny(word, "$`'\"*?[{\\") {
		return false
	}
	p := sh.expandTilde(word)
	if !filepath.IsAbs(p) {
		p = filepath.Join(sh.runner.Dir, p)
	}
	return sh.paths.exists(p)
}
