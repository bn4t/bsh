// Copyright (c) 2017, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

package interp

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/internal"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// condTest evaluates the expression of [[ and returns its status: 0 if it is
// true, 1 if it is false, and 2 for an operand which isn't valid. Like in Bash,
// && and || only expand and evaluate their right operand if they need to.
// negated is set for the operand of a !, which is only traced along with it.
//
// If expanding a word fails, [Runner.exit] says so and the result has no
// meaning.
func (r *Runner) condTest(ctx context.Context, expr syntax.TestExpr, negated bool) uint8 {
	// Nested test expressions are on the Go stack like nested statements.
	r.stmtDepth++
	defer func() { r.stmtDepth-- }()
	switch x := expr.(type) {
	case *syntax.Word:
		str := r.literal(x)
		if !r.exit.ok() {
			return 1
		}
		r.traceTest(negated, "-n", str)
		return falseStatus(str != "")
	case *syntax.ParenTest:
		return r.condTest(ctx, x.X, false)
	case *syntax.UnaryTest:
		if x.Op == syntax.TsNot {
			return falseStatus(r.condTest(ctx, x.X, !negated) != 0)
		}
		word := x.X.(*syntax.Word)
		str := r.literal(word)
		if !r.exit.ok() {
			return 1
		}
		r.traceTest(negated, x.Op.String(), str)
		switch x.Op {
		case syntax.TsVarSet:
			return falseStatus(r.varIsSet(str, elemWord(word)))
		case syntax.TsFdTerm:
			if _, ok := testInt(str); !ok {
				r.errf("[[: %s: integer expected\n", str)
				return 2
			}
		}
		return falseStatus(r.unTest(ctx, x.Op, str))
	case *syntax.BinaryTest:
		if x.Op == syntax.AndTest || x.Op == syntax.OrTest {
			code := r.condTest(ctx, x.X, false)
			if r.exit.ok() && (code == 0) == (x.Op == syntax.AndTest) {
				code = r.condTest(ctx, x.Y, false)
			}
			return code
		}
		left := r.literal(x.X.(*syntax.Word))
		if !r.exit.ok() {
			return 1
		}
		expandRight := r.literal
		switch x.Op {
		case syntax.TsMatchShort, syntax.TsMatch, syntax.TsNoMatch:
			expandRight = r.pattern
		case syntax.TsReMatch:
			expandRight = r.regexpWord
		}
		right := expandRight(x.Y.(*syntax.Word))
		if !r.exit.ok() {
			return 1
		}
		r.traceTest(negated, x.Op.String(), left, right)
		switch x.Op {
		case syntax.TsMatchShort, syntax.TsMatch, syntax.TsNoMatch:
			return falseStatus(r.match(right, left, true) == (x.Op != syntax.TsNoMatch))
		case syntax.TsReMatch:
			return r.regexpMatch(left, right)
		case syntax.TsEql, syntax.TsNeq, syntax.TsLeq, syntax.TsGeq, syntax.TsLss, syntax.TsGtr:
			m, ok := r.condInt(left)
			if !ok {
				return 1
			}
			n, ok := r.condInt(right)
			return falseStatus(ok && compareInts(x.Op, m, n))
		}
		return falseStatus(r.binTest(ctx, x.Op, left, right))
	}
	return 1
}

// falseStatus returns the exit status of a test.
func falseStatus(res bool) uint8 {
	if res {
		return 0
	}
	return 1
}

// condInt evaluates an operand of an operator like -eq in [[, which is an
// arithmetic expression. After an error the test is false, but goes on.
func (r *Runner) condInt(s string) (int64, bool) {
	if plainInt(s) {
		return expand.ParseArithmNum(s)
	}
	n, err := expand.ArithmString(r.ecfg, "[[", s)
	if err != nil {
		code := r.exit.code
		r.arithmErr(err)
		if !r.exit.exiting {
			r.exit.code = code
		}
		return 0, false
	}
	return int64(n), true
}

// testInt parses an integer as test and [ accept it: optional whitespace
// around an optionally signed run of digits which fits into 64 bits.
func testInt(s string) (int64, bool) {
	const space = " \t\n\v\f\r"
	if s != "" && (s[0] <= ' ' || s[len(s)-1] <= ' ') {
		s = strings.Trim(s, space)
	}
	digits, neg := s, false
	if s != "" && (s[0] == '-' || s[0] == '+') {
		digits, neg = s[1:], s[0] == '-'
	}
	if digits == "" {
		return 0, false
	}
	n := uint64(0)
	for i := range len(digits) {
		d := uint64(digits[i] - '0')
		if d > 9 || n > (math.MaxUint64-d)/10 {
			return 0, false
		}
		n = n*10 + d
	}
	if neg {
		return -int64(n), n <= -math.MinInt64
	}
	return int64(n), n <= math.MaxInt64
}

// compareInts evaluates an operator like -eq.
func compareInts(op syntax.BinTestOperator, m, n int64) bool {
	switch op {
	case syntax.TsEql:
		return m == n
	case syntax.TsNeq:
		return m != n
	case syntax.TsLeq:
		return m <= n
	case syntax.TsGeq:
		return m >= n
	case syntax.TsLss:
		return m < n
	case syntax.TsGtr:
		return m > n
	}
	panic(fmt.Sprintf("unexpected integer comparison: %q", op))
}

// regexpWord expands the right-hand side of [[ str =~ regexp ]]. Like in
// Bash, quoted parts match literally, including escaped characters.
func (r *Runner) regexpWord(word *syntax.Word) string {
	var b regexpBuilder
	for _, wp := range word.Parts {
		switch wp := wp.(type) {
		case *syntax.Lit:
			b.addLit(wp.Value)
		case *syntax.SglQuoted, *syntax.DblQuoted:
			b.add(r.literal(&syntax.Word{Parts: []syntax.WordPart{wp}}), true)
		default:
			b.add(r.literal(&syntax.Word{Parts: []syntax.WordPart{wp}}), false)
		}
	}
	return string(b.buf)
}

// regexpBuilder joins the parts of a word into a regular expression.
type regexpBuilder struct {
	buf []byte
	// class is how far into a bracket expression the parts are, where quoting
	// has no effect as a backslash would only be another character: 0 if
	// outside of any, 1 at its start, 2 after a ^, and 3 after that.
	class uint8
	named byte // within a class like [:alpha:], the character after the bracket
	start int  // the offset of what follows that
	esc   bool // after a backslash which came from an expansion
}

// addLit adds text of the script itself, where a backslash quotes.
func (b *regexpBuilder) addLit(s string) {
	for {
		before, escaped, after, ok := internal.CutEscape(s)
		if !ok {
			b.add(s, false)
			return
		}
		b.add(before, false)
		b.add(escaped, true)
		s = after
	}
}

func (b *regexpBuilder) add(s string, quoted bool) {
	for i := range len(s) {
		c := s[i]
		switch {
		case b.named != 0: // up to :]
			if c == ']' && len(b.buf) > b.start && b.buf[len(b.buf)-1] == b.named {
				b.named = 0
			}
		case b.class > 0:
			switch {
			case c == '^' && b.class == 1:
				b.class = 2
			case c == ']' && b.class == 3 && !quoted:
				b.class = 0
			case (c == ':' || c == '.' || c == '=') && b.class == 3 && !quoted && b.buf[len(b.buf)-1] == '[':
				b.named, b.start = c, len(b.buf)+1
			default:
				b.class = 3
			}
		case b.esc:
			b.esc = false
		case quoted:
			if strings.IndexByte(`^$.[]()|*+?{}\`, c) >= 0 {
				b.buf = append(b.buf, '\\')
			}
		case c == '\\':
			b.esc = true
		case c == '[':
			b.class = 1
		}
		b.buf = append(b.buf, c)
	}
}

// regexpMatch matches a string against the result of [Runner.regexpWord].
func (r *Runner) regexpMatch(str, expr string) uint8 {
	var m []string
	re, err := r.regexp(expr)
	if err == nil {
		m, err = re.Match(str)
	}
	if err != nil {
		r.errf("[[: %v\n", err)
		return 2
	}
	r.setRematch(r.rematchSym(), m)
	return falseStatus(m != nil)
}

func (r *Runner) regexp(expr string) (*internal.PosixRegexp, error) {
	return internal.CompilePosixRegexp(expr, r.opts[optNoCaseMatch])
}

// setRematch sets BASH_REMATCH, which is empty without a match. The symbol is
// nil unless compiled code uses any.
func (r *Runner) setRematch(s *symbol, m []string) {
	if s != nil {
		if vr := r.modifiableSym(s); vr != nil && vr.Kind == expand.Indexed {
			vr.List, vr.Indexes, vr.Set, vr.epoch = m, nil, true, 0
			return
		}
	}
	r.setVar("BASH_REMATCH", expand.Variable{Set: true, Kind: expand.Indexed, List: m})
}

func (r *Runner) rematchSym() *symbol {
	if r.syms == nil {
		return nil
	}
	return r.syms.symbol("BASH_REMATCH")
}

// binTest evaluates a binary operator of [, or one of [[ which does the same.
func (r *Runner) binTest(ctx context.Context, op syntax.BinTestOperator, x, y string) bool {
	switch op {
	case syntax.TsMatchShort, syntax.TsMatch:
		return x == y
	case syntax.TsNoMatch:
		return x != y
	case syntax.TsBefore:
		return x < y
	case syntax.TsAfter:
		return x > y
	case syntax.TsNewer, syntax.TsOlder, syntax.TsDevIno:
		return r.compareFiles(ctx, op, x, y)
	default:
		// Should only happen if we forgot a case above.
		panic(fmt.Sprintf("unexpected binary test operator: %q", op))
	}
}

// unTest evaluates a unary operator other than !.
func (r *Runner) unTest(ctx context.Context, op syntax.UnTestOperator, x string) bool {
	switch op {
	case syntax.TsFdTerm:
		fd, _ := testInt(x)
		return r.isTerminal(fd)
	case syntax.TsEmpStr:
		return x == ""
	case syntax.TsNempStr:
		return x != ""
	case syntax.TsOptSet:
		if opt := r.posixOptByName(x); opt != nil {
			return *opt
		}
		return false
	case syntax.TsVarSet:
		return r.varIsSet(x, false)
	case syntax.TsRefVar:
		vr := r.lookupVar(x)
		return vr.Kind == expand.NameRef && vr.Str != ""
	}
	return r.fileTest(ctx, op, x)
}

// varIsSet implements -v. Like in Bash, the subscript of an associative array
// is expanded, as in [ -v 'a[$x]' ], unless expanded is set as it already was.
func (r *Runner) varIsSet(arg string, expanded bool) bool {
	if name, sub, ok := cutElemSubscript(arg); ok {
		if _, vr := r.resolveName(name); expanded && vr.Kind == expand.Associative {
			_, ok := vr.Map[sub]
			return ok
		}
		_, set := r.lookupElem(name, sub)
		return set
	}
	if n, ok := testInt(arg); ok {
		return n >= 0 && n <= int64(len(r.Params))
	}
	if !syntax.ValidName(arg) {
		return false
	}
	_, vr := r.resolveName(arg)
	return isSet(&vr)
}

// isSet reports whether a variable has a value, which for arrays is that of
// their first element.
func isSet(vr *expand.Variable) bool {
	switch vr.Kind {
	case expand.Indexed:
		_, ok := internal.IndexedElem(vr.List, vr.Indexes, 0)
		return ok
	case expand.Associative:
		_, ok := vr.Map["0"]
		return ok
	}
	return vr.IsSet()
}

// elemWord reports whether a word is an array element like a[$x] as written,
// rather than as the result of an expansion.
func elemWord(word *syntax.Word) bool {
	text := "" // up to the first quote or expansion
	for _, part := range word.Parts {
		lit, ok := part.(*syntax.Lit)
		if !ok {
			break
		}
		text += lit.Value
	}
	name, _, ok := strings.Cut(text, "[")
	if !ok || !syntax.ValidName(name) {
		return false
	}
	last, ok := word.Parts[len(word.Parts)-1].(*syntax.Lit)
	return ok && strings.HasSuffix(last.Value, "]")
}
