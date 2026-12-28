package shell

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bn4t/bsh/internal/editor"
)

// completeArgs completes arguments of commands bsh knows about. It reports
// false to fall back to file names.
func (sh *Shell) completeArgs(w wordAt) ([]editor.Candidate, bool) {
	switch filepath.Base(w.command) {
	case "git":
		return sh.completeGit(w)
	case "make", "gmake":
		if strings.HasPrefix(w.text, "-") {
			return nil, false
		}
		return words(w, makeTargets(sh.runner.Dir), " "), true
	case "ssh", "mosh", "sftp":
		if strings.HasPrefix(w.text, "-") || prevIsOptionArg(w) {
			return nil, false
		}
		return words(w, sshHosts(), " "), true
	case "scp", "rsync":
		if strings.ContainsAny(w.text, ":/") || w.text == "" || strings.HasPrefix(w.text, ".") || strings.HasPrefix(w.text, "-") {
			return nil, false
		}
		files := sh.completeFiles(w, false)
		return append(words(w, sshHosts(), ":"), files...), true
	case "kill":
		switch {
		case strings.HasPrefix(w.text, "%"):
			var jobs []string
			for _, j := range sh.runner.Jobs() {
				jobs = append(jobs, "%"+strconv.Itoa(j.Num))
			}
			return words(w, jobs, " "), true
		case strings.HasPrefix(w.text, "-"):
			var sigs []string
			for _, s := range signalNames {
				sigs = append(sigs, "-"+s)
			}
			return words(w, sigs, " "), true
		}
	case "fg", "bg", "disown", "wait":
		var jobs []string
		for _, j := range sh.runner.Jobs() {
			jobs = append(jobs, "%"+strconv.Itoa(j.Num))
		}
		return words(w, jobs, " "), true
	case "unset", "export", "declare", "local", "readonly", "typeset":
		if !strings.HasPrefix(w.text, "-") && !strings.Contains(w.text, "=") {
			cands := sh.completeVars("$" + w.text)
			for i := range cands {
				cands[i].Value = strings.TrimPrefix(cands[i].Value, "$")
				cands[i].Suffix = " "
				if w.command == "export" {
					cands[i].Suffix = ""
				}
			}
			return cands, true
		}
	case "type", "which", "command", "builtin", "man", "sudo", "exec", "time", "nohup", "env", "xargs", "watch":
		if len(w.args) == 0 && !strings.HasPrefix(w.text, "-") && !strings.ContainsAny(w.text, "/~") {
			return sh.completeCommands(w.text), true
		}
	case "unalias":
		return words(w, sh.runner.Aliases(), " "), true
	case "shopt":
		return words(w, shoptNames, " "), true
	}
	return nil, false
}

// words turns plain names into candidates matching the word's prefix.
func words(w wordAt, names []string, suffix string) []editor.Candidate {
	var out []editor.Candidate
	seen := map[string]bool{}
	for _, n := range names {
		if strings.HasPrefix(n, w.text) && !seen[n] {
			seen[n] = true
			out = append(out, editor.Candidate{Value: quoteWord(n, w.quote), Display: n, Suffix: suffix})
		}
	}
	slices.SortFunc(out, func(a, b editor.Candidate) int { return strings.Compare(a.Display, b.Display) })
	return out
}

func prevIsOptionArg(w wordAt) bool {
	if len(w.args) == 0 {
		return false
	}
	prev := w.args[len(w.args)-1]
	// ssh options that take a value.
	return len(prev) == 2 && prev[0] == '-' && strings.ContainsRune("bcDEeFIiJLlmOopQRSWw", rune(prev[1]))
}

var signalNames = []string{
	"HUP", "INT", "QUIT", "KILL", "TERM", "STOP", "CONT", "TSTP", "USR1", "USR2",
	"ALRM", "CHLD", "PIPE", "WINCH", "TTIN", "TTOU",
}

var shoptNames = []string{
	"autocd", "cdspell", "dotglob", "expand_aliases", "extglob", "failglob",
	"globstar", "lastpipe", "nocaseglob", "nocasematch", "nullglob",
}

var gitCommands = []string{
	"add", "am", "bisect", "blame", "branch", "checkout", "cherry-pick", "clean",
	"clone", "commit", "config", "describe", "diff", "fetch", "grep", "init", "log",
	"merge", "mv", "pull", "push", "rebase", "reflog", "remote", "reset", "restore",
	"revert", "rm", "show", "stash", "status", "submodule", "switch", "tag", "worktree",
}

// completeGit completes git subcommands, branches, remotes and stash
// subcommands; paths fall back to file completion.
func (sh *Shell) completeGit(w wordAt) ([]editor.Candidate, bool) {
	if strings.HasPrefix(w.text, "-") {
		return nil, false
	}
	var sub string
	var rest []string
	for i, a := range w.args {
		if a == "-C" || a == "-c" {
			continue
		}
		if strings.HasPrefix(a, "-") || (i > 0 && (w.args[i-1] == "-C" || w.args[i-1] == "-c")) {
			continue
		}
		sub, rest = a, w.args[i+1:]
		break
	}
	if sub == "" {
		return words(w, append(slices.Clone(gitCommands), sh.gitAliases()...), " "), true
	}
	positional := 0
	for _, a := range rest {
		if a == "--" {
			return nil, false // paths
		}
		if !strings.HasPrefix(a, "-") {
			positional++
		}
	}
	switch sub {
	case "checkout", "switch", "merge", "rebase", "cherry-pick", "branch", "log", "show",
		"diff", "reset", "revert", "tag", "describe", "bisect":
		refs := words(w, sh.gitRefs(), " ")
		if sub == "switch" || sub == "merge" || sub == "rebase" || sub == "branch" || sub == "cherry-pick" {
			return refs, true
		}
		// These also take paths.
		return append(refs, sh.completeFiles(w, false)...), true
	case "push", "pull", "fetch":
		if positional == 0 {
			return words(w, sh.git("remote"), " "), true
		}
		return words(w, sh.gitRefs(), " "), true
	case "remote":
		if positional == 0 {
			return words(w, []string{"add", "remove", "rename", "set-url", "show", "prune", "get-url"}, " "), true
		}
		return words(w, sh.git("remote"), " "), true
	case "stash":
		if positional == 0 {
			return words(w, []string{"push", "pop", "apply", "drop", "list", "show", "clear", "branch"}, " "), true
		}
	case "worktree":
		if positional == 0 {
			return words(w, []string{"add", "list", "remove", "move", "prune", "lock", "unlock"}, " "), true
		}
	}
	return nil, false
}

// git runs a git command in the shell's directory, returning its output
// lines, or nothing if it fails or takes too long.
func (sh *Shell) git(args ...string) []string {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = sh.runner.Dir
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	return strings.Fields(string(out))
}

func (sh *Shell) gitRefs() []string {
	refs := sh.git("for-each-ref", "--format=%(refname:short)", "refs/heads", "refs/remotes", "refs/tags")
	return slices.DeleteFunc(refs, func(r string) bool { return strings.HasSuffix(r, "/HEAD") })
}

func (sh *Shell) gitAliases() []string {
	var out []string
	for _, l := range sh.git("config", "--name-only", "--get-regexp", `^alias\.`) {
		out = append(out, strings.TrimPrefix(l, "alias."))
	}
	return out
}

var makeTarget = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^([A-Za-z0-9_][A-Za-z0-9_.\-/]*)\s*:([^=]|$)`)
})

// makeTargets lists the targets defined in the Makefile in dir.
func makeTargets(dir string) []string {
	var f *os.File
	for _, name := range []string{"GNUmakefile", "makefile", "Makefile"} {
		var err error
		if f, err = os.Open(filepath.Join(dir, name)); err == nil {
			break
		}
	}
	if f == nil {
		return nil
	}
	defer f.Close()
	var targets []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if m := makeTarget().FindStringSubmatch(sc.Text()); m != nil {
			targets = append(targets, m[1])
		}
	}
	return targets
}

// sshHosts lists hosts from ~/.ssh/config and ~/.ssh/known_hosts.
func sshHosts() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	var hosts []string
	if data, err := os.ReadFile(filepath.Join(home, ".ssh", "config")); err == nil {
		for line := range strings.Lines(string(data)) {
			f := strings.Fields(line)
			if len(f) < 2 || !strings.EqualFold(f[0], "Host") {
				continue
			}
			for _, h := range f[1:] {
				if !strings.ContainsAny(h, "*?!") {
					hosts = append(hosts, h)
				}
			}
		}
	}
	if data, err := os.ReadFile(filepath.Join(home, ".ssh", "known_hosts")); err == nil {
		for line := range strings.Lines(string(data)) {
			f := strings.Fields(line)
			if len(f) < 2 || strings.HasPrefix(f[0], "|") || strings.HasPrefix(f[0], "@") {
				continue // hashed entries can't be listed
			}
			for _, h := range strings.Split(f[0], ",") {
				if strings.HasPrefix(h, "[") {
					continue // [host]:port
				}
				hosts = append(hosts, h)
			}
		}
	}
	return hosts
}
