package shell

import (
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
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
	fn      string   // -F
	command string   // -C
	prefix  string   // -P
	suffix  string   // -S
	filter  string   // -X
	opts    []string // -o
}

func (c *compSpec) has(opt string) bool { return slices.Contains(c.opts, opt) }

var actionFlags = map[byte]string{
	'a': "alias", 'b': "builtin", 'c': "command", 'd': "directory", 'e': "export",
	'f': "file", 'g': "group", 'j': "job", 'k': "keyword", 's': "service",
	'u': "user", 'v': "variable",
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
			if strings.IndexByte("AWFCPSXo", c) < 0 {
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
				spec.actions = append(spec.actions, val)
			case 'W':
				spec.words = val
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
			case 'o':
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
func (sh *Shell) generate(spec *compSpec, word, dir string, env expand.Environ) []string {
	var out []string
	for _, act := range spec.actions {
		switch act {
		case "alias":
			out = append(out, prefixed(sh.runner.Aliases(), word)...)
		case "builtin":
			out = append(out, prefixed(builtinNames, word)...)
		case "keyword":
			var kws []string
			for k := range shellKeywords {
				kws = append(kws, k)
			}
			out = append(out, prefixed(kws, word)...)
		case "function":
			var fns []string
			for f := range sh.runner.Funcs {
				fns = append(fns, f)
			}
			out = append(out, prefixed(fns, word)...)
		case "command":
			for _, c := range sh.completeCommands(word) {
				out = append(out, c.Display)
			}
		case "file", "directory":
			out = append(out, globFiles(word, dir, act == "directory")...)
		case "variable", "export":
			env.Each(func(name string, vr expand.Variable) bool {
				if vr.IsSet() && strings.HasPrefix(name, word) && (act == "variable" || vr.Exported) {
					out = append(out, name)
				}
				return true
			})
		case "job":
			for _, j := range sh.runner.Jobs() {
				out = append(out, prefixed([]string{strings.Fields(j.Text + " x")[0]}, word)...)
			}
		case "user":
			out = append(out, prefixed(userNames(), word)...)
		case "hostname":
			out = append(out, prefixed(sshHosts(), word)...)
		case "signal":
			var sigs []string
			for _, s := range signalNames {
				sigs = append(sigs, "SIG"+s)
			}
			out = append(out, prefixed(sigs, word)...)
		case "shopt":
			out = append(out, prefixed(shoptNames, word)...)
		}
	}
	if spec.words != "" {
		out = append(out, prefixed(strings.Fields(spec.words), word)...)
	}
	return out
}

// finish applies -X, -P and -S.
func (spec *compSpec) finish(matches []string, word string) []string {
	if spec.filter != "" {
		pat, negate := spec.filter, false
		if strings.HasPrefix(pat, "!") {
			pat, negate = pat[1:], true
		}
		pat = strings.ReplaceAll(pat, "&", word)
		matches = slices.DeleteFunc(matches, func(m string) bool {
			ok, _ := path.Match(pat, m)
			return ok != negate // -X removes matches; !pat keeps only them
		})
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
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, filePrefix) || (strings.HasPrefix(name, ".") && !strings.HasPrefix(filePrefix, ".")) {
			continue
		}
		if dirsOnly {
			fi, err := os.Stat(filepath.Join(listDir, name))
			if err != nil || !fi.IsDir() {
				continue
			}
		}
		out = append(out, dirPart+name)
	}
	return out
}

func userNames() []string {
	data, err := os.ReadFile("/etc/passwd")
	if err != nil {
		return nil
	}
	var out []string
	for line := range strings.Lines(string(data)) {
		if name, _, ok := strings.Cut(line, ":"); ok && !strings.HasPrefix(name, "#") {
			out = append(out, name)
		}
	}
	return out
}

// compgenHandler implements bash's compgen builtin.
func (sh *Shell) compgenHandler(ctx context.Context, args []string) error {
	hc := interp.HandlerCtx(ctx)
	spec, _, rest, err := parseCompSpec(args[1:], "")
	if err != nil {
		fmt.Fprintf(hc.Stderr, "compgen: %v\n", err)
		return interp.ExitStatus(2)
	}
	word := ""
	if len(rest) > 0 {
		word = rest[0]
	}
	matches := sh.generate(spec, word, hc.Dir, hc.Env)
	if spec.fn != "" || spec.command != "" {
		fmt.Fprintln(hc.Stderr, "compgen: warning: -F and -C may not work as you expect")
	}
	matches = spec.finish(matches, word)
	if len(matches) == 0 {
		return interp.ExitStatus(1)
	}
	for _, m := range matches {
		fmt.Fprintln(hc.Stdout, m)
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
			// default, empty-line and initial-word specs aren't kept
		case a == "--":
			names = append(names, args[1:]...)
			args = nil
			continue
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
	for _, s := range specs {
		s.opts = slices.DeleteFunc(s.opts, func(o string) bool { return slices.Contains(off, o) })
		s.opts = append(s.opts, on...)
	}
	return nil
}

// completeHandler implements bash's complete builtin, and compopt.
func (sh *Shell) completeHandler(ctx context.Context, args []string) error {
	hc := interp.HandlerCtx(ctx)
	name := args[0]
	if name == "compopt" {
		return sh.compopt(hc, args[1:])
	}
	spec, flags, names, err := parseCompSpec(args[1:], "prDEI")
	if err != nil {
		fmt.Fprintf(hc.Stderr, "%s: %v\n", name, err)
		return interp.ExitStatus(2)
	}
	if sh.compSpecs == nil {
		sh.compSpecs = map[string]*compSpec{}
	}
	switch {
	case flags['r']:
		if len(names) == 0 {
			clear(sh.compSpecs)
		}
		for _, n := range names {
			delete(sh.compSpecs, n)
		}
		return nil
	case flags['p'] || (len(names) == 0 && !flags['D'] && !flags['E'] && !flags['I']):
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
	if flags['D'] || flags['E'] || flags['I'] {
		return nil // default and empty-line specs aren't supported; accept them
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
	for _, a := range s.actions {
		short := ""
		for c, name := range actionFlags {
			if name == a {
				short = "-" + string(c)
			}
		}
		if short != "" {
			b.WriteString(" " + short)
		} else {
			b.WriteString(" -A " + a)
		}
	}
	q := singleQuote
	if s.words != "" {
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
	fmt.Fprintf(w, "%s %s\n", b.String(), name)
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
	matches := sh.generate(spec, w.text, sh.runner.Dir, sh.runner.Env)
	if spec.fn != "" {
		matches = append(matches, sh.callCompFunc(spec.fn, w, line, cursor)...)
	}
	if spec.command != "" {
		matches = append(matches, sh.runCompCommand(spec.command, w)...)
	}
	matches = spec.finish(matches, w.text)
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
	reply := sh.runner.Vars["COMPREPLY"]
	var out []string
	switch reply.Kind {
	case expand.Indexed:
		out = slices.Clone(reply.List)
	case expand.String:
		if reply.Str != "" {
			out = []string{reply.Str}
		}
	}
	delete(sh.runner.Vars, "COMPREPLY")
	delete(sh.runner.Vars, "__bsh_st")
	return out
}

// runCompCommand runs a -C command, which prints one match per line.
func (sh *Shell) runCompCommand(command string, w wordAt) []string {
	prev := w.command
	if len(w.args) > 0 {
		prev = w.args[len(w.args)-1]
	}
	q := expand.ShellQuote
	src := fmt.Sprintf("%s %s %s %s 2>/dev/null </dev/null", command, q(w.command), q(w.text), q(prev))
	file, err := syntax.NewParser().Parse(strings.NewReader(src), "")
	if err != nil {
		return nil
	}
	var out strings.Builder
	r := sh.runner.Subshell()
	if err := interp.StdIO(nil, &out, io.Discard)(r); err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = r.Run(ctx, file)
	return strings.Fields(out.String())
}
