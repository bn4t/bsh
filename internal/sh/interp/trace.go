package interp

import (
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// trace prints what is about to run, for the -x option.
func (r *Runner) trace(line string) {
	out := r.stderr
	if fd, err := strconv.Atoi(r.envGet("BASH_XTRACEFD")); err == nil {
		switch fd {
		case 1:
			out = r.stdout
		case 2:
		default:
			if w := r.fds[fd].w; w != nil {
				out = w
			}
		}
	}
	io.WriteString(out, r.tracePrefix()+line+"\n")
}

// tracePrefix expands PS4, whose first character is repeated for each command
// substitution, eval and the like that the shell is in.
func (r *Runner) tracePrefix() string {
	ps4 := r.envGet("PS4")
	if strings.ContainsAny(ps4, "$`\\") {
		if word, err := newParser().Document(strings.NewReader(ps4)); err == nil && word != nil {
			exit, lastExit, lastExpandExit := r.exit, r.lastExit, r.lastExpandExit
			r.opts[optXTrace] = false
			ps4 = r.document(word)
			r.opts[optXTrace] = true
			r.exit, r.lastExit, r.lastExpandExit = exit, lastExit, lastExpandExit
		}
	}
	if ps4 == "" || r.traceDepth == 0 {
		return ps4
	}
	_, size := utf8.DecodeRuneInString(ps4)
	return strings.Repeat(ps4[:size], r.traceDepth) + ps4
}

// traceAssign traces an assignment, and returns it with its value expanded.
func (r *Runner) traceAssign(as *syntax.Assign) *syntax.Assign {
	if as.Value == nil {
		r.trace(nodeSource(as)) // like Bash, print the source of an array
		return as
	}
	expanded := *as
	exiting := r.exit.exiting
	str := r.assignWord(as.Value)
	if r.exit.exiting && !exiting {
		return as
	}
	expanded.Value = expandedWord(str)
	r.trace(string(appendQuoted([]byte(assignTarget(as)), str)))
	return &expanded
}

// assignTarget returns what an assignment assigns to, up to the "=".
func assignTarget(as *syntax.Assign) string {
	return nodeSource(&syntax.Assign{Name: as.Name, Index: as.Index, Append: as.Append})
}

// traceArithm traces an expression of a C-style loop.
func (r *Runner) traceArithm(expr syntax.ArithmExpr) {
	if r.opts[optXTrace] {
		r.trace("(( " + arithmSource(expr) + " ))")
	}
}

// traceTest traces a condition within [[ ]], with its operands expanded.
func (r *Runner) traceTest(negated bool, op string, operands ...string) {
	if !r.opts[optXTrace] {
		return
	}
	for i, s := range operands {
		if s == "" {
			operands[i] = "''"
		}
	}
	line := op + " " + operands[0]
	if len(operands) > 1 {
		line = operands[0] + " " + op + " " + operands[1]
	}
	if negated {
		line = "! " + line
	}
	r.trace("[[ " + line + " ]]")
}

// loopSource returns the first line of a loop over words.
func loopSource(y *syntax.WordIter) string {
	line := "for " + y.Name.Value + " in"
	if !y.InPos.IsValid() {
		return line + ` "$@"`
	}
	for _, item := range y.Items {
		line += " " + nodeSource(item)
	}
	return line
}

// nodeSource returns the source of a node, formatted.
func nodeSource(node syntax.Node) string {
	var sb strings.Builder
	if err := syntax.NewPrinter().Print(&sb, node); err != nil {
		panic(err)
	}
	return sb.String()
}

// arithmSource returns the source of an arithmetic expression, which either
// has a space around each of its operators or none.
func arithmSource(expr syntax.ArithmExpr) string {
	// The printer only prints an arithmetic expression as part of a parent
	// node. The keyword borrows its position to stay on the same line.
	source := strings.TrimPrefix(nodeSource(&syntax.LetClause{
		Let:   expr.Pos(),
		Exprs: []syntax.ArithmExpr{expr},
	}), "let ")
	if int(expr.End().Offset())-int(expr.Pos().Offset()) > len(source) {
		spaced := nodeSource(&syntax.ArithmCmd{Left: expr.Pos(), X: expr})
		return strings.TrimSuffix(strings.TrimPrefix(spaced, "(("), "))")
	}
	return source
}

// arithmCmdSource is [arithmSource] for a command, along with what space
// there is between the parentheses and the expression.
func arithmCmdSource(cm *syntax.ArithmCmd) string {
	source := arithmSource(cm.X)
	if !cm.Right.IsValid() {
		return source // of a C-style loop; see [Runner.debugArithm]
	}
	before := int(cm.X.Pos().Offset()) - int(cm.Left.Offset()) - len("((")
	after := int(cm.Right.Offset()) - int(cm.X.End().Offset())
	return strings.Repeat(" ", max(before, 0)) + source + strings.Repeat(" ", max(after, 0))
}

// traceFields quotes the fields of a command.
func traceFields(fields []string) string {
	var line []byte
	for i, field := range fields {
		if i > 0 {
			line = append(line, ' ')
		}
		if field == "" {
			line = append(line, "''"...)
		} else {
			line = appendQuoted(line, field)
		}
	}
	return string(line)
}

// appendQuoted quotes a word where needed, the way Bash does when tracing and
// when listing variables. Null bytes are dropped, as Bash strings cannot hold
// them.
func appendQuoted(dst []byte, s string) []byte {
	s = strings.ReplaceAll(s, "\x00", "")
	switch {
	case expand.NeedsAnsiCQuote(s):
		return expand.AppendAnsiCQuote(dst, s)
	case hasMeta(s):
		return append(dst, singleQuoted(s)...)
	}
	return append(dst, s...)
}
