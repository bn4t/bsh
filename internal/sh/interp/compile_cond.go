// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp

import (
	"context"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/internal"
	"github.com/bn4t/bsh/internal/sh/pattern"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// The compiled form of [[, [ and let.

// arithmString compiles a string without expansions which is evaluated as an
// arithmetic expression, or returns nil if it can't.
func (c *compiler) arithmString(str string) syntax.ArithmExpr {
	if strings.ContainsAny(str, "$`\\\"'#") {
		return nil
	}
	expr, err := syntax.NewParser().Arithmetic(strings.NewReader(str))
	if err != nil {
		return nil
	}
	return expr
}

// let compiles let with a single argument, unless it is empty. setLast sets $_
// to it.
func (c *compiler) let(expr syntax.ArithmExpr, setLast func(*lastArg)) func(r *Runner) (uint8, bool) {
	if expr == nil {
		return nil
	}
	fn := c.arithmCmd(expr)
	if fn == nil {
		return nil
	}
	return func(r *Runner) (uint8, bool) {
		n, ok := fn(r)
		if ok {
			setLast(&r.lastArg)
		}
		return uint8(boolInt(n == 0)), ok
	}
}

// assignOnce is [compiler.assign] for an assignment whose expressions may have
// effects, as it evaluates them once.
func (c *compiler) assignOnce(as *syntax.Assign) func(r *Runner) bool {
	var fn func(r *Runner) bool
	if !c.withEffects(func() { fn = c.assign(as) }) || fn == nil {
		return fn
	}
	undoFn := undoable(func(r *Runner) (struct{}, bool) { return struct{}{}, fn(r) })
	return func(r *Runner) bool {
		_, ok := undoFn(r)
		return ok
	}
}

func (c *compiler) testClause(cm *syntax.TestClause) func(r *Runner) (uint8, bool) {
	var fn boolFunc
	effects := c.withEffects(func() { fn = c.test(cm.X, true) })
	if fn == nil {
		return nil
	}
	leaf := func(r *Runner) (uint8, bool) {
		res, ok := fn(r)
		return falseStatus(res), ok
	}
	if effects {
		return undoable(leaf)
	}
	return leaf
}

// test compiles the expression in [[ expr ]]. last is set if nothing may be
// evaluated after it, so that it needn't be able to take back its effects.
func (c *compiler) test(expr syntax.TestExpr, last bool) boolFunc {
	switch x := expr.(type) {
	case *syntax.Word:
		return nonEmpty(c.word(x, false))
	case *syntax.ParenTest:
		return c.test(x.X, last)
	case *syntax.UnaryTest:
		return c.unaryTest(x, last)
	case *syntax.BinaryTest:
		if x.Op == syntax.AndTest || x.Op == syntax.OrTest {
			left, right, and := c.test(x.X, false), c.test(x.Y, last), x.Op == syntax.AndTest
			if left == nil || right == nil {
				return nil
			}
			return func(r *Runner) (bool, bool) {
				if res, ok := left(r); !ok || res != and {
					return res, ok
				}
				return right(r)
			}
		}
		xw, yw := x.X.(*syntax.Word), x.Y.(*syntax.Word)
		if op, ok := intTestOps[x.Op]; ok {
			var m, n *intExpr
			effects := c.withEffects(func() { m, n = c.condInt(xw), c.condInt(yw) })
			if m == nil || n == nil {
				return nil
			}
			if effects && !m.constant() && !n.constant() {
				return nil // both are expanded before evaluating either
			}
			fn := binaryInt(op, m, n)
			return func(r *Runner) (bool, bool) {
				n, ok := fn(r)
				return n != 0, ok
			}
		}
		left := c.word(xw, false)
		if left == nil {
			return nil
		}
		switch x.Op {
		case syntax.TsMatchShort, syntax.TsMatch, syntax.TsNoMatch:
			m, want := c.matcher(yw), x.Op != syntax.TsNoMatch
			if m == nil {
				return nil
			}
			return func(r *Runner) (bool, bool) {
				str, ok := left.str(r)
				if !ok || r.opts[optNoCaseMatch] {
					return false, false
				}
				res, ok := m.match(r, str)
				return res == want, ok
			}
		case syntax.TsReMatch:
			return c.regexpTest(left, yw, last)
		}
		right := c.word(yw, false)
		if right == nil {
			return nil
		}
		switch x.Op {
		case syntax.TsNewer, syntax.TsOlder, syntax.TsDevIno:
			return func(r *Runner) (bool, bool) {
				a, ok := left.str(r)
				b, ok2 := right.str(r)
				if !ok || !ok2 || !r.defaultFiles {
					return false, false
				}
				return r.compareFiles(nil, x.Op, a, b), true
			}
		}
		return compareFunc(x.Op, left, right)
	}
	return nil
}

var intTestOps = map[syntax.BinTestOperator]syntax.BinAritOperator{
	syntax.TsEql: syntax.Eql,
	syntax.TsNeq: syntax.Neq,
	syntax.TsLss: syntax.Lss,
	syntax.TsLeq: syntax.Leq,
	syntax.TsGtr: syntax.Gtr,
	syntax.TsGeq: syntax.Geq,
}

// condInt compiles an operand of an operator like -eq in [[, which is an
// arithmetic expression after any expansions.
func (c *compiler) condInt(word *syntax.Word) *intExpr {
	code := c.word(word, false)
	if code == nil {
		return nil
	}
	if str, ok := code.constStr(); ok {
		if strings.Trim(str, " \t\n") == "" {
			return &intExpr{n: 0}
		}
		expr := c.arithmString(str)
		if expr == nil {
			return nil
		}
		return c.arithm(expr)
	}
	if len(code.parts) == 1 && code.parts[0].kind == partInt {
		return code.parts[0].int
	}
	fn := func(r *Runner) (int64, bool) {
		str, ok := code.str(r)
		if !ok {
			return 0, false
		}
		return strInt(str)
	}
	if len(code.parts) == 1 && code.parts[0].kind == partSym {
		s := code.parts[0].sym
		return &intExpr{fn: func(r *Runner) (int64, bool) {
			if vr := r.sym(s); vr.isNum {
				return vr.num, true
			}
			return fn(r)
		}}
	}
	return &intExpr{fn: fn}
}

func (c *compiler) unaryTest(x *syntax.UnaryTest, last bool) boolFunc {
	if x.Op == syntax.TsNot {
		fn := c.test(x.X, last)
		if fn == nil {
			return nil
		}
		return func(r *Runner) (bool, bool) { res, ok := fn(r); return !res, ok }
	}
	xw := x.X.(*syntax.Word)
	word := c.word(xw, false)
	if word == nil {
		return nil
	}
	switch x.Op {
	case syntax.TsEmpStr:
		return func(r *Runner) (bool, bool) { str, ok := word.str(r); return str == "", ok }
	case syntax.TsNempStr:
		return nonEmpty(word)
	case syntax.TsVarSet:
		if name, ok := word.constStr(); ok && syntax.ValidName(name) {
			return c.varSetTest(name)
		}
		elem := elemWord(xw)
		return func(r *Runner) (bool, bool) {
			str, ok := word.str(r)
			if !ok {
				return false, false
			}
			return r.quickVarIsSet(str, elem)
		}
	}
	return func(r *Runner) (bool, bool) {
		str, ok := word.str(r)
		if !ok {
			return false, false
		}
		return r.quickUnTest(x.Op, str)
	}
}

// varSetTest compiles -v for a variable which isn't an array element.
func (c *compiler) varSetTest(name string) boolFunc {
	s := c.varSymbol(name)
	if s == nil {
		return func(r *Runner) (bool, bool) { return r.varIsSet(name, false), true }
	}
	return func(r *Runner) (bool, bool) {
		vr := r.sym(s)
		return isSet(&vr.Variable), vr.Kind != expand.NameRef
	}
}

// quickUnTest is [Runner.unTest] for operators which need no context and have
// no effects, given their operand.
func (r *Runner) quickUnTest(op syntax.UnTestOperator, x string) (res, ok bool) {
	switch op {
	case syntax.TsVarSet:
		return r.quickVarIsSet(x, false)
	case syntax.TsFdTerm:
		if _, ok := testInt(x); !ok {
			return false, false
		}
		fallthrough
	case syntax.TsEmpStr, syntax.TsNempStr, syntax.TsOptSet, syntax.TsRefVar:
		return r.unTest(context.Background(), op, x), true
	}
	return r.quickFileTest(op, x)
}

// quickVarIsSet is [Runner.varIsSet] unless there is anything to expand or
// evaluate in a subscript, which may fail or have effects.
func (r *Runner) quickVarIsSet(arg string, expanded bool) (res, ok bool) {
	if name, sub, ok := cutElemSubscript(arg); ok {
		_, vr := r.resolveName(name)
		if vr.Kind == expand.Associative {
			if !expanded && strings.ContainsAny(sub, "$`\\\"'") {
				return false, false
			}
			_, ok := vr.Map[sub]
			return ok, true
		}
		if i, ok := testInt(sub); ok && i >= 0 && plainInt(sub) && vr.Kind == expand.Indexed {
			_, set := internal.IndexedElem(vr.List, vr.Indexes, int(i))
			return set, true
		}
		return false, false
	}
	return r.varIsSet(arg, false), true
}

// regexpTest compiles =~, whose right side may have any expansions.
func (c *compiler) regexpTest(left *wordCode, word *syntax.Word, last bool) boolFunc {
	parts, ok := c.condParts(word)
	if !ok {
		return nil
	}
	var b regexpBuilder
	static := !slices.ContainsFunc(parts, func(p condPart) bool { return p.dynamic })
	if static {
		c.r.buildRegexp(&b, parts)
	}
	// The last expression used, as most loops only have one.
	var expr string
	var fold bool
	var re *internal.PosixRegexp
	rematch := c.varSymbol("BASH_REMATCH")
	c.usedEffects = c.usedEffects || !last
	return func(r *Runner) (bool, bool) {
		str, ok := left.str(r)
		if !ok || !static && !r.buildRegexp(&b, parts) {
			return false, false
		}
		if re == nil || fold != r.opts[optNoCaseMatch] || !static && expr != string(b.buf) {
			var err error
			expr, fold = string(b.buf), r.opts[optNoCaseMatch]
			if re, err = r.regexp(expr); err != nil {
				re = nil
				return false, false // the interpreter reports it
			}
		}
		m, err := re.Match(str)
		if err != nil {
			return false, false
		}
		if !last {
			vr := r.modifiableSym(rematch)
			if vr == nil {
				return false, false
			}
			r.saveVar(vr)
		}
		r.setRematch(rematch, m)
		return m != nil, true
	}
}

func (r *Runner) buildRegexp(b *regexpBuilder, parts []condPart) bool {
	*b = regexpBuilder{buf: b.buf[:0]}
	for i := range parts {
		p := &parts[i]
		switch {
		case p.dynamic:
			val, ok := p.part.str(r)
			if !ok {
				return false
			}
			b.add(val, p.quoted)
		case p.quoted:
			b.add(p.lit, true)
		default:
			b.addLit(p.lit)
		}
	}
	return true
}

// condPart is part of a pattern or regular expression.
type condPart struct {
	lit     string // the source of an unquoted literal, or the value of a quoted one
	part    wordPart
	dynamic bool // whether to use part instead
	quoted  bool
}

func (c *compiler) condParts(word *syntax.Word) ([]condPart, bool) {
	var parts []condPart
	for _, wp := range word.Parts {
		switch wp := wp.(type) {
		case *syntax.Lit:
			if strings.Contains(wp.Value, "~") {
				return nil, false // which may be a home directory
			}
			parts = append(parts, condPart{lit: wp.Value})
		case *syntax.SglQuoted:
			parts = append(parts, condPart{lit: c.constant(wp), quoted: true})
		default:
			dq, quoted := wp.(*syntax.DblQuoted)
			code := c.word(&syntax.Word{Parts: []syntax.WordPart{wp}}, false)
			if code == nil || quoted && dq.Dollar {
				return nil, false
			}
			for _, part := range code.parts {
				p := condPart{part: part, dynamic: part.kind != partLit, quoted: quoted}
				if !p.dynamic {
					p.lit = part.lit
				}
				parts = append(parts, p)
			}
		}
	}
	return parts, true
}

// dynPattern is a compiled pattern with expansions.
type dynPattern struct {
	parts []condPart

	// If simple is set, the parts are all plain text, other than expansions
	// which aren't quoted, and stars only appear before and after them.
	simple        bool
	before, after bool

	last string // the last pattern and what matches it
	fn   func(string) bool
}

const (
	// maxDynParts limits the parts of a [dynPattern].
	maxDynParts = 8
	// maxDynText limits what they expand to, as quoting may double its size.
	maxDynText = internal.MaxPatternSize/2 - 2
)

func (c *compiler) dynPattern(word *syntax.Word) *dynPattern {
	parts, ok := c.condParts(word)
	if !ok || len(parts) > maxDynParts {
		return nil
	}
	p := &dynPattern{parts: parts, simple: true}
	n := len(parts)
	if first := &parts[0]; !first.dynamic && !first.quoted && strings.HasPrefix(first.lit, "*") {
		p.before, first.lit = true, first.lit[1:]
	}
	if last := &parts[n-1]; !last.dynamic && !last.quoted && strings.HasSuffix(last.lit, "*") && !strings.HasSuffix(last.lit, `\*`) {
		p.after, last.lit = true, last.lit[:len(last.lit)-1]
	}
	for i := range parts {
		if part := &parts[i]; !part.dynamic && !part.quoted && strings.ContainsAny(part.lit, patternChars) {
			p.simple = false
		}
	}
	return p
}

func (p *dynPattern) match(r *Runner, str string) (res, ok bool) {
	if first := &p.parts[0]; len(p.parts) == 1 && first.dynamic {
		text, ok := first.part.str(r)
		if !ok || len(text) > maxDynText {
			return false, false
		}
		if (first.quoted || !strings.ContainsAny(text, patternChars)) && validText(text) {
			return str == text, true
		}
		if first.quoted {
			text = pattern.QuoteWithin(text)
		}
		return p.matchPattern(r, text, str)
	}
	base := len(r.codeBuf)
	defer func() { r.cutCodeBuf(base) }()
	var ends [maxDynParts]int
	simple := p.simple
	for i := range p.parts {
		part := &p.parts[i]
		start := len(r.codeBuf)
		if !part.dynamic {
			r.codeBuf = append(r.codeBuf, part.lit...)
		} else if !part.part.add(r) {
			return false, false
		} else if simple && !part.quoted {
			simple = !strings.ContainsAny(bytesString(r.codeBuf[start:]), patternChars)
		}
		ends[i] = len(r.codeBuf)
	}
	text := bytesString(r.codeBuf[base:])
	if len(text) > maxDynText {
		return false, false
	}
	if simple && validText(text) {
		switch {
		case p.before && p.after:
			return strings.Contains(str, text), true
		case p.before:
			return strings.HasSuffix(str, text), true
		case p.after:
			return strings.HasPrefix(str, text), true
		}
		return str == text, true
	}
	var pat strings.Builder
	if p.before {
		pat.WriteByte('*')
	}
	start := base
	for i := range p.parts {
		text := string(r.codeBuf[start:ends[i]])
		if p.parts[i].quoted {
			text = pattern.QuoteWithin(text)
		}
		pat.WriteString(text)
		start = ends[i]
	}
	if p.after {
		pat.WriteByte('*')
	}
	return p.matchPattern(r, pat.String(), str)
}

// matchPattern matches a string against the pattern which p expanded to.
func (p *dynPattern) matchPattern(r *Runner, pat, str string) (res, ok bool) {
	if !r.opts[optExtGlob] && strings.Contains(pat, "(") {
		return false, false // it depends on the command whether this has a meaning
	}
	if p.fn == nil || p.last != pat {
		fn, err := internal.ExtendedPatternMatcher(pat, pattern.EntireString|pattern.ExtendedOperators)
		if err != nil {
			return false, false // the interpreter may report it
		}
		p.last, p.fn = pat, fn
	}
	return p.fn(str), true
}

// validText reports whether all characters of a text are valid, so that a
// pattern of only this text matches what has the same bytes.
func validText(text string) bool {
	for i := range len(text) {
		if text[i] >= utf8.RuneSelf {
			return !strings.ContainsRune(text[i:], utf8.RuneError)
		}
	}
	return true
}

// classicTest compiles [ and test.
func (c *compiler) classicTest(name string, words []wordCode) func(r *Runner) (uint8, bool) {
	if name == "[" {
		if len(words) == 0 {
			return nil
		}
		if last, _ := words[len(words)-1].constStr(); last != "]" {
			return nil
		}
		words = words[:len(words)-1]
	}
	all := words
	negate := false
	if len(words) == 3 || len(words) == 4 {
		// Only if what follows can't be taken for a binary operator.
		if op, _ := words[0].constStr(); op == "!" && len(words) == 4 {
			negate, words = true, words[1:]
		}
	}
	var fn boolFunc
	switch len(words) {
	case 2:
		op, _ := words[0].constStr()
		if op != "-n" && op != "-z" {
			break
		}
		word := &words[1]
		fn = func(r *Runner) (bool, bool) {
			str, exists, ok := word.field(r)
			return (str == "") == (op == "-z"), exists && ok
		}
	case 3:
		x, y := &words[0], &words[2]
		op, ok := words[1].constStr()
		if !ok {
			break
		}
		switch testBinaryOp(op) {
		case syntax.TsMatchShort, syntax.TsMatch, syntax.TsNoMatch:
			want := testBinaryOp(op) != syntax.TsNoMatch
			fn = func(r *Runner) (bool, bool) {
				a, exists, ok := x.field(r)
				b, exists2, ok2 := y.field(r)
				return (a == b) == want, ok && ok2 && exists && exists2
			}
		case syntax.TsEql, syntax.TsNeq, syntax.TsLss, syntax.TsLeq, syntax.TsGtr, syntax.TsGeq:
			fn = compareFunc(testBinaryOp(op), x, y)
		}
	}
	last := "]"
	var lastWord *wordCode // whose value is the last argument instead
	if name == "test" && len(all) > 0 {
		lastWord = &all[len(all)-1]
	}
	if fn == nil || lastWord != nil && !lastWord.repeatable() {
		return func(r *Runner) (uint8, bool) {
			args, ok := r.appendFields(r.argBuf[:0], all)
			r.argBuf = args[:0]
			if !ok {
				return 0, false
			}
			t := classicTest{r: r, args: args, quick: true}
			res := t.eval()
			if t.err != "" {
				return 0, false
			}
			if name == "test" {
				r.lastArg.setOf(name, args)
			} else {
				r.lastArg.set(last)
			}
			return falseStatus(res), true
		}
	}
	return func(r *Runner) (uint8, bool) {
		res, ok := fn(r)
		if !ok {
			return 0, false
		}
		last := last
		if lastWord != nil {
			last, _, _ = lastWord.field(r)
		}
		r.lastArg.set(last)
		return uint8(boolInt(res == negate)), true
	}
}

func nonEmpty(word *wordCode) boolFunc {
	if word == nil {
		return nil
	}
	return func(r *Runner) (bool, bool) { str, ok := word.str(r); return str != "", ok }
}
