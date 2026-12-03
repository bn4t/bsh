// Copyright (c) 2017, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

package interp

import (
	"fmt"

	"github.com/bn4t/bsh/internal/sh/syntax"
)

const illegalTok = 0

// maxTestNesting is how deeply test expressions may be nested,
// such as via many "!" or "-a" arguments,
// so that a long list of arguments cannot overflow the Go stack.
const maxTestNesting = 10_000

type testParser struct {
	eof bool
	val string
	rem []string

	depth int

	err func(err error)
}

func (p *testParser) errf(format string, a ...any) {
	p.err(fmt.Errorf(format, a...))
}

func (p *testParser) next() {
	if p.eof || len(p.rem) == 0 {
		p.eof = true
		p.val = ""
		return
	}
	p.val = p.rem[0]
	p.rem = p.rem[1:]
}

func (p *testParser) followWord(fval string) *syntax.Word {
	if p.eof {
		p.errf("%s must be followed by a word", fval)
	}
	w := expandedWord(p.val)
	p.next()
	return w
}

// posixTest decides test and [ with up to four arguments by their number,
// as POSIX and bash do, so that operands which look like operators work:
// [ "$1" = -n ] compares strings, and [ ! = ! ] is true. It reports false
// when the general grammar should parse the arguments instead.
func posixTest(args []string) (syntax.TestExpr, bool) {
	not := func(x syntax.TestExpr, ok bool) (syntax.TestExpr, bool) {
		if !ok {
			return nil, false
		}
		return &syntax.UnaryTest{Op: syntax.TsNot, X: x}, true
	}
	switch len(args) {
	case 1:
		return expandedWord(args[0]), true
	case 2:
		if args[0] == "!" {
			return not(expandedWord(args[1]), true)
		}
		if op := testUnaryOp(args[0]); op != illegalTok && op != syntax.TsParen {
			return &syntax.UnaryTest{Op: op, X: expandedWord(args[1])}, true
		}
	case 3:
		if op := testBinaryOp(args[1]); op != illegalTok {
			return &syntax.BinaryTest{Op: op, X: expandedWord(args[0]), Y: expandedWord(args[2])}, true
		}
		if args[0] == "!" {
			return not(posixTest(args[1:]))
		}
		if args[0] == "(" && args[2] == ")" {
			return expandedWord(args[1]), true
		}
	case 4:
		if args[0] == "!" {
			return not(posixTest(args[1:]))
		}
		if args[0] == "(" && args[3] == ")" {
			return posixTest(args[1:3])
		}
	}
	return nil, false
}

// expandedWord returns a word for an argument which was already expanded,
// so that expanding it again keeps it as-is, including any backslashes.
func expandedWord(s string) *syntax.Word {
	return &syntax.Word{Parts: []syntax.WordPart{&syntax.SglQuoted{Value: s}}}
}

func (p *testParser) classicTest(fval string, pastAndOr bool) syntax.TestExpr {
	p.depth++
	defer func() { p.depth-- }()
	if p.depth > maxTestNesting {
		p.errf("nesting is deeper than %d levels", maxTestNesting)
		// Stop parsing, ignoring any further errors caused by doing so.
		p.eof, p.val, p.rem = true, "", nil
		p.err = func(error) {}
		return nil
	}
	if !pastAndOr {
		// -o joins lists of -a, which binds tighter, from the left.
		return p.classicAndOr(fval, "-o")
	}
	left := p.testExprBase(fval)
	if left == nil || p.eof || p.val == ")" || p.val == "-a" || p.val == "-o" {
		return left
	}
	opStr := p.val
	op := testBinaryOp(p.val)
	if op == illegalTok {
		p.errf("not a valid test operator: %#q", p.val)
	}
	b := &syntax.BinaryTest{
		Op: op,
		X:  left,
	}
	p.next()
	b.Y = p.followWord(opStr)
	return b
}

// classicAndOr parses operands joined by opStr, "-o" or "-a".
func (p *testParser) classicAndOr(fval, opStr string) syntax.TestExpr {
	operand := func(fval string) syntax.TestExpr {
		if opStr == "-o" {
			return p.classicAndOr(fval, "-a")
		}
		return p.classicTest(fval, true)
	}
	left := operand(fval)
	// Each link nests the tree one level deeper on the left.
	oldDepth := p.depth
	defer func() { p.depth = oldDepth }()
	for left != nil && !p.eof && p.val == opStr {
		if p.depth++; p.depth > maxTestNesting {
			p.errf("nesting is deeper than %d levels", maxTestNesting)
			p.eof, p.val, p.rem = true, "", nil
			p.err = func(error) {}
			return nil
		}
		b := &syntax.BinaryTest{Op: testBinaryOp(opStr), X: left}
		p.next()
		if b.Y = operand(opStr); b.Y == nil {
			p.errf("%s must be followed by an expression", opStr)
		}
		left = b
	}
	return left
}

func (p *testParser) testExprBase(fval string) syntax.TestExpr {
	if p.eof || p.val == ")" {
		return nil
	}
	op := testUnaryOp(p.val)
	switch op {
	case syntax.TsNot:
		u := &syntax.UnaryTest{Op: op}
		p.next()
		u.X = p.classicTest(op.String(), false)
		return u
	case syntax.TsParen:
		pe := &syntax.ParenTest{}
		p.next()
		pe.X = p.classicTest(op.String(), false)
		if p.val != ")" {
			p.errf("reached %s without matching '(' with ')'", p.val)
		}
		p.next()
		return pe
	case illegalTok:
		return p.followWord(fval)
	default:
		u := &syntax.UnaryTest{Op: op}
		p.next()
		if p.eof {
			// make [ -e ] fall back to [ -n -e ], i.e. use
			// the operator as an argument
			return expandedWord(op.String())
		}
		u.X = p.followWord(op.String())
		return u
	}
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
