// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp

import (
	"context"
	"io"
	"iter"
	"strings"

	"github.com/bn4t/bsh/internal/sh/syntax"
)

// RunScript parses and runs a program one line at a time, as bash does.
// Everything before a syntax error thus runs, and an alias applies to the lines
// after the one which defines it. A syntax error is given to report, and ends
// the program with status 2.
//
// If src has a method Done, which reports whether there is nothing left to read,
// the last program of a -c string can run in place of the shell.
//
// Other than that, it is like calling [Runner.Run] on a [*syntax.File] named name.
func (r *Runner) RunScript(ctx context.Context, src io.Reader, name string, report func(error)) error {
	return r.run(ctx, &syntax.File{Name: name}, func() {
		lines := r.newParser().Lines(src, name)
		if src, ok := src.(interface{ Done() bool }); ok {
			all := lines
			lines = func(yield func([]*syntax.Stmt, error) bool) {
				for stmts, err := range all {
					if src.Done() {
						r.setLastCommand(stmts)
					}
					if !yield(stmts, err) {
						return
					}
				}
			}
		}
		r.scriptLines(ctx, lines, report)
	})
}

// Alias returns the text of an alias, if there is one and aliases are expanded.
func (r *Runner) Alias(name string) (string, bool) {
	if !r.opts[optExpandAliases] {
		return "", false
	}
	text, ok := r.alias[name]
	return text, ok
}

// usesAliases reports whether aliases may change how code is parsed, which takes
// parsing each line only once the ones before it ran.
func (r *Runner) usesAliases(src string) bool {
	return r.opts[optExpandAliases] && len(r.alias) > 0 || strings.Contains(src, "alias")
}

// newParser is like the function newParser, but it expands aliases too.
func (r *Runner) newParser(options ...syntax.ParserOption) *syntax.Parser {
	return newParser(append(options, syntax.Aliases(r.Alias))...)
}

// scriptLines is like [Runner.scriptStmts] for the lines of a script which is
// still being parsed.
func (r *Runner) scriptLines(ctx context.Context, lines iter.Seq2[[]*syntax.Stmt, error], report func(error)) {
	for stmts, err := range lines {
		if err != nil {
			report(err)
			r.exit = exitStatus{code: 2}
			return
		}
		r.scriptStmts(ctx, stmts)
		if r.stop(ctx) && !r.opts[optNoExec] { // which still finds syntax errors
			return
		}
	}
}

// aliasedCode returns the source of a substitution's commands if aliases may
// change what they mean. Like bash, which parses them when it runs them, they
// use the aliases of that time; see [syntax.Aliases].
func (r *Runner) aliasedCode(stmts []*syntax.Stmt) (src string, ok bool) {
	name := func(stmt *syntax.Stmt) string {
		if cm, ok := stmt.Cmd.(*syntax.CallExpr); ok && len(cm.Args) > 0 {
			return cm.Args[0].Lit()
		}
		return ""
	}
	found := false
	for i := 0; i < len(stmts)-1 && !found; i++ {
		// The next lines may use the aliases which this one defines.
		switch name(stmts[i]) {
		case "shopt":
			found = true
		case "alias", "eval", "source", ".":
			found = r.opts[optExpandAliases]
		}
	}
	if !found && (!r.opts[optExpandAliases] || len(r.alias) == 0) {
		return "", false
	}
	for i := 0; i < len(stmts) && !found; i++ {
		syntax.Walk(stmts[i], func(node syntax.Node) bool {
			switch node := node.(type) {
			case *syntax.CmdSubst, *syntax.ProcSubst:
				return false // up to when that runs
			case *syntax.Stmt:
				_, found = r.alias[name(node)]
			case *syntax.DeclClause:
				_, found = r.alias[node.Variant.Value]
			}
			return !found
		})
	}
	if !found {
		return "", false
	}
	var sb strings.Builder
	if err := syntax.NewPrinter().Print(&sb, &syntax.File{Stmts: stmts}); err != nil {
		return "", false
	}
	return sb.String(), true
}

// runAliasedCode runs the result of [Runner.aliasedCode].
func (r *Runner) runAliasedCode(ctx context.Context, stmts []*syntax.Stmt, src string) {
	// An alias like p='echo $(p)' never ends.
	if !r.enterCall("command substitution", &r.evalDepth) {
		return
	}
	defer func() { r.evalDepth-- }()
	lines := r.newParser(syntax.StartLine(stmts[0].Pos().Line())).Lines(strings.NewReader(src), "")
	r.scriptLines(ctx, lines, func(err error) { r.syntaxErr("command substitution", "", err) })
}
