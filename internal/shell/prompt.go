package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/bn4t/bsh/internal/sh/interp"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

var (
	promptDir    = lipgloss.NewStyle().Foreground(lipgloss.Color("4")).Bold(true)
	promptGit    = lipgloss.NewStyle().Foreground(lipgloss.Color("5"))
	promptTook   = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	promptFail   = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
	promptOK     = lipgloss.NewStyle().Foreground(lipgloss.Color("2")).Bold(true)
	promptBad    = lipgloss.NewStyle().Foreground(lipgloss.Color("1")).Bold(true)
	promptHost   = lipgloss.NewStyle().Foreground(lipgloss.Color("6"))
	promptCont   = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	promptStatus = lipgloss.NewStyle().Foreground(lipgloss.Color("1")).Bold(true)
)

// asExitStatus extracts an exit status from an interpreter error.
func asExitStatus(err error) (int, bool) {
	var st interp.ExitStatus
	if errors.As(err, &st) {
		return int(st), true
	}
	return 0, false
}

// prompt renders the primary prompt: $PS1 if set, else bsh's default.
func (sh *Shell) prompt() string {
	if ps1 := sh.getVar("PS1"); ps1 != "" {
		return sh.expandPrompt(ps1)
	}
	return sh.defaultPrompt()
}

func (sh *Shell) contPrompt() string {
	if ps2 := sh.getVar("PS2"); ps2 != "" {
		return sh.expandPrompt(ps2)
	}
	return promptCont.Render("· ")
}

func (sh *Shell) defaultPrompt() string {
	var parts []string
	if os.Getenv("SSH_CONNECTION") != "" {
		parts = append(parts, promptHost.Render(shortHost()))
	}
	parts = append(parts, promptDir.Render(tildePath(sh.runner.Dir)))
	if br := gitBranch(sh.runner.Dir); br != "" {
		parts = append(parts, promptGit.Render(" "+br))
	}
	if sh.lastDuration >= 2*time.Second {
		parts = append(parts, promptTook.Render("took "+fmtDuration(sh.lastDuration.Round(100*time.Millisecond))))
	}
	if sh.lastStatus != 0 {
		parts = append(parts, promptStatus.Render(strconv.Itoa(sh.lastStatus)))
	}
	arrow := promptOK.Render("❯")
	if sh.lastStatus != 0 {
		arrow = promptBad.Render("❯")
	}
	return strings.Join(parts, " ") + " " + arrow + " "
}

func tildePath(dir string) string {
	home, _ := os.UserHomeDir()
	if home != "" && (dir == home || strings.HasPrefix(dir, home+"/")) {
		return "~" + dir[len(home):]
	}
	return dir
}

func shortHost() string {
	h, _ := os.Hostname()
	if i := strings.IndexByte(h, '.'); i > 0 {
		h = h[:i]
	}
	return h
}

// gitBranch finds the current branch by reading .git/HEAD, without running git.
func gitBranch(dir string) string {
	for d := dir; ; {
		gitPath := filepath.Join(d, ".git")
		if fi, err := os.Stat(gitPath); err == nil {
			headPath := filepath.Join(gitPath, "HEAD")
			if !fi.IsDir() {
				// Worktree or submodule: ".git" is a file "gitdir: <path>".
				data, err := os.ReadFile(gitPath)
				if err != nil {
					return ""
				}
				gd := strings.TrimSpace(strings.TrimPrefix(string(data), "gitdir:"))
				if !filepath.IsAbs(gd) {
					gd = filepath.Join(d, gd)
				}
				headPath = filepath.Join(gd, "HEAD")
			}
			head, err := os.ReadFile(headPath)
			if err != nil {
				return ""
			}
			s := strings.TrimSpace(string(head))
			if ref, ok := strings.CutPrefix(s, "ref: refs/heads/"); ok {
				return ref
			}
			if len(s) >= 7 {
				return s[:7] // detached HEAD
			}
			return ""
		}
		parent := filepath.Dir(d)
		if parent == d {
			return ""
		}
		d = parent
	}
}

// expandPrompt implements bash prompt escapes (\u, \h, \w, \$, \[...\], ...)
// followed by parameter and command substitution, like bash's promptvars.
func (sh *Shell) expandPrompt(ps string) string {
	var b strings.Builder
	now := time.Now()
	for i := 0; i < len(ps); i++ {
		c := ps[i]
		if c != '\\' || i+1 >= len(ps) {
			b.WriteByte(c)
			continue
		}
		i++
		switch e := ps[i]; e {
		case 'u':
			if u, err := user.Current(); err == nil {
				b.WriteString(u.Username)
			}
		case 'h':
			b.WriteString(shortHost())
		case 'H':
			h, _ := os.Hostname()
			b.WriteString(h)
		case 'w':
			b.WriteString(tildePath(sh.runner.Dir))
		case 'W':
			w := tildePath(sh.runner.Dir)
			if w != "~" && w != "/" {
				w = filepath.Base(w)
			}
			b.WriteString(w)
		case '$':
			if os.Geteuid() == 0 {
				b.WriteByte('#')
			} else {
				b.WriteByte('$')
			}
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 'a':
			b.WriteByte('\a')
		case 'e':
			b.WriteByte('\033')
		case 's':
			b.WriteString("bsh")
		case 'v', 'V':
			b.WriteString(Version)
		case 't':
			b.WriteString(now.Format("15:04:05"))
		case 'T':
			b.WriteString(now.Format("03:04:05"))
		case '@':
			b.WriteString(now.Format("03:04 PM"))
		case 'A':
			b.WriteString(now.Format("15:04"))
		case 'd':
			b.WriteString(now.Format("Mon Jan 02"))
		case 'j':
			b.WriteByte('0')
		case '#':
			b.WriteString(strconv.Itoa(sh.cmdNumber + 1))
		case '!':
			b.WriteString(strconv.Itoa(sh.cmdNumber + 1))
		case 'l':
			b.WriteString("tty")
		case '[', ']':
			// Non-printing markers: not needed, widths are measured from the
			// rendered string.
		case '\\':
			b.WriteByte('\\')
		case 'D':
			// \D{format}: strftime; support the empty format (locale time).
			if j := strings.IndexByte(ps[i:], '}'); i+1 < len(ps) && ps[i+1] == '{' && j > 0 {
				b.WriteString(now.Format("15:04:05"))
				i += j
			} else {
				b.WriteString(`\D`)
			}
		case '0', '1', '2', '3':
			// Octal escape \nnn.
			if i+2 < len(ps) {
				if n, err := strconv.ParseUint(ps[i:i+3], 8, 8); err == nil {
					b.WriteByte(byte(n))
					i += 2
					continue
				}
			}
			b.WriteByte('\\')
			b.WriteByte(e)
		default:
			b.WriteByte('\\')
			b.WriteByte(e)
		}
	}
	out := b.String()
	if strings.ContainsAny(out, "$`") {
		out = sh.substitutePrompt(out)
	}
	return out
}

// substitutePrompt runs parameter expansion and command substitution on s
// in a subshell, so prompt code can't change the shell's state. Like bash's
// promptvars, quotes are literal and only $ and ` expansions apply (the
// rules of a here-document body).
func (sh *Shell) substitutePrompt(s string) string {
	doc, err := sh.parser.Document(strings.NewReader(s))
	if err != nil {
		return s
	}
	lit := func(v string) *syntax.Word { return &syntax.Word{Parts: []syntax.WordPart{&syntax.Lit{Value: v}}} }
	printf := &syntax.Stmt{Cmd: &syntax.CallExpr{Args: []*syntax.Word{
		lit("printf"), lit("%s"),
		{Parts: []syntax.WordPart{&syntax.DblQuoted{Parts: doc.Parts}}},
	}}}
	var out bytes.Buffer
	sub := sh.runner.Subshell()
	if err := interp.StdIO(nil, &out, os.Stderr)(sub); err != nil {
		return s
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	sh.setLastStatus(ctx, sub) // so $? in the prompt is the last command's
	if err := sub.Run(ctx, printf); err != nil {
		if _, ok := asExitStatus(err); !ok {
			return s
		}
	}
	return out.String()
}

// setLastStatus makes $? equal the last command's status in r.
func (sh *Shell) setLastStatus(ctx context.Context, r *interp.Runner) {
	if sh.lastStatus == 0 {
		_ = r.Run(ctx, &syntax.Stmt{Cmd: &syntax.CallExpr{Args: []*syntax.Word{{Parts: []syntax.WordPart{&syntax.Lit{Value: "true"}}}}}})
		return
	}
	st, err := sh.parser.Parse(strings.NewReader(fmt.Sprintf("(exit %d)", sh.lastStatus)), "")
	if err == nil {
		_ = r.Run(ctx, st.Stmts[0])
	}
}
