// Copyright (c) 2017, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

package interp

import (
	"context"
	"fmt"

	"github.com/bn4t/bsh/internal/sh/syntax"
)

const illegalTok = 0

// maxTestNesting is how deeply the arguments of test may be nested in
// parentheses, so that a long list of them cannot overflow the Go stack.
const maxTestNesting = 10_000

// classicTest evaluates the arguments of test and [. Like in Bash, their
// number decides what up to four arguments mean, so that operands which look
// like operators work: [ "$1" = -n ] compares strings, and [ ! = ! ] is true.
// Operators are all evaluated, even if the result of -a and -o is clear, as
// are any errors.
type classicTest struct {
	r     *Runner
	ctx   context.Context
	args  []string
	pos   int
	depth int
	err   string // the first error, which ends the test

	// quick is set to fail instead of running tests which need a context or
	// may have effects.
	quick bool
}

func (t *classicTest) fail(format string, a ...any) bool {
	if t.err == "" {
		t.err = fmt.Sprintf(format, a...)
	}
	t.pos = len(t.args)
	return false
}

func (t *classicTest) eval() bool {
	args := t.args
	switch len(args) {
	case 0:
		return false
	case 1:
		return args[0] != ""
	case 2:
		return t.two(args)
	case 3:
		return t.three(args)
	case 4:
		if args[0] == "!" {
			return !t.three(args[1:])
		}
		if args[0] == "(" && args[3] == ")" {
			return t.two(args[1:3])
		}
	}
	res := t.or()
	if t.pos < len(args) {
		if arg := args[t.pos]; arg != "" && arg[0] == '-' {
			return t.fail("syntax error: `%s' unexpected", arg)
		}
		return t.fail("too many arguments")
	}
	return res
}

func (t *classicTest) two(args []string) bool {
	if args[0] == "!" {
		return args[1] == ""
	}
	if op := testUnaryOp(args[0]); op != illegalTok && op != syntax.TsParen {
		return t.unary(op, args[1])
	}
	return t.fail("%s: unary operator expected", args[0])
}

func (t *classicTest) three(args []string) bool {
	switch op := testBinaryOp(args[1]); op {
	case illegalTok:
	case syntax.AndTest:
		return args[0] != "" && args[2] != ""
	case syntax.OrTest:
		return args[0] != "" || args[2] != ""
	default:
		return t.binary(op, args[0], args[2])
	}
	if args[0] == "!" {
		return !t.two(args[1:])
	}
	if args[0] == "(" && args[2] == ")" {
		return args[1] != ""
	}
	return t.fail("%s: binary operator expected", args[1])
}

func (t *classicTest) unary(op syntax.UnTestOperator, arg string) bool {
	if op == syntax.TsFdTerm {
		if _, ok := testInt(arg); !ok {
			return t.fail("%s: integer expected", arg)
		}
	}
	if t.quick {
		res, ok := t.r.quickUnTest(op, arg)
		if !ok {
			return t.fail("not supported")
		}
		return res
	}
	return t.r.unTest(t.ctx, op, arg)
}

func (t *classicTest) binary(op syntax.BinTestOperator, x, y string) bool {
	switch op {
	case syntax.TsNewer, syntax.TsOlder, syntax.TsDevIno:
		if t.quick && !t.r.defaultFiles {
			return t.fail("not supported")
		}
	}
	if op < syntax.TsEql || op > syntax.TsGtr {
		return t.r.binTest(t.ctx, op, x, y)
	}
	m, ok := testInt(x)
	if !ok {
		return t.fail("%s: integer expected", x)
	}
	n, ok := testInt(y)
	if !ok {
		return t.fail("%s: integer expected", y)
	}
	return compareInts(op, m, n)
}

// next returns the current argument if it is the given one, moving past it.
func (t *classicTest) next(arg string) bool {
	if t.pos < len(t.args) && t.args[t.pos] == arg {
		t.pos++
		return true
	}
	return false
}

func (t *classicTest) or() bool {
	res := t.and()
	for t.next("-o") {
		res = t.and() || res
	}
	return res
}

func (t *classicTest) and() bool {
	res := t.term()
	for t.next("-a") {
		res = t.term() && res
	}
	return res
}

func (t *classicTest) term() bool {
	negated := false
	for t.next("!") {
		negated = !negated
	}
	rest := t.args[t.pos:]
	if len(rest) == 0 {
		return t.fail("argument expected")
	}
	res := false
	if t.next("(") {
		if t.depth++; t.depth > maxTestNesting {
			return t.fail("nesting is deeper than %d levels", maxTestNesting)
		}
		res = t.or()
		t.depth--
		if !t.next(")") {
			if t.pos < len(t.args) {
				return t.fail("`)' expected, found %s", t.args[t.pos])
			}
			return t.fail("`)' expected")
		}
		return res != negated
	}
	if len(rest) >= 3 {
		if op := testBinaryOp(rest[1]); op != illegalTok && op != syntax.AndTest && op != syntax.OrTest {
			t.pos += 3
			res = t.binary(op, rest[0], rest[2])
			return res != negated
		}
	}
	if len(rest) >= 2 {
		if op := testUnaryOp(rest[0]); op == syntax.TsFdTerm && (rest[1] == "-a" || rest[1] == "-o") {
			t.pos++
			return t.unary(op, "1") != negated
		} else if op != illegalTok {
			t.pos += 2
			res = t.unary(op, rest[1])
			return res != negated
		}
	}
	t.pos++
	return (rest[0] != "") != negated
}

// expandedWord returns a word for an argument which was already expanded,
// so that expanding it again keeps it as-is, including any backslashes.
func expandedWord(s string) *syntax.Word {
	w := &struct {
		word  syntax.Word
		part  syntax.SglQuoted
		parts [1]syntax.WordPart
	}{part: syntax.SglQuoted{Value: s}}
	w.parts[0] = &w.part
	w.word.Parts = w.parts[:]
	return &w.word
}

// testUnaryOp is an exact copy of syntax's.
func testUnaryOp(val string) syntax.UnTestOperator {
	switch val {
	case "!":
		return syntax.TsNot
	case "(":
		return syntax.TsParen
	case "-e", "-a":
		return syntax.TsExists
	case "-f":
		return syntax.TsRegFile
	case "-d":
		return syntax.TsDirect
	case "-c":
		return syntax.TsCharSp
	case "-b":
		return syntax.TsBlckSp
	case "-p":
		return syntax.TsNmPipe
	case "-S":
		return syntax.TsSocket
	case "-L", "-h":
		return syntax.TsSmbLink
	case "-k":
		return syntax.TsSticky
	case "-g":
		return syntax.TsGIDSet
	case "-u":
		return syntax.TsUIDSet
	case "-G":
		return syntax.TsGrpOwn
	case "-O":
		return syntax.TsUsrOwn
	case "-N":
		return syntax.TsModif
	case "-r":
		return syntax.TsRead
	case "-w":
		return syntax.TsWrite
	case "-x":
		return syntax.TsExec
	case "-s":
		return syntax.TsNoEmpty
	case "-t":
		return syntax.TsFdTerm
	case "-z":
		return syntax.TsEmpStr
	case "-n":
		return syntax.TsNempStr
	case "-o":
		return syntax.TsOptSet
	case "-v":
		return syntax.TsVarSet
	case "-R":
		return syntax.TsRefVar
	default:
		return illegalTok
	}
}

// testBinaryOp is like syntax's, but with -a and -o, and without =~.
func testBinaryOp(val string) syntax.BinTestOperator {
	switch val {
	case "-a":
		return syntax.AndTest
	case "-o":
		return syntax.OrTest
	case "==", "=":
		return syntax.TsMatch
	case "!=":
		return syntax.TsNoMatch
	case "<":
		return syntax.TsBefore
	case ">":
		return syntax.TsAfter
	case "-nt":
		return syntax.TsNewer
	case "-ot":
		return syntax.TsOlder
	case "-ef":
		return syntax.TsDevIno
	case "-eq":
		return syntax.TsEql
	case "-ne":
		return syntax.TsNeq
	case "-le":
		return syntax.TsLeq
	case "-ge":
		return syntax.TsGeq
	case "-lt":
		return syntax.TsLss
	case "-gt":
		return syntax.TsGtr
	default:
		return illegalTok
	}
}
