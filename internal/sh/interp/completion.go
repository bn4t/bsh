// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp

import (
	"bytes"
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/internal"
	"github.com/bn4t/bsh/internal/sh/pattern"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// What follows is for builtins like compgen, which are implemented outside
// of this package. None of it may run alongside anything else in the shell.

// Runner returns the shell which runs a builtin. This may be a subshell.
func (hc HandlerContext) Runner() *Runner { return hc.runner }

// WordList splits a list of words at the characters of IFS outside of
// quotes, expands each word, other than for globbing, and returns those which
// start with prefix.
func (r *Runner) WordList(s, prefix string) []string {
	ifs := expand.DefaultIFS
	if vr := r.lookupVar("IFS"); vr.IsSet() {
		ifs = vr.String()
	}
	if !strings.ContainsAny(s, "\\'\"$`~") {
		var list []string
		splitList(s, ifs, func(word string) {
			if strings.HasPrefix(word, prefix) {
				list = append(list, word)
			}
		})
		return list
	}
	// Expand them as the arguments of a command.
	src := []byte{':'}
	splitList(s, ifs, func(word string) {
		src = appendEscapedMeta(append(src, ' '), word)
	})
	parser := newParser()
	file, err := parser.Parse(bytes.NewReader(src), "")
	if err != nil {
		// Like Bash, end any quotes left open, as in a list of file names
		// where one has an apostrophe. Only one of the two can be right.
		for _, quote := range []byte{'\'', '"'} {
			if closed, err2 := parser.Parse(bytes.NewReader(append(src, quote)), ""); err2 == nil {
				file, err = closed, nil
				break
			}
		}
	}
	if err != nil {
		r.syntaxErr("compgen", "", err)
		return nil
	}
	if len(file.Stmts) != 1 {
		return nil
	}
	cm, ok := file.Stmts[0].Cmd.(*syntax.CallExpr)
	if !ok || len(cm.Args) == 0 {
		return nil
	}
	oldNoGlob := r.opts[optNoGlob]
	r.opts[optNoGlob] = true
	r.updateExpandOpts()
	list := r.fields(cm.Args[1:]...)
	r.opts[optNoGlob] = oldNoGlob
	r.updateExpandOpts()
	return slices.DeleteFunc(list, func(word string) bool { return !strings.HasPrefix(word, prefix) })
}

// skipQuoted returns the length of the quoted string, escape sequence or
// expansion that s starts with, or 1 if it is none of them.
func skipQuoted(s string) int {
	end := func(i int, closing byte) int {
		for depth := 0; i < len(s); {
			switch c := s[i]; {
			case c == closing && depth == 0:
				return i + 1
			case closing == '\'':
				i++
				continue
			case c == closing:
				depth--
			case c == '(' && closing == ')' || c == '{' && closing == '}':
				depth++
			case c == '\\' || c == '$' || c == '`' && closing != '`',
				(c == '"' || c == '\'') && closing != '"' && closing != '`':
				i += skipQuoted(s[i:])
				continue
			}
			i++
		}
		return len(s)
	}
	switch s[0] {
	case '\\':
		return min(2, len(s))
	case '\'', '"', '`':
		return end(1, s[0])
	case '$':
		if len(s) > 1 {
			switch s[1] {
			case '(':
				return end(2, ')')
			case '{':
				return end(2, '}')
			}
		}
	}
	return 1
}

// splitList splits s at the characters of ifs outside of any quotes.
func splitList(s, ifs string, add func(string)) {
	// What to do for each byte: split at it, skip what is quoted, or nothing.
	const split, quote = 1, 2
	var class [256]uint8
	for _, c := range []byte("\\'\"$`") {
		class[c] = quote
	}
	for _, c := range []byte(ifs) {
		class[c] = split
	}
	start := 0
	for i := 0; i < len(s); {
		switch class[s[i]] {
		case split:
			if start < i {
				add(s[start:i])
			}
			i++
			start = i
		case quote:
			i += skipQuoted(s[i:])
		default:
			i++
		}
	}
	if start < len(s) {
		add(s[start:])
	}
}

// appendEscapedMeta adds a word, escaping the characters which would end an
// unquoted one, or start a comment.
func appendEscapedMeta(dst []byte, s string) []byte {
	for i := 0; i < len(s); {
		if strings.IndexByte(" \t\n;&|<>()", s[i]) >= 0 || i == 0 && s[i] == '#' {
			dst = append(dst, '\'', s[i], '\'')
			i++
			continue
		}
		n := skipQuoted(s[i:])
		dst = append(dst, s[i:i+n]...)
		i += n
	}
	return dst
}

// Glob returns the files matching a pattern.
func (r *Runner) Glob(pat string) []string {
	oldNoGlob, oldNullGlob := r.opts[optNoGlob], r.opts[optNullGlob]
	r.opts[optNoGlob], r.opts[optNullGlob] = false, true
	r.updateExpandOpts()
	defer func() {
		r.opts[optNoGlob], r.opts[optNullGlob] = oldNoGlob, oldNullGlob
		r.updateExpandOpts()
	}()
	return r.fields(&syntax.Word{Parts: []syntax.WordPart{&syntax.Lit{Value: pat}}})
}

// Matcher returns a function which matches strings against a pattern like
// that of a case clause.
func (r *Runner) Matcher(pat string) func(string) bool {
	matcher, err := internal.ExtendedPatternMatcher(pat, pattern.EntireString|pattern.ExtendedOperators)
	if err != nil {
		return func(s string) bool { return s == pat }
	}
	return matcher
}

// CallFunc calls a shell function, reporting whether there is one. Other than
// [Runner.Run], it can be used by a builtin.
func (r *Runner) CallFunc(ctx context.Context, name string, args ...string) bool {
	if r.Funcs[name] == nil {
		return false
	}
	r.call(ctx, todoPos, append([]string{name}, args...))
	return true
}

// Var returns a variable.
func (r *Runner) Var(name string) expand.Variable { return r.lookupVar(name) }

// SetArray sets an array variable, reporting any error itself.
func (r *Runner) SetArray(name string, list []string) error {
	if !syntax.ValidName(name) {
		return r.failVar("`%s': not a valid identifier", name)
	}
	name, vr := r.resolveName(name)
	return r.setVar(name, expand.Variable{Set: true, Exported: vr.Exported, Kind: expand.Indexed, List: list})
}

// Unset unsets a variable.
func (r *Runner) Unset(name string) { r.delVar(name) }

// Options returns the names of the options of the set builtin, and those of
// the shopt builtin.
func Options() (set, shopt []string) {
	for _, i := range posixOptOrder {
		set = append(set, posixOptsTable[i].name)
	}
	for _, opt := range bashOptsTable {
		shopt = append(shopt, opt.name)
	}
	slices.Sort(shopt)
	return set, shopt
}

// Signals returns the names which the trap builtin takes.
func Signals() []string {
	list := []string{"EXIT"}
	for _, sig := range allSignals() {
		list = append(list, "SIG"+signalName(sig))
	}
	return append(list, "DEBUG", "ERR", "RETURN")
}

// Builtins returns the names of the builtins which are enabled, and of
// those which aren't, along with the topics which help knows.
func (r *Runner) Builtins() (enabled, disabled, topics []string) {
	topics = slices.Sorted(maps.Keys(helpTable))
	for _, name := range topics {
		if bashBuiltin(name) {
			if r.disabledBuiltins[name] {
				disabled = append(disabled, name)
			} else {
				enabled = append(enabled, name)
			}
		}
	}
	return enabled, disabled, topics
}
