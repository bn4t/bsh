package shell

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/bn4t/bsh/internal/editor"
	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/interp"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// compSpec is a completion specification set with bash's complete builtin.
type compSpec struct {
	actions []string // command, file, directory, variable, ...
	words   string   // -W
	noWords bool     // -W with an empty list
	fn      string   // -F
	command string   // -C
	prefix  string   // -P
	suffix  string   // -S
	filter  string   // -X
	glob    string   // -G
	opts    []string // -o
}

func (c *compSpec) has(opt string) bool { return slices.Contains(c.opts, opt) }

// actionNames are the actions for -A which exist, in bash's order.
var actionNames = []string{
	"alias", "arrayvar", "binding", "builtin", "command", "directory",
	"disabled", "enabled", "export", "file", "function", "group", "helptopic",
	"hostname", "job", "keyword", "running", "service", "setopt", "shopt",
	"signal", "stopped", "user", "variable",
}

var compOptions = []string{
	"bashdefault", "default", "dirnames", "filenames", "fullquote", "noquote",
	"nosort", "nospace", "plusdirs",
}

const (
	compgenUsage = "compgen: usage: compgen [-V varname] [-abcdefgjksuv] [-o option] [-A action] [-G globpat] " +
		"[-W wordlist] [-F function] [-C command] [-X filterpat] [-P prefix] [-S suffix] [word]"
	completeUsage = "complete: usage: complete [-abcdefgjksuv] [-pr] [-DEI] [-o option] [-A action] [-G globpat] " +
		"[-W wordlist] [-F function] [-C command] [-X filterpat] [-P prefix] [-S suffix] [name ...]"
	compoptUsage = "compopt: usage: compopt [-o|+o option] [-DEI] [name ...]"
)

var actionFlags = map[byte]string{
	'a': "alias", 'b': "builtin", 'c': "command", 'd': "directory", 'e': "export",
	'f': "file", 'g': "group", 'j': "job", 'k': "keyword", 's': "service",
	'u': "user", 'v': "variable",
}

// badCompName is an error about an unknown action or option name, for which
// no usage is shown.
type badCompName string

func (e badCompName) Error() string { return string(e) }

// compUsageErr reports an error of parseCompSpec.
func compUsageErr(hc interp.HandlerContext, name string, err error, usage string) error {
	fmt.Fprintf(hc.Stderr, "%s: %v\n", name, err)
	if _, ok := err.(badCompName); !ok {
		fmt.Fprintln(hc.Stderr, usage)
	}
	return interp.ExitStatus(2)
}

// parseCompSpec parses the options shared by complete and compgen,
// returning the remaining arguments.
func parseCompSpec(args []string, extra string) (*compSpec, map[byte]bool, []string, error) {
	spec := &compSpec{}
	flags := map[byte]bool{}
	for len(args) > 0 {
		a := args[0]
		if a == "--" {
			args = args[1:]
			break
		}
		if len(a) < 2 || a[0] != '-' {
			break
		}
		args = args[1:]
		for i := 1; i < len(a); i++ {
			c := a[i]
			if act, ok := actionFlags[c]; ok {
				spec.actions = append(spec.actions, act)
				continue
			}
			if strings.IndexByte(extra, c) >= 0 {
				flags[c] = true
				continue
			}
			if strings.IndexByte("AWFCPSXoG", c) < 0 {
				return nil, nil, nil, fmt.Errorf("-%c: invalid option", c)
			}
			val := a[i+1:]
			if val == "" {
				if len(args) == 0 {
					return nil, nil, nil, fmt.Errorf("-%c: option requires an argument", c)
				}
				val, args = args[0], args[1:]
			}
			switch c {
			case 'A':
				if !slices.Contains(actionNames, val) {
					return nil, nil, nil, badCompName(val + ": invalid action name")
				}
				spec.actions = append(spec.actions, val)
			case 'W':
				spec.words, spec.noWords = val, val == ""
			case 'F':
				spec.fn = val
			case 'C':
				spec.command = val
			case 'P':
				spec.prefix = val
			case 'S':
				spec.suffix = val
			case 'X':
				spec.filter = val
			case 'G':
				spec.glob = val
			case 'o':
				if !slices.Contains(compOptions, val) {
					return nil, nil, nil, badCompName(val + ": invalid option name")
				}
				spec.opts = append(spec.opts, val)
			}
			break
		}
	}
	return spec, flags, args, nil
}

// generate produces the matches of a spec's actions, word list and filter
// for word, like compgen. Functions and commands (-F, -C) are run by the
// caller.
func (sh *Shell) generate(r *interp.Runner, spec *compSpec, word, dir string, env expand.Environ) []string {
	var out []string
	sorted := func(names []string) {
		names = prefixed(names, word)
		slices.Sort(names)
		out = append(out, names...)
	}
	for _, act := range spec.actions {
		switch act {
		case "alias":
			sorted(r.Aliases())
		case "builtin":
			out = append(out, prefixed(builtinNames, word)...)
		case "keyword":
			var kws []string
			for k := range shellKeywords {
				kws = append(kws, k)
			}
			sorted(kws)
		case "function":
			var fns []string
			for f := range r.Funcs {
				fns = append(fns, f)
			}
			sorted(fns)
		case "command":
			for _, c := range sh.completeCommands(word) {
				out = append(out, c.Display)
			}
		case "file", "directory":
			out = append(out, globFiles(word, dir, act == "directory")...)
		case "variable", "export", "arrayvar":
			vars := map[string]bool{} // as Each may tell of the same name again
			env.Each(func(name string, vr expand.Variable) bool {
				if strings.HasPrefix(name, word) && syntax.ValidName(name) {
					vars[name] = vr.IsSet() && (act == "variable" || act == "export" && vr.Exported ||
						act == "arrayvar" && (vr.Kind == expand.Indexed || vr.Kind == expand.Associative))
				}
				return true
			})
			maps.DeleteFunc(vars, func(_ string, ok bool) bool { return !ok })
			sorted(slices.Collect(maps.Keys(vars)))
		case "enabled":
			enabled, _, _ := r.Builtins()
			sorted(enabled)
		case "disabled":
			_, disabled, _ := r.Builtins()
			sorted(disabled)
		case "helptopic":
			_, _, topics := r.Builtins()
			sorted(topics)
		case "setopt":
			set, _ := interp.Options()
			sorted(set)
		case "group":
			out = append(out, prefixed(firstFields("/etc/group", ":"), word)...)
		case "service":
			sorted(slices.Compact(firstFields("/etc/services", " \t")))
		case "job":
			for _, j := range sh.runner.Jobs() {
				out = append(out, prefixed([]string{strings.Fields(j.Text + " x")[0]}, word)...)
			}
		case "user":
			out = append(out, prefixed(firstFields("/etc/passwd", ":"), word)...)
		case "hostname":
			out = append(out, prefixed(etcHosts(), word)...)
			out = append(out, prefixed(sshHosts(), word)...)
		case "signal":
			out = append(out, prefixed(interp.Signals(), word)...)
		case "shopt":
			_, shopt := interp.Options()
			sorted(shopt)
		}
	}
	if spec.glob != "" {
		out = append(out, prefixed(r.Glob(spec.glob), word)...)
	}
	if spec.words != "" {
		out = append(out, r.WordList(spec.words, word)...)
	}
	return out
}

// finish applies -X, -P and -S.
func (spec *compSpec) finish(r *interp.Runner, matches []string, word string) []string {
	if spec.filter != "" {
		pat, negate := spec.filter, false
		if strings.HasPrefix(pat, "!") {
			pat, negate = pat[1:], true
		}
		// & stands for the word, unless it is escaped.
		var sb strings.Builder
		for i := 0; i < len(pat); i++ {
			switch {
			case pat[i] == '&':
				sb.WriteString(word)
				continue
			case pat[i] == '\\' && i+1 < len(pat):
				if pat[i+1] != '&' {
					sb.WriteByte('\\')
				}
				i++
			}
			sb.WriteByte(pat[i])
		}
		match := r.Matcher(sb.String())
		matches = slices.DeleteFunc(matches, func(m string) bool {
			return match(m) != negate // -X removes matches; !pat keeps only them
		})
	}
	if spec.prefix == "" && spec.suffix == "" {
		return matches
	}
	for i, m := range matches {
		matches[i] = spec.prefix + m + spec.suffix
	}
	return matches
}

func prefixed(names []string, word string) []string {
	var out []string
	for _, n := range names {
		if strings.HasPrefix(n, word) {
			out = append(out, n)
		}
	}
	return out // in their order, like bash
}

func globFiles(word, dir string, dirsOnly bool) []string {
	dirPart, filePrefix := "", word
	if i := strings.LastIndexByte(word, '/'); i >= 0 {
		dirPart, filePrefix = word[:i+1], word[i+1:]
	}
	listDir := expandTilde(dirPart)
	if listDir == "" {
		listDir = "."
	}
	if !filepath.IsAbs(listDir) {
		listDir = filepath.Join(dir, listDir)
	}
	entries, err := os.ReadDir(listDir)
	if err != nil {
		return nil
	}
	var out []string
	if strings.HasPrefix("..", filePrefix) && filePrefix != "" {
		if filePrefix == "." {
			out = append(out, dirPart+".")
		}
		out = append(out, dirPart+"..")
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, filePrefix) {
			continue
		}
		if dirsOnly && !e.IsDir() {
			if e.Type()&os.ModeSymlink == 0 {
				continue
			}
			fi, err := os.Stat(filepath.Join(listDir, name))
			if err != nil || !fi.IsDir() {
				continue
			}
		}
		out = append(out, dirPart+name)
	}
	return out
}

// firstFields returns what comes before a separator in each line of a file.
func firstFields(file, seps string) []string {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	var out []string
	for line := range strings.Lines(string(data)) {
		if i := strings.IndexAny(line, seps); i > 0 && line[0] != '#' {
			out = append(out, line[:i])
		}
	}
	return out
}

// etcHosts returns the names in /etc/hosts.
func etcHosts() []string {
	data, err := os.ReadFile("/etc/hosts")
	if err != nil {
		return nil
	}
	var out []string
	for line := range strings.Lines(string(data)) {
		line, _, _ = strings.Cut(line, "#")
		if fields := strings.Fields(line); len(fields) > 1 {
			out = append(out, fields[1:]...)
		}
	}
	return out
}

// compgenHandler implements bash's compgen builtin.
func (sh *Shell) compgenHandler(ctx context.Context, args []string) error {
	hc := errorsCtx(ctx)
	r := hc.Runner()
	args = args[1:]
	target := ""
	if len(args) > 1 && args[0] == "-V" {
		target, args = args[1], args[2:]
	}
	spec, _, rest, err := parseCompSpec(args, "")
	if err != nil {
		return compUsageErr(hc, "compgen", err, compgenUsage)
	}
	word := ""
	if len(rest) > 0 {
		word = rest[0]
	}
	if reflect.DeepEqual(spec, &compSpec{}) {
		return nil // like bash, nothing to do
	}
	matches := sh.generate(r, spec, word, hc.Dir, hc.Env)
	if spec.fn != "" {
		fmt.Fprintln(hc.Stderr, "compgen: warning: -F option may not work as you expect")
		r.Unset("COMPREPLY")
		if !r.CallFunc(ctx, spec.fn, "compgen", word, "") {
			fmt.Fprintf(hc.Stderr, "compgen: function `%s' not found\n", spec.fn)
		}
		matches = append(matches, replies(r.Var("COMPREPLY"))...)
		r.Unset("COMPREPLY")
	}
	if spec.command != "" {
		fmt.Fprintln(hc.Stderr, "compgen: warning: -C option may not work as you expect")
		matches = append(matches, runCompCommand(r, spec.command, "compgen", word, "")...)
	}
	matches = spec.finish(r, matches, word)
	switch {
	case spec.has("plusdirs"):
		matches = append(matches, globFiles(word, hc.Dir, true)...)
	case len(matches) > 0:
	case spec.has("default"):
		matches = globFiles(word, hc.Dir, false)
	case spec.has("dirnames"):
		matches = globFiles(word, hc.Dir, true)
	}
	if target != "" {
		if r.SetArray(target, matches) != nil {
			return interp.ExitStatus(1)
		}
	} else if len(matches) > 0 {
		// All at once, as there can be thousands of them.
		size := 0
		for _, m := range matches {
			size += len(m) + 1
		}
		buf := make([]byte, 0, size)
		for _, m := range matches {
			buf = append(append(buf, m...), '\n')
		}
		hc.Stdout.Write(buf)
	}
	if len(matches) == 0 {
		return interp.ExitStatus(1)
	}
	return nil
}

// replies returns the values of COMPREPLY.
func replies(vr expand.Variable) []string {
	switch vr.Kind {
	case expand.Indexed:
		return slices.Clone(vr.List)
	case expand.String:
		if vr.Str != "" {
			return []string{vr.Str}
		}
	}
	return nil
}

// compopt implements bash's compopt: -o opt turns an option on and +o
// opt off, for the named commands' specs, or without names for the
// completion running, as completion functions do.
func (sh *Shell) compopt(hc interp.HandlerContext, args []string) error {
	var on, off []string
	var names []string
	for len(args) > 0 {
		a := args[0]
		switch {
		case a == "-o" || a == "+o":
			if len(args) < 2 {
				fmt.Fprintf(hc.Stderr, "compopt: %s: option requires an argument\n", a)
				fmt.Fprintln(hc.Stderr, compoptUsage)
				return interp.ExitStatus(2)
			}
			if !slices.Contains(compOptions, args[1]) {
				fmt.Fprintf(hc.Stderr, "compopt: %s: invalid option name\n", args[1])
				return interp.ExitStatus(2)
			}
			if a == "-o" {
				on = append(on, args[1])
			} else {
				off = append(off, args[1])
			}
			args = args[2:]
			continue
		case a == "-D" || a == "-E" || a == "-I":
			names = append(names, a) // see [Shell.completeHandler]
		case a == "--":
			names = append(names, args[1:]...)
			args = nil
			continue
		case len(a) > 1 && a[0] == '-':
			fmt.Fprintf(hc.Stderr, "compopt: %s: invalid option\n%s\n", a, compoptUsage)
			return interp.ExitStatus(2)
		default:
			names = append(names, a)
		}
		args = args[1:]
	}
	var specs []*compSpec
	if len(names) == 0 {
		if sh.activeSpec == nil {
			fmt.Fprintln(hc.Stderr, "compopt: not currently executing completion function")
			return interp.ExitStatus(1)
		}
		specs = append(specs, sh.activeSpec)
	}
	for _, n := range names {
		s := sh.compSpecs[n]
		if s == nil {
			fmt.Fprintf(hc.Stderr, "compopt: %s: no completion specification\n", n)
			return interp.ExitStatus(1)
		}
		specs = append(specs, s)
	}
	for i, s := range specs {
		if len(on)+len(off) == 0 {
			// Without options, print which are on and off.
			var b strings.Builder
			b.WriteString("compopt")
			for _, opt := range compOptions {
				sign := " +o "
				if s.has(opt) {
					sign = " -o "
				}
				b.WriteString(sign + opt)
			}
			if len(names) > 0 {
				b.WriteString(" " + quoteName(names[i]))
			}
			fmt.Fprintln(hc.Stdout, b.String())
			continue
		}
		s.opts = slices.DeleteFunc(s.opts, func(o string) bool { return slices.Contains(off, o) })
		s.opts = append(s.opts, on...)
	}
	return nil
}

// completeHandler implements bash's complete builtin, and compopt.
func (sh *Shell) completeHandler(ctx context.Context, args []string) error {
	hc := errorsCtx(ctx)
	name := args[0]
	if name == "compopt" {
		return sh.compopt(hc, args[1:])
	}
	spec, flags, names, err := parseCompSpec(args[1:], "prDEI")
	if err != nil {
		return compUsageErr(hc, name, err, completeUsage)
	}
	// The specs for an empty line and such are stored by their options. None
	// but those for a command's name are used for completion.
	var others []string
	for _, c := range []byte("DEI") {
		if flags[c] {
			others = append(others, "-"+string(c))
		}
	}
	names = append(others, names...)
	if sh.compSpecs == nil {
		sh.compSpecs = map[string]*compSpec{}
	}
	switch {
	case flags['r']:
		if len(names) == 0 {
			clear(sh.compSpecs)
		}
		missing := false
		for _, n := range names {
			if sh.compSpecs[n] == nil {
				fmt.Fprintf(hc.Stderr, "complete: %s: no completion specification\n", n)
				missing = true
			}
			delete(sh.compSpecs, n)
		}
		if missing {
			return interp.ExitStatus(1)
		}
		return nil
	case len(names) == 0 && !flags['p'] && len(args) > 1:
		fmt.Fprintln(hc.Stderr, completeUsage)
		return interp.ExitStatus(2)
	case flags['p'] || len(names) == 0:
		list := names
		if len(list) == 0 {
			for n := range sh.compSpecs {
				list = append(list, n)
			}
			sort.Strings(list)
		}
		status := 0
		for _, n := range list {
			s := sh.compSpecs[n]
			if s == nil {
				fmt.Fprintf(hc.Stderr, "complete: %s: no completion specification\n", n)
				status = 1
				continue
			}
			printSpec(hc.Stdout, n, s)
		}
		if status != 0 {
			return interp.ExitStatus(uint8(status))
		}
		return nil
	}
	for _, n := range names {
		s := *spec
		sh.compSpecs[n] = &s
	}
	return nil
}

func printSpec(w io.Writer, name string, s *compSpec) {
	var b strings.Builder
	b.WriteString("complete")
	opts := slices.Clone(s.opts)
	slices.Sort(opts) // bash's order
	for _, o := range slices.Compact(opts) {
		b.WriteString(" -o " + o)
	}
	// Actions with a letter come first, both in bash's order.
	for _, c := range []byte("abcdefgjksuv") {
		if slices.Contains(s.actions, actionFlags[c]) {
			b.WriteString(" -" + string(c))
		}
	}
	for _, a := range actionNames {
		hasFlag := false
		for _, name := range actionFlags {
			hasFlag = hasFlag || name == a
		}
		if !hasFlag && slices.Contains(s.actions, a) {
			b.WriteString(" -A " + a)
		}
	}
	q := singleQuote
	if s.glob != "" {
		b.WriteString(" -G " + q(s.glob))
	}
	if s.words != "" || s.noWords {
		b.WriteString(" -W " + q(s.words))
	}
	if s.prefix != "" {
		b.WriteString(" -P " + q(s.prefix))
	}
	if s.suffix != "" {
		b.WriteString(" -S " + q(s.suffix))
	}
	if s.filter != "" {
		b.WriteString(" -X " + q(s.filter))
	}
	if s.command != "" {
		b.WriteString(" -C " + q(s.command))
	}
	if s.fn != "" {
		b.WriteString(" -F " + s.fn)
	}
	fmt.Fprintf(w, "%s %s\n", b.String(), quoteName(name))
}

// quoteName quotes a command's name if that is necessary.
func quoteName(name string) string {
	if expand.ShellQuote(name) != name {
		return singleQuote(name)
	}
	return name
}

// singleQuote quotes s like bash's complete -p does.
func singleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// completeWithSpec completes a word for a command with a spec registered
// by the user's complete builtin.
func (sh *Shell) completeWithSpec(w wordAt, line string, cursor int) ([]editor.Candidate, bool) {
	spec := sh.compSpecs[w.command]
	if spec == nil {
		spec = sh.compSpecs[filepath.Base(w.command)]
	}
	if spec == nil && sh.loadCompletion(w.command) {
		spec = sh.compSpecs[w.command]
		if spec == nil {
			spec = sh.compSpecs[filepath.Base(w.command)]
		}
	}
	if spec == nil {
		return nil, false
	}
	// compopt in a completion function changes this completion only.
	active := *spec
	active.opts = slices.Clone(spec.opts)
	spec = &active
	sh.activeSpec = spec
	defer func() { sh.activeSpec = nil }()
	matches := sh.generate(sh.runner, spec, w.text, sh.runner.Dir, sh.runner.Env)
	if spec.fn != "" {
		matches = append(matches, sh.callCompFunc(spec.fn, w, line, cursor)...)
	}
	if spec.command != "" {
		prev := w.command
		if len(w.args) > 0 {
			prev = w.args[len(w.args)-1]
		}
		matches = append(matches, runCompCommand(sh.runner, spec.command, w.command, w.text, prev)...)
	}
	matches = spec.finish(sh.runner, matches, w.text)
	// Bash breaks words at = and : (COMP_WORDBREAKS) for readline, which
	// replaces only the text after the last one, so completion functions
	// reply relative to it: "high" for --level=h, "main" for HEAD:ma. bsh
	// replaces the whole word, so such replies get that text back.
	breakPrefix := ""
	if i := strings.LastIndexAny(w.text, "=:"); i >= 0 {
		breakPrefix = w.text[:i+1]
		for j, m := range matches {
			if !strings.HasPrefix(m, breakPrefix) {
				matches[j] = breakPrefix + m
			}
		}
	}
	if len(matches) == 0 && (spec.has("default") || spec.has("bashdefault")) {
		return nil, false
	}
	if spec.has("plusdirs") {
		matches = append(matches, globFiles(w.text, sh.runner.Dir, true)...)
	}
	if spec.has("dirnames") && len(matches) == 0 {
		matches = globFiles(w.text, sh.runner.Dir, true)
	}
	if !spec.has("nosort") {
		sort.Strings(matches)
	}
	matches = slices.Compact(matches)
	filenames := spec.has("filenames") || spec.has("dirnames") || spec.has("plusdirs") ||
		slices.Contains(spec.actions, "file") || slices.Contains(spec.actions, "directory")
	var out []editor.Candidate
	for _, m := range matches {
		// Like bash, matches go on the line as they are, unless they
		// are file names, which are quoted. Completion functions use
		// that to add their own suffixes, as git's do with "-o nospace"
		// and replies like "checkout ".
		c := editor.Candidate{Value: m, Display: strings.TrimRight(strings.TrimPrefix(m, breakPrefix), " "), Suffix: " "}
		if filenames {
			c.Value = quoteWord(m, w.quote)
			c.Display = m
			c.Display = filepath.Base(m)
			p := expandTilde(m)
			if !filepath.IsAbs(p) {
				p = filepath.Join(sh.runner.Dir, p)
			}
			if fi, err := os.Stat(p); err == nil && fi.IsDir() {
				c.Value += "/"
				c.Display += "/"
				c.Suffix = ""
			}
		}
		if spec.has("nospace") {
			c.Suffix = ""
		}
		out = append(out, c)
	}
	return out, true
}

// callCompFunc runs a completion function the way bash does, with
// COMP_WORDS, COMP_CWORD, COMP_LINE and COMP_POINT set and the command,
// word and previous word as arguments, and returns COMPREPLY.
func (sh *Shell) callCompFunc(fn string, w wordAt, line string, cursor int) []string {
	words := append([]string{w.command}, w.args...)
	words = append(words, w.text)
	prev := words[len(words)-2]
	q := expand.ShellQuote
	var src strings.Builder
	src.WriteString("__bsh_st=$?; COMP_WORDS=(")
	for _, wd := range words {
		src.WriteString(q(wd) + " ")
	}
	lineUpTo := string([]rune(line)[:cursor])
	fmt.Fprintf(&src, "); COMP_CWORD=%d; COMP_LINE=%s; COMP_POINT=%d; COMP_TYPE=9; COMP_KEY=9; COMPREPLY=()\n",
		len(words)-1, q(line), len(lineUpTo))
	fmt.Fprintf(&src, "{ %s %s %s %s; } </dev/null >/dev/null 2>&1\n", q(fn), q(w.command), q(w.text), q(prev))
	src.WriteString("unset COMP_WORDS COMP_CWORD COMP_LINE COMP_POINT COMP_TYPE COMP_KEY; (exit $__bsh_st)\n")
	file, err := syntax.NewParser().Parse(strings.NewReader(src.String()), "")
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = sh.runner.Run(ctx, file)
	out := replies(sh.runner.Vars["COMPREPLY"])
	delete(sh.runner.Vars, "COMPREPLY")
	delete(sh.runner.Vars, "__bsh_st")
	return out
}

// runCompCommand runs a -C command, which prints one match per line.
func runCompCommand(runner *interp.Runner, command, name, word, prev string) []string {
	q := expand.ShellQuote
	src := fmt.Sprintf("%s %s %s %s 2>/dev/null </dev/null", command, q(name), q(word), q(prev))
	file, err := syntax.NewParser().Parse(strings.NewReader(src), "")
	if err != nil {
		return nil
	}
	var out strings.Builder
	r := runner.Subshell()
	if err := interp.StdIO(nil, &out, io.Discard)(r); err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = r.Run(ctx, file)
	return strings.FieldsFunc(out.String(), func(c rune) bool { return c == '\n' })
}
