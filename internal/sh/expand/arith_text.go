// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package expand

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/bn4t/bsh/internal/sh/internal"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// Bash performs all expansions in an arithmetic expression before parsing it,
// so they result in text rather than in values: with e='1+2', $(($e*2)) is 5,
// and with an empty n, $((1+$n)) is an error. All of them are performed, even
// in operands which turn out not to be evaluated, like $(cmd) in 0 && $(cmd).
// Expressions are only parsed as they are evaluated, so that x=1, y=1/0 sets x
// before it fails.
//
// This file does the same. The syntax tree is only used for expressions which
// [quickArithm] can evaluate, and by the interpreter for those it compiles, as
// long as every expansion in them results in a plain number.

// TODO(v4): the arithmetic APIs should return int64, which is what Bash uses
// via intmax_t even on 32-bit systems, rather than the platform-dependent int.

// Arithm evaluates an arithmetic expression, such as the one in `$((expr))`.
//
// The config specifies shell expansion options; nil behaves the same as an
// empty config.
//
// Like in Bash, all expansions are performed first, and their results are part
// of the text of the expression rather than values.
func Arithm(cfg *Config, expr syntax.ArithmExpr) (int, error) {
	return ArithmCommand(cfg, "", expr)
}

// ArithmCommand is like [Arithm] for a command such as "let" or "((", whose
// name is part of any error.
func ArithmCommand(cfg *Config, name string, expr syntax.ArithmExpr) (int, error) {
	if cfg != nil {
		if n, ok := quickArithm(cfg.Env, expr); ok {
			return int(n), nil
		}
	}
	e := newExpander(cfg)
	defer e.release()
	e.arithmCmd = name
	n, err := e.evalArithm(expr)
	return int(n), err
}

// ArithmString evaluates a string as an arithmetic expression, as let and
// variables with the integer attribute do. Expansions are only performed in
// the subscripts of arrays. The name is that of the command, for errors.
func ArithmString(cfg *Config, name, str string) (int, error) {
	e := newExpander(cfg)
	defer e.release()
	e.arithmCmd = name
	n, err := e.evalArithmText(&arithmText{str: str, expand: true})
	return int(n), err
}

// arithmExp evaluates an expression within an expansion like $((expr)) or
// ${x:offset}, where any error is fatal, unlike in an arithmetic command.
// The name is that of the parameter, for errors.
func (e *expander) arithmExp(name string, expr syntax.ArithmExpr) (int, error) {
	if n, ok := quickArithm(e.Env, expr); ok {
		return int(n), nil
	}
	defer func(old string) { e.arithmCmd = old }(e.arithmCmd)
	e.arithmCmd = name
	n, err := e.evalArithm(expr)
	return int(n), internal.Fatal(err)
}

// subscript evaluates the subscript of an indexed array element like a[i].
// Like in Bash, an error doing so is fatal, even in an arithmetic command.
func (e *expander) subscript(idx syntax.ArithmExpr) (int, error) {
	return e.arithmExp("", idx)
}

// evalArithm performs the expansions in an expression and evaluates it.
func (e *expander) evalArithm(expr syntax.ArithmExpr) (int64, error) {
	text, err := e.arithmText(expr)
	if err != nil {
		return 0, err
	}
	return e.evalArithmText(text)
}

// arithmText is the text of an expression, with its expansions performed.
type arithmText struct {
	str string
	// subs has the subscripts which are already known, by the offset of the
	// opening bracket. Without them, a key like "a]b" would be ambiguous.
	subs map[int]arithmSub
	// expand is set if other subscripts are yet to be expanded.
	expand bool
}

type arithmSub struct {
	end  int         // the offset of the closing bracket
	text *arithmText // the key, for an associative array
}

// arithmText performs the expansions in an expression.
func (e *expander) arithmText(expr syntax.ArithmExpr) (*arithmText, error) {
	b := arithmTextBuilder{e: e}
	if err := b.add(expr); err != nil {
		return nil, err
	}
	return &arithmText{str: b.String(), subs: b.subs}, nil
}

// arithmTextBuilder turns an expression back into text, with spaces where
// there were any, as Bash shows the text in errors.
type arithmTextBuilder struct {
	strings.Builder
	e    *expander
	subs map[int]arithmSub
	end  syntax.Pos // of what was added last, if known
}

// space adds the space before something at the given position.
func (b *arithmTextBuilder) space(pos syntax.Pos) {
	if b.Len() == 0 {
		return
	}
	if !b.end.IsValid() || !pos.IsValid() {
		b.WriteByte(' ') // not from a parser; don't join operators
		return
	}
	if n := int(pos.Offset()) - int(b.end.Offset()); n > 0 {
		if pos.Line() > b.end.Line() {
			b.WriteByte('\n')
			n--
		}
		b.WriteString(strings.Repeat(" ", min(n, 64)))
	}
}

func (b *arithmTextBuilder) op(s string, pos syntax.Pos) {
	b.space(pos)
	b.WriteString(s)
	b.end = pos
	if pos.IsValid() {
		n := uint(len(s))
		b.end = syntax.NewPos(pos.Offset()+n, pos.Line(), pos.Col()+n)
	}
}

func (b *arithmTextBuilder) add(expr syntax.ArithmExpr) error {
	b.e.depth++
	defer func() { b.e.depth-- }()
	switch expr := expr.(type) {
	case *syntax.Word:
		b.space(expr.Pos())
		if err := b.parts(expr.Parts); err != nil {
			return err
		}
		b.end = expr.End()
	case *syntax.ArithmText:
		return b.parts(expr.Parts)
	case *syntax.ParenArithm:
		b.op("(", expr.Lparen)
		if err := b.add(expr.X); err != nil {
			return err
		}
		b.op(")", expr.Rparen)
	case *syntax.UnaryArithm:
		if !expr.Post {
			b.op(expr.Op.String(), expr.OpPos)
			return b.add(expr.X)
		}
		if err := b.add(expr.X); err != nil {
			return err
		}
		b.op(expr.Op.String(), expr.OpPos)
	case *syntax.BinaryArithm:
		if err := b.add(expr.X); err != nil {
			return err
		}
		b.op(expr.Op.String(), expr.OpPos)
		return b.add(expr.Y)
	default: // e.g. zsh's ${a[(r)b]} or abs(-5)
		return fmt.Errorf("unsupported")
	}
	return nil
}

// parts adds the parts of a word, which are expanded as if within double
// quotes: single quotes have no meaning.
func (b *arithmTextBuilder) parts(parts []syntax.WordPart) error {
	for _, part := range parts {
		switch part := part.(type) {
		case *syntax.Lit:
			if !strings.Contains(part.Value, "\\") {
				b.WriteString(part.Value)
				continue
			}
		case *syntax.SglQuoted:
			if part.Dollar {
				b.WriteByte('$')
			}
			b.WriteString("'" + part.Value + "'")
			continue
		case *syntax.ParamExp:
			if arithmElem(part) {
				if err := b.elem(part); err != nil {
					return err
				}
				continue
			}
		}
		field, err := b.e.wordField([]syntax.WordPart{part}, quoteDouble, false)
		if err != nil {
			return internal.ArithmExpandError{Err: err}
		}
		for _, p := range field {
			if b.Len()+len(p.val) > internal.MaxExpandSize {
				return errTooLarge
			}
			b.WriteString(p.val)
		}
	}
	return nil
}

// arithmElem reports whether pe is an array element without a dollar, as in
// $((a[i])).
func arithmElem(pe *syntax.ParamExp) bool {
	return pe.Short && pe.Index != nil && !pe.Dollar.IsValid()
}

// elem adds an array element. Its subscript is either an expression of its
// own, or the key of an associative array.
func (b *arithmTextBuilder) elem(pe *syntax.ParamExp) error {
	_, vr := b.e.Env.Get(pe.Param.Value).Resolve(b.e.Env)
	var text *arithmText
	var err error
	if vr.Kind == Associative {
		text = &arithmText{}
		if text.str, err = b.e.assocKey(pe.Index); err != nil {
			return internal.ArithmExpandError{Err: err}
		}
	} else if text, err = b.e.arithmText(pe.Index); err != nil {
		return internal.Fatal(err)
	}
	b.WriteString(pe.Param.Value)
	if b.subs == nil {
		b.subs = make(map[int]arithmSub, 1)
	}
	start := b.Len()
	b.WriteString("[" + text.str)
	b.subs[start] = arithmSub{end: b.Len(), text: text}
	b.WriteByte(']')
	return nil
}

// ArithmExpands reports whether an arithmetic expression has any expansions
// like $x or $(cmd), as opposed to only names and numbers.
func ArithmExpands(expr syntax.ArithmExpr) bool {
	switch expr := expr.(type) {
	case *syntax.Word:
		for _, part := range expr.Parts {
			switch part := part.(type) {
			case *syntax.Lit, *syntax.SglQuoted:
			case *syntax.ParamExp:
				if !arithmElem(part) || ArithmExpands(part.Index) {
					return true
				}
			default:
				return true
			}
		}
	case *syntax.ParenArithm:
		return ArithmExpands(expr.X)
	case *syntax.UnaryArithm:
		return ArithmExpands(expr.X)
	case *syntax.BinaryArithm:
		return ArithmExpands(expr.X) || ArithmExpands(expr.Y)
	case *syntax.ArithmText:
		return true
	}
	return false
}

// ArithmJoinsMinus returns the expansion $n in an expression like x-$n, or nil
// if there is none. If it is negative, the text is x--3, which is an error.
func ArithmJoinsMinus(expr *syntax.BinaryArithm) *syntax.Word {
	if expr.Op != syntax.Sub {
		return nil
	}
	first := expr.Y
	for {
		if x, ok := first.(*syntax.BinaryArithm); ok {
			first = x.X
		} else if x, ok := first.(*syntax.UnaryArithm); ok && x.Post {
			first = x.X
		} else {
			break
		}
	}
	word, ok := first.(*syntax.Word)
	if !ok || !ArithmExpands(word) || word.Pos().Offset() != expr.OpPos.Offset()+1 {
		return nil
	}
	last := expr.X
	for {
		switch x := last.(type) {
		case *syntax.BinaryArithm:
			last = x.Y
			continue
		case *syntax.UnaryArithm:
			if !x.Post {
				last = x.X
				continue
			}
		case *syntax.Word:
			if len(x.Parts) == 1 {
				switch part := x.Parts[0].(type) {
				case *syntax.Lit:
					if nameStart(part.Value) {
						return word
					}
				case *syntax.ParamExp:
					if arithmElem(part) {
						return word
					}
				}
			}
		}
		return nil
	}
}

// maxArithmRecursion is the number of expressions which may be nested via the
// values of variables, like Bash's limit. maxArithmNesting limits operators
// and parentheses within each of them.
const (
	maxArithmRecursion = 1024
	maxArithmNesting   = 10000
)

// arithmTok is the kind of a token in an expression: one of the operators
// below, or else the bytes of the operator.
type arithmTok uint32

const (
	tokEOF arithmTok = iota
	tokNum
	tokName
	tokPreInc
	tokPreDec
	tokPostInc
	tokPostDec
	tokAssign // including those like +=
)

func arithmOpTok(op string) arithmTok {
	t := arithmTok(0)
	for i := range len(op) {
		t = t<<8 | arithmTok(op[i])
	}
	return t
}

// arithmBinOps has the binary operators which are neither assignments nor
// right-associative, with their precedence.
var arithmBinOps = map[arithmTok]struct {
	prec int
	op   syntax.BinAritOperator
}{
	arithmOpTok("*"):  {10, syntax.Mul},
	arithmOpTok("/"):  {10, syntax.Quo},
	arithmOpTok("%"):  {10, syntax.Rem},
	arithmOpTok("+"):  {9, syntax.Add},
	arithmOpTok("-"):  {9, syntax.Sub},
	arithmOpTok("<<"): {8, syntax.Shl},
	arithmOpTok(">>"): {8, syntax.Shr},
	arithmOpTok("<"):  {7, syntax.Lss},
	arithmOpTok(">"):  {7, syntax.Gtr},
	arithmOpTok("<="): {7, syntax.Leq},
	arithmOpTok(">="): {7, syntax.Geq},
	arithmOpTok("=="): {6, syntax.Eql},
	arithmOpTok("!="): {6, syntax.Neq},
	arithmOpTok("&"):  {5, syntax.And},
	arithmOpTok("^"):  {4, syntax.Xor},
	arithmOpTok("|"):  {3, syntax.Or},
	arithmOpTok("&&"): {arithmPrecAnd, syntax.AndArit},
	arithmOpTok("||"): {arithmPrecOr, syntax.OrArit},
}

const (
	arithmPrecAnd = 2
	arithmPrecOr  = 1
)

var (
	tokPow   = arithmOpTok("**")
	tokQuest = arithmOpTok("?")
	tokColon = arithmOpTok(":")
	tokComma = arithmOpTok(",")
	tokOpen  = arithmOpTok("(")
	tokClose = arithmOpTok(")")
	tokNot   = arithmOpTok("!")
	tokNeg   = arithmOpTok("~")
	tokPlus  = arithmOpTok("+")
	tokMinus = arithmOpTok("-")
)

type arithmToken struct {
	kind       arithmTok
	start, end int
	num        int64                  // for tokNum
	op         syntax.BinAritOperator // for tokAssign; zero for a plain "="
	bracket    int                    // for tokName: the offset of a subscript, or -1
}

// arithmAfter is what comes before a token, as far as it matters to it.
type arithmAfter uint8

const (
	afterOp     arithmAfter = iota // or at the start, or after a parenthesis
	afterName                      // where ++ is a postfix operator
	afterValue                     // a number, or x++
	afterPreInc                    // ++x
)

// arithmEval evaluates an expression.
type arithmEval struct {
	e     *expander
	text  *arithmText
	str   string
	tok   arithmToken
	last  int // where the last token starts, which errors point at
	depth int

	// skip is non-zero in operands which only have to be valid, like those
	// after 0 &&.
	skip int
}

// arithmFailure is what an [arithmEval] panics with, up to evalArithmText.
type arithmFailure struct{ err error }

// evalArithmText parses and evaluates an expression.
func (e *expander) evalArithmText(text *arithmText) (n int64, err error) {
	str := strings.TrimLeft(text.str, " \t\r\n")
	if str == "" {
		return 0, nil
	}
	if n, ok := parseArithmNum(str); ok && str[0] != '-' && str[0] != '+' {
		return n, nil
	}
	e.arithmRecursion++
	defer func() {
		e.arithmRecursion--
		if r := recover(); r != nil {
			failure, ok := r.(arithmFailure)
			if !ok {
				panic(r)
			}
			n, err = 0, failure.err
		}
	}()
	v := arithmEval{e: e, text: text, str: text.str}
	v.next(afterOp)
	n = v.comma()
	if v.tok.kind != tokEOF {
		v.fail("arithmetic syntax error in expression")
	}
	return n, nil
}

// fail reports an error at the last token.
func (v *arithmEval) fail(msg string) { v.failAt(msg, v.last, len(v.str)) }

// failAt reports an error, showing the expression up to end.
func (v *arithmEval) failAt(msg string, start, end int) {
	v.abort(fmt.Errorf("%s%s: %s (error token is \"%s\")", v.e.arithmPrefix(),
		strings.TrimLeft(v.str[:end], " \t"), msg, v.str[start:end]))
}

func (v *arithmEval) abort(err error) {
	if err != nil {
		panic(arithmFailure{err})
	}
}

// arithmPrefix is what errors start with.
func (e *expander) arithmPrefix() string {
	if e.arithmCmd == "" {
		return ""
	}
	return e.arithmCmd + ": "
}

// arithmWarn reports an error which doesn't stop the evaluation.
func (e *expander) arithmWarn(format string, args ...any) {
	if e.Warn != nil {
		e.Warn(fmt.Sprintf(format, args...))
	}
}

// enter and leave limit the recursion.
func (v *arithmEval) enter() {
	v.e.depth++
	if v.depth++; v.depth > maxArithmNesting {
		v.fail("expression recursion level exceeded")
	}
}

func (v *arithmEval) leave() {
	v.e.depth--
	v.depth--
}

// next moves on to the next token.
func (v *arithmEval) next(after arithmAfter) {
	v.tok = v.scan(v.tok.end, after)
	if v.tok.kind != tokName {
		return
	}
	// Bash looks at what follows a name right away, so that an error there
	// comes before anything the name leads to.
	last := v.last
	for tok := v.tok; tok.kind == tokName; {
		tok = v.scan(tok.end, afterName)
	}
	v.last = last
}

// nextOp moves on to the next token after an operand, which has to be an
// operator. Bash evaluates a name there before it finds that to be an error.
func (v *arithmEval) nextOp(after arithmAfter) {
	v.next(after)
	if v.tok.kind != tokName {
		return
	}
	last := v.last
	if tok := v.scan(v.tok.end, afterName); tok.kind != tokAssign || tok.op != 0 {
		v.last = last
		v.get(v.ref())
	}
	v.last = last
}

func isArithmSpace(b byte) bool { return b == ' ' || b == '\t' || b == '\n' || b == '\r' }

// scan returns the token at the given offset or after it.
func (v *arithmEval) scan(pos int, after arithmAfter) arithmToken {
	s := v.str
	for pos < len(s) && isArithmSpace(s[pos]) {
		pos++
	}
	if pos >= len(s) {
		return arithmToken{start: len(s), end: len(s)}
	}
	v.last = pos
	tok := arithmToken{start: pos, end: pos + 1, bracket: -1}
	c := s[pos]
	switch {
	case nameStart(s[pos : pos+1]):
		for tok.end < len(s) && isNameByte(s[tok.end]) {
			tok.end++
		}
		tok.kind = tokName
		if tok.end < len(s) && s[tok.end] == '[' {
			tok.bracket = tok.end
			end := v.subscriptEnd(tok.end)
			if end < 0 {
				v.fail("bad array subscript")
			}
			tok.end = end + 1
		}
		return tok
	case c >= '0' && c <= '9':
		for tok.end < len(s) && (isNameByte(s[tok.end]) || s[tok.end] == '#' || s[tok.end] == '@') {
			tok.end++
		}
		tok.kind = tokNum
		n, msg := arithmNumber(s[pos:tok.end])
		if msg != "" {
			v.failAt(msg, pos, tok.end)
		}
		tok.num = n
		return tok
	}

	var c1, c2 byte // what follows
	if pos+1 < len(s) {
		c1 = s[pos+1]
	}
	if pos+2 < len(s) {
		c2 = s[pos+2]
	}
	assign := func(op syntax.BinAritOperator, n int) arithmToken {
		tok.kind, tok.op, tok.end = tokAssign, op, pos+n
		return tok
	}
	double := func() arithmToken {
		tok.kind, tok.end = arithmOpTok(s[pos:pos+2]), pos+2
		return tok
	}
	switch c {
	case '=', '!':
		if c1 == '=' {
			return double()
		}
		if c == '=' {
			return assign(0, 1)
		}
	case '<', '>':
		if c1 == c && c2 == '=' {
			if c == '<' {
				return assign(syntax.Shl, 3)
			}
			return assign(syntax.Shr, 3)
		}
		if c1 == c || c1 == '=' {
			return double()
		}
	case '&', '|':
		if c1 == c {
			return double()
		}
	case '+', '-':
		if c1 != c {
			break
		}
		pre, post := tokPreInc, tokPostInc
		if c == '-' {
			pre, post = tokPreDec, tokPostDec
		}
		if after == afterName {
			tok.kind, tok.end = post, pos+2
			return tok
		}
		if after == afterPreInc {
			v.fail(s[pos:pos+2] + ": assignment requires lvalue")
		}
		// Otherwise it is an increment only if a name follows, so that --5
		// negates twice.
		i := pos + 2
		for i < len(s) && isArithmSpace(s[i]) {
			i++
		}
		if i < len(s) && nameStart(s[i:i+1]) {
			tok.kind, tok.end = pre, pos+2
			return tok
		}
	case '*':
		if c1 == '*' {
			return double()
		}
	case '/', '%', '^', '~', '(', ')', '?', ':', ',':
	default:
		if after == afterOp {
			v.fail("arithmetic syntax error: operand expected")
		}
		v.fail("arithmetic syntax error: invalid arithmetic operator")
	}
	if c1 == '=' {
		if bin, ok := arithmBinOps[arithmTok(c)]; ok {
			return assign(bin.op, 2)
		}
	}
	tok.kind = arithmTok(c)
	return tok
}

func isNameByte(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// subscriptEnd returns the offset of the bracket closing the one at start, or
// a negative number if there is none.
func (v *arithmEval) subscriptEnd(start int) int {
	if sub, ok := v.text.subs[start]; ok {
		return sub.end
	}
	depth := 0
	var quote byte
	for i := start; i < len(v.str); i++ {
		switch c := v.str[i]; {
		case c == '\\' && quote != '\'':
			i++
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"' || c == '`':
			quote = c
		case c == '[':
			depth++
		case c == ']':
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return -1
}

// arithmNumber parses an unsigned number like 12, 0x1f, 010 or 2#101,
// returning an error message if it isn't valid.
func arithmNumber(s string) (int64, string) {
	if n, ok := parseArithmNum(s); ok {
		return n, ""
	}
	if s == "0x" || s == "0X" {
		return 0, ""
	}
	base, digits, hasBase := strings.Cut(s, "#")
	if hasBase {
		b, ok := parseArithmNum(base)
		switch {
		case !ok:
			return 0, "value too great for base"
		case base[0] == '0':
			return 0, "invalid number"
		case b < 2 || b > 64:
			return 0, "invalid arithmetic base"
		case digits == "" || digits[0] == '#':
			return 0, "invalid integer constant"
		case strings.Contains(digits, "#"):
			return 0, "invalid number"
		}
	}
	return 0, "value too great for base"
}

// arithmRef is a variable or array element.
type arithmRef struct {
	name    string
	str     string // as written, such as a[i]
	bracket int    // the offset of its subscript, or -1

	resolved bool
	bad      bool // the subscript isn't valid, so that it is never assigned
	index    int
	key      string
}

func (v *arithmEval) comma() int64 {
	v.enter()
	defer v.leave()
	n := v.assign()
	for v.tok.kind == tokComma {
		v.next(afterOp)
		n = v.assign()
	}
	return n
}

func (v *arithmEval) assign() int64 {
	n, ref := v.cond()
	if v.tok.kind != tokAssign {
		return n
	}
	if ref == nil {
		v.fail("attempted assignment to non-variable")
	}
	op := v.tok.op
	v.next(afterOp)
	v.enter()
	val := v.assign()
	v.leave()
	if op != 0 {
		val = v.binary2(op, n, val, v.last)
	}
	v.set(ref, val)
	return val
}

// cond evaluates a ternary operator, or what binds more tightly. Like the
// functions after it, it returns a reference if that is only a variable.
func (v *arithmEval) cond() (int64, *arithmRef) {
	n, ref := v.binary(arithmPrecOr)
	if v.tok.kind != tokQuest {
		return n, ref
	}
	// skipIf evaluates one of the operands.
	skipIf := func(skip bool, operand func() int64) int64 {
		if skip {
			v.skip++
			defer func() { v.skip-- }()
		}
		v.next(afterOp)
		if v.tok.kind == tokEOF || v.tok.kind == tokColon {
			v.fail("expression expected")
		}
		return operand()
	}
	x := skipIf(n == 0, v.comma)
	if v.tok.kind != tokColon {
		v.fail("`:' expected for conditional expression")
	}
	y := skipIf(n != 0, func() int64 {
		v.enter()
		defer v.leave()
		y, _ := v.cond()
		return y
	})
	if n != 0 {
		return x, nil
	}
	return y, nil
}

// binary evaluates binary operators of at least the given precedence.
func (v *arithmEval) binary(prec int) (int64, *arithmRef) {
	x, ref := v.power()
	for {
		bin, ok := arithmBinOps[v.tok.kind]
		if !ok || bin.prec < prec {
			return x, ref
		}
		ref = nil
		skip := bin.op == syntax.AndArit && x == 0 || bin.op == syntax.OrArit && x != 0
		if skip {
			v.skip++
		}
		v.next(afterOp)
		start := v.last
		v.enter()
		y, _ := v.binary(bin.prec + 1)
		v.leave()
		if skip {
			v.skip--
		}
		switch bin.op {
		case syntax.AndArit:
			x = int64(oneIf(x != 0 && y != 0))
		case syntax.OrArit:
			x = int64(oneIf(x != 0 || y != 0))
		default:
			x = v.binary2(bin.op, x, y, start)
		}
	}
}

// binary2 applies an operator whose right operand starts at the given offset.
func (v *arithmEval) binary2(op syntax.BinAritOperator, x, y int64, start int) int64 {
	n, err := binArit(op, x, y)
	if err != nil && v.skip == 0 {
		v.failAt(err.Error(), start, len(v.str))
	}
	return n
}

func (v *arithmEval) power() (int64, *arithmRef) {
	x, ref := v.unary()
	if v.tok.kind != tokPow {
		return x, ref
	}
	v.next(afterOp)
	v.enter()
	y, _ := v.power()
	v.leave()
	return v.binary2(syntax.Pow, x, y, v.last), nil
}

func (v *arithmEval) unary() (int64, *arithmRef) {
	op := v.tok.kind
	switch op {
	case tokNot, tokNeg, tokPlus, tokMinus:
	default:
		return v.operand()
	}
	v.next(afterOp)
	v.enter()
	x, _ := v.unary()
	v.leave()
	switch op {
	case tokNot:
		x = int64(oneIf(x == 0))
	case tokNeg:
		x = ^x
	case tokMinus:
		x = -x
	}
	return x, nil
}

func (v *arithmEval) operand() (int64, *arithmRef) {
	switch kind := v.tok.kind; kind {
	case tokNum:
		n := v.tok.num
		v.nextOp(afterValue)
		return n, nil
	case tokOpen:
		v.next(afterOp)
		n := v.comma()
		if v.tok.kind != tokClose {
			v.fail("missing `)'")
		}
		v.nextOp(afterOp)
		return n, nil
	case tokPreInc, tokPreDec:
		v.next(afterOp)
		ref := v.ref()
		n := v.get(ref)
		if kind == tokPreInc {
			n++
		} else {
			n--
		}
		v.set(ref, n)
		v.nextOp(afterPreInc)
		return n, nil
	case tokName:
		tok, ref, last := v.tok, v.ref(), v.last
		v.next(afterName)
		switch kind := v.tok.kind; kind {
		case tokAssign:
			if v.tok.op == 0 {
				return 0, ref // its value isn't needed
			}
		case tokPostInc, tokPostDec:
			op := v.last
			v.last = last
			n := v.get(ref)
			if kind == tokPostInc {
				v.set(ref, n+1)
			} else {
				v.set(ref, n-1)
			}
			v.last = op
			v.nextOp(afterValue)
			return n, nil
		}
		next := v.last
		v.last = last
		n := v.get(ref)
		v.last = next
		if v.tok.kind == tokName {
			v.tok = tok
			v.nextOp(afterName)
		}
		return n, ref
	}
	v.fail("arithmetic syntax error: operand expected")
	return 0, nil
}

// ref returns the variable that the current token names.
func (v *arithmEval) ref() *arithmRef {
	ref := &arithmRef{str: v.str[v.tok.start:v.tok.end], bracket: v.tok.bracket}
	ref.name = ref.str
	if ref.bracket >= 0 {
		ref.name = v.str[v.tok.start:ref.bracket]
	}
	return ref
}

// resolve evaluates the subscript of a reference once, and returns its
// variable. Subscripts which aren't valid are only reported later on.
func (v *arithmEval) resolve(ref *arithmRef) (string, Variable) {
	name, vr := ref.name, v.e.Env.Get(ref.name)
	if n, v := vr.Resolve(v.e.Env); n != "" {
		name, vr = n, v
	}
	if ref.bracket < 0 || ref.resolved {
		return name, vr
	}
	ref.resolved = true
	sub, known := v.text.subs[ref.bracket]
	if !known {
		sub.text = &arithmText{str: ref.str[len(ref.name)+1 : len(ref.str)-1]}
	}
	str := sub.text.str
	if str == "" {
		ref.bad = true
		return name, vr
	}
	if vr.Kind == Associative {
		if !known {
			var err error
			if str, err = v.e.arithmKey(str, v.text.expand); err != nil {
				v.abort(internal.ArithmExpandError{Err: err})
			}
		}
		ref.key, ref.bad = str, str == ""
		return name, vr
	}
	if str == "@" || str == "*" {
		ref.bad = true
		return name, vr
	}
	if !known && v.text.expand && strings.ContainsAny(str, "$`\\\"") {
		expr, err := v.e.parseArithmText(str)
		if err == nil {
			sub.text, err = v.e.arithmText(expr)
		}
		v.abort(internal.Fatal(err))
	}
	oldCmd := v.e.arithmCmd
	v.e.arithmCmd = ""
	index, err := v.nested(sub.text)
	v.e.arithmCmd = oldCmd
	v.abort(internal.Fatal(err))
	ref.index = int(index)
	return name, vr
}

// nested evaluates another expression which this one refers to.
func (v *arithmEval) nested(text *arithmText) (int64, error) {
	if v.e.arithmRecursion >= maxArithmRecursion {
		v.fail("expression recursion level exceeded")
	}
	return v.e.evalArithmText(text)
}

// arithmKey performs the expansions in the key of an associative array, which
// is part of a string being evaluated, and removes its quotes.
func (e *expander) arithmKey(str string, expand bool) (string, error) {
	if !strings.ContainsAny(str, "$`\\\"'") {
		return str, nil
	}
	if !expand {
		return unquoteKey(str), nil
	}
	expr, err := e.parseArithmText(str)
	if err != nil {
		return "", err
	}
	return e.arithmTextKey(expr.Parts)
}

// SubscriptKey expands the subscript of an associative array element which is
// part of a string, as in [ -v 'a[$key]' ].
func SubscriptKey(cfg *Config, str string) (string, error) {
	e := newExpander(cfg)
	defer e.release()
	return e.arithmKey(str, true)
}

// arithmTextKey is like arithmKey for the parts of an [syntax.ArithmText].
func (e *expander) arithmTextKey(parts []syntax.WordPart) (string, error) {
	var sb strings.Builder
	for _, part := range parts {
		if lit, ok := part.(*syntax.Lit); ok {
			sb.WriteString(unquoteKey(lit.Value))
			continue
		}
		field, err := e.wordField([]syntax.WordPart{part}, quoteDouble, false)
		if err != nil {
			return "", err
		}
		for _, p := range field {
			sb.WriteString(p.val)
		}
	}
	return sb.String(), nil
}

// unquoteKey removes the quotes from a string without expansions.
func unquoteKey(s string) string {
	var sb strings.Builder
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == quote:
			quote = 0
			continue
		case quote == 0 && (c == '\'' || c == '"'):
			quote = c
			continue
		case c == '\\' && quote != '\'' && i+1 < len(s):
			i++
			c = s[i]
		}
		sb.WriteByte(c)
	}
	return sb.String()
}

// parseArithmText parses a string which may contain expansions.
func (e *expander) parseArithmText(src string) (*syntax.ArithmText, error) {
	return e.parser().ArithmeticText(strings.NewReader(src))
}

// get returns the value of a variable, which is evaluated as an expression in
// turn, so that a='1+2' gives $((a*2)) a value of 6. An empty one is zero.
func (v *arithmEval) get(ref *arithmRef) int64 {
	if v.skip > 0 {
		return 0
	}
	name, vr := v.resolve(ref)
	var str string
	switch {
	case ref.bracket < 0:
		var set bool
		var err error
		str, set, err = v.e.varInd(name, vr, nil)
		v.abort(err)
		if !set && v.e.NoUnset && !vr.IsSet() {
			v.unbound(ref.name)
		}
	case ref.bad:
		v.e.arithmWarn("%s: bad array subscript", ref.str)
		if strings.HasSuffix(ref.str, "[]") {
			v.e.arithmWarn("%s: bad array subscript", ref.str) // as Bash does
		}
		return 0
	case vr.Kind == Associative:
		str = vr.Map[ref.key]
	default:
		if v.e.NoUnset && !vr.Declared() {
			v.unbound(ref.name)
		}
		list, indexes := vr.List, vr.Indexes
		if vr.Kind != Indexed {
			list, indexes = nil, nil
			if vr.IsSet() {
				list = []string{vr.String()}
			}
		}
		i := ref.index
		if vr.Kind != Indexed && i < 0 {
			v.e.arithmWarn("%s: bad array subscript", name)
			return 0
		}
		i, ok := internal.IndexedAbs(list, indexes, i)
		if !ok {
			v.e.arithmWarn("%s: bad array subscript", name)
			return 0
		}
		str, _ = internal.IndexedElem(list, indexes, i)
	}
	if n, ok := parseArithmNum(str); ok {
		return n // the common case
	}
	n, err := v.nested(&arithmText{str: str, expand: true})
	v.abort(err)
	return n
}

func (v *arithmEval) unbound(name string) {
	v.abort(internal.ArithmExpandError{Err: UnsetParameterError{
		Node:    &syntax.ParamExp{Param: &syntax.Lit{Value: name}},
		Message: "unbound variable",
	}})
}

// set assigns to a variable.
func (v *arithmEval) set(ref *arithmRef, n int64) {
	if v.skip > 0 {
		return
	}
	name, vr := v.resolve(ref)
	if ref.bad {
		if strings.HasSuffix(ref.str, "[]") {
			v.e.arithmWarn("%s`%s': not a valid identifier", v.e.arithmPrefix(), ref.str)
		} else {
			v.e.arithmWarn("%s: bad array subscript", ref.str)
		}
		return
	}
	val := strconv.FormatInt(n, 10)
	if ref.bracket < 0 {
		v.abort(v.e.assignElem(name, vr, nil, val))
		return
	}
	err := v.e.setElem(name, vr, ref.index, ref.key, val)
	if errors.Is(err, errNegativeIndex) {
		v.e.arithmWarn("%s: bad array subscript", ref.str)
		return
	}
	v.abort(err)
}
