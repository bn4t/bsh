package shell

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/interp"
	"github.com/bn4t/bsh/internal/sh/syntax"
	"github.com/bn4t/bsh/internal/term"
)

var (
	promptDir    = term.Blue.With(term.Bold)
	promptGit    = term.Magenta
	promptTook   = term.Yellow
	promptFail   = term.Red
	promptOK     = term.Green.With(term.Bold)
	promptBad    = term.Red.With(term.Bold)
	promptHost   = term.Cyan
	promptCont   = term.Gray
	promptStatus = term.Red.With(term.Bold)
)

// asExitStatus extracts an exit status from an interpreter error.
func asExitStatus(err error) (int, bool) {
	var st interp.ExitStatus
	if errors.As(err, &st) {
		return int(st), true
	}
	return 0, false
}

// defaultPS1 is what interactive shells set PS1 to, as in bash. Many startup
// files do nothing without PS1, taking it for a sign of a script.
const defaultPS1 = `\s-\v\$ `

// prompt renders the primary prompt: bsh's own unless PS1 was changed.
func (sh *Shell) prompt() string {
	if ps1 := sh.lookupVar("PS1"); ps1.IsSet() && ps1.String() != defaultPS1 {
		return sh.expandPrompt(ps1.String())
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
		parts = append(parts, promptHost.Render(sh.expandPrompt(`\h`)))
	}
	parts = append(parts, promptDir.Render(term.Visible(sh.tildePath(sh.runner.Dir))))
	if br := gitBranch(sh.runner.Dir); br != "" {
		parts = append(parts, promptGit.Render(" "+term.Visible(br)))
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

// tildePath shortens a directory within the home directory to ~.
func (sh *Shell) tildePath(dir string) string {
	return expand.TildePath(dir, strings.TrimSuffix(sh.home(), "/"))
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

// expandPrompt expands a prompt like PS1 as bash does: first its escapes, such
// as \u or \w, and then parameters and command substitutions, like with bash's
// promptvars.
func (sh *Shell) expandPrompt(ps string) string {
	info := sh.runner.PromptInfo()
	info.Dir = sh.runner.Dir
	info.Version, info.Release = Version, Version
	info.Command = sh.cmdNumber + 1
	if sh.hist != nil {
		info.History = sh.hist.NextID // for !n
	}
	info.TTY = ttyName
	text := expand.DecodePrompt(ps, info)
	if promptExpansion(text) {
		return sh.substitutePrompt(text)
	}
	return promptUnquoter.Replace(text) // as the expansion would
}

var promptUnquoter = strings.NewReplacer(`\\`, `\`, `\$`, "$", "\\`", "`", `\"`, `"`)

// promptExpansion reports whether s has an expansion, rather than just the $ at
// the end of many prompts, to save running a subshell for it.
func promptExpansion(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '`':
			return true
		case '$':
			if i+1 < len(s) && (isNameRune(rune(s[i+1])) || strings.IndexByte("({[?!#$@*-'\"", s[i+1]) >= 0) {
				return true
			}
		}
	}
	return false
}

// ttyName returns the name of the terminal in /dev, for \l.
var ttyName = sync.OnceValue(func() string {
	fi, err := os.Stdin.Stat()
	if err == nil && term.IsTerminal(os.Stdin.Fd()) {
		for _, dir := range []string{"/dev/pts", "/dev"} {
			entries, _ := os.ReadDir(dir)
			for _, e := range entries {
				if e.Type()&os.ModeCharDevice == 0 || e.Name() == "tty" {
					continue
				}
				if dev, err := e.Info(); err == nil && dev.Sys().(*syscall.Stat_t).Rdev == fi.Sys().(*syscall.Stat_t).Rdev {
					return e.Name()
				}
			}
		}
	}
	return "tty"
})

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
	sub.SetLastStatus(sh.lastStatus)
	if err := sub.Run(ctx, printf); err != nil {
		if _, ok := asExitStatus(err); !ok {
			return s
		}
	}
	return out.String()
}
