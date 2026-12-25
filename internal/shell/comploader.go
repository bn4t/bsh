package shell

import (
	"context"
	_ "embed"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// compHelpers defines bash-completion's most used helper functions, which
// many completion scripts expect.
//
//go:embed comphelpers.bash
var compHelpers string

// loadCompletion looks for a bash completion script for a command which
// has no completion spec, the way bash-completion loads them on demand,
// and sources it. It reports whether the command has a spec afterwards.
// Each command is only looked up once per session.
func (sh *Shell) loadCompletion(command string) bool {
	if sh.getVar("BSH_COMPLETION_LOADER") == "0" {
		return false
	}
	name := filepath.Base(command)
	if name == "" || name == "." || strings.ContainsAny(name, "/ \t\n") {
		return false
	}
	if sh.compTried == nil {
		sh.compTried = map[string]bool{}
	}
	if sh.compTried[name] || builtinCompletion[name] {
		return false
	}
	sh.compTried[name] = true
	file := sh.findCompletion(name)
	if file == "" {
		return false
	}
	src := "__bsh_st=$?; { source " + expand.ShellQuote(file) + "; } </dev/null >/dev/null 2>&1; (exit $__bsh_st)\n"
	if !sh.compHelpersLoaded {
		sh.compHelpersLoaded = true
		src = compHelpers + "\n" + src
	}
	prog, err := syntax.NewParser(syntax.ArithmTexts(true)).Parse(strings.NewReader(src), "")
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = sh.runner.Run(ctx, prog)
	delete(sh.runner.Vars, "__bsh_st")
	return sh.compSpecs[name] != nil || sh.compSpecs[command] != nil
}

// builtinCompletion lists the commands bsh completes itself, which the
// scripts bash-completion ships for them would replace with completion
// that needs more of bash-completion than bsh provides. git's own script
// (git-completion.bash) is self-contained and knows more, so git isn't
// listed.
var builtinCompletion = map[string]bool{
	"make": true, "gmake": true, "ssh": true, "mosh": true, "sftp": true,
	"scp": true, "rsync": true, "kill": true, "fg": true, "bg": true,
	"disown": true, "wait": true, "unset": true, "export": true,
	"declare": true, "local": true, "readonly": true, "typeset": true,
	"type": true, "which": true, "command": true, "builtin": true,
	"man": true, "sudo": true, "exec": true, "time": true, "nohup": true,
	"env": true, "xargs": true, "watch": true, "unalias": true, "shopt": true,
	"cd": true, "pushd": true,
}

// findCompletion returns the completion script for a command: in bsh's
// config directory, then where bash-completion and Homebrew keep them.
func (sh *Shell) findCompletion(name string) string {
	home, _ := os.UserHomeDir()
	var dirs []string
	dirs = append(dirs, filepath.Join(ConfigDir(), "completions"))
	if d := sh.getVar("BASH_COMPLETION_USER_DIR"); d != "" {
		dirs = append(dirs, filepath.Join(d, "completions"))
	}
	dataHome := sh.getVar("XDG_DATA_HOME")
	if dataHome == "" && home != "" {
		dataHome = filepath.Join(home, ".local", "share")
	}
	if dataHome != "" {
		dirs = append(dirs, filepath.Join(dataHome, "bash-completion", "completions"))
	}
	var prefixes []string
	if p := sh.getVar("HOMEBREW_PREFIX"); p != "" {
		prefixes = append(prefixes, p)
	}
	prefixes = append(prefixes, "/opt/homebrew", "/usr/local")
	dataDirs := sh.getVar("XDG_DATA_DIRS")
	if dataDirs == "" {
		dataDirs = "/usr/local/share:/usr/share"
	}
	for _, p := range prefixes {
		dataDirs += ":" + filepath.Join(p, "share")
	}
	for _, d := range filepath.SplitList(dataDirs) {
		dirs = append(dirs, filepath.Join(d, "bash-completion", "completions"))
	}
	for _, p := range prefixes {
		dirs = append(dirs, filepath.Join(p, "etc", "bash_completion.d"))
	}
	dirs = append(dirs, "/etc/bash_completion.d")

	names := []string{name, name + ".bash", name + ".sh", "_" + name}
	if name == "git" {
		names = append(names, "git-completion.bash")
	}
	seen := map[string]bool{}
	for _, d := range dirs {
		if seen[d] {
			continue
		}
		seen[d] = true
		for _, n := range names {
			p := filepath.Join(d, n)
			if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
				return p
			}
		}
	}
	return ""
}
