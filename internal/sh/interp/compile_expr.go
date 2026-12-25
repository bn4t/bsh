package interp

import (
	"strconv"
	"strings"
	"unicode/utf8"
	"unsafe"

	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/internal"
	"github.com/bn4t/bsh/internal/sh/internal/arithm"
	"github.com/bn4t/bsh/internal/sh/pattern"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// The compiled form of expressions and words. Evaluating one never has any
// side effects, other than those of the types saying so, and reports false for
// anything out of the ordinary, such as an error or an array where a string
// was expected. The interpreter then runs the entire command instead, and
// reports any error. Whatever does get a result must get the same one.

type (
	intFunc func(r *Runner) (int64, bool)
	strFunc func(r *Runner) (string, bool)
)

// intExpr is a compiled arithmetic expression.
type intExpr struct {
	fn  intFunc
	sym *symbol // instead of fn, for a variable
	n   int64   // if both are nil

	// dollar is set for $x rather than x, which must have a number: as the
	// value is part of the text, anything else may change how it is parsed.
	dollar bool
}

func (x *intExpr) get(r *Runner) (int64, bool) {
	if x.sym != nil {
		vr := r.sym(x.sym)
		if vr.isNum {
			return vr.num, true
		}
		if x.dollar {
			return vr.int()
		}
		return r.varInt(vr)
	}
	if x.fn != nil {
		return x.fn(r)
	}
	return x.n, true
}

// varInt returns the value of a variable in an arithmetic expression.
func (r *Runner) varInt(vr *namedVariable) (int64, bool) {
	if n, ok := vr.int(); ok {
		return n, true
	}
	str, ok := r.varStr(vr)
	return 0, ok && str == ""
}

// varStr returns the value of a variable in an expansion like $x.
func (r *Runner) varStr(vr *namedVariable) (string, bool) {
	switch {
	case vr.Kind == expand.String && vr.Set:
		if vr.noStr {
			vr.Str, vr.noStr = r.formatInt(vr.num), false
		}
		return vr.Str, true
	case !vr.Set && (vr.Kind == expand.String || vr.Kind == expand.Unknown):
		return "", !r.opts[optNoUnset]
	}
	return "", false
}

// formatInt is like [formatInt], but allocates many numbers at once.
func (r *Runner) formatInt(n int64) string {
	if n >= 0 && n < 10_000 {
		return formatInt(n)
	}
	const maxLen = 20
	if cap(r.numBuf)-len(r.numBuf) < maxLen {
		// Not too large, as it is all kept for as long as any number is.
		r.numBuf = make([]byte, 0, 256)
	}
	start := len(r.numBuf)
	r.numBuf = strconv.AppendInt(r.numBuf, n, 10)
	return unsafe.String(&r.numBuf[start], len(r.numBuf)-start)
}

func strInt(s string) (int64, bool) {
	if s == "" {
		return 0, true
	}
	return expand.ParseArithmNum(s)
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// compiler compiles code for a single [Runner], as it refers to its symbols.
type compiler struct{ r *Runner }

// varSymbol returns the symbol of a variable, or nil if getting or setting it
// takes more than that.
func (c *compiler) varSymbol(name string) *symbol {
	if !syntax.ValidName(name) || !plainName(name) && (dynamicVar(name) || name == "LINENO") {
		return nil
	}
	return c.r.syms.symbol(name)
}

// arithm compiles an arithmetic expression without any side effects.
// It returns nil if it can't.
func (c *compiler) arithm(expr syntax.ArithmExpr) *intExpr {
	switch expr := expr.(type) {
	case *syntax.Word:
		return c.arithmWord(expr)
	case *syntax.ParenArithm:
		return c.arithm(expr.X)
	case *syntax.UnaryArithm:
		if expr.Op == syntax.Inc || expr.Op == syntax.Dec {
			return nil
		}
		x := c.arithm(expr.X)
		if x == nil {
			return nil
		}
		switch expr.Op {
		case syntax.Not:
			return &intExpr{fn: func(r *Runner) (int64, bool) { n, ok := x.get(r); return boolInt(n == 0), ok }}
		case syntax.BitNegation:
			return &intExpr{fn: func(r *Runner) (int64, bool) { n, ok := x.get(r); return ^n, ok }}
		case syntax.Minus:
			return &intExpr{fn: func(r *Runner) (int64, bool) { n, ok := x.get(r); return -n, ok }}
		case syntax.Plus:
			return x
		}
	case *syntax.BinaryArithm:
		if expr.Op == syntax.TernQuest {
			alt, ok := expr.Y.(*syntax.BinaryArithm)
			if !ok {
				return nil
			}
			cond, x, y := c.arithm(expr.X), c.arithm(alt.X), c.arithm(alt.Y)
			if cond == nil || x == nil || y == nil {
				return nil
			}
			if expand.ArithmExpands(alt) {
				// Even what isn't evaluated must be valid.
				return &intExpr{fn: func(r *Runner) (int64, bool) {
					n, ok := cond.get(r)
					a, ok2 := x.get(r)
					b, ok3 := y.get(r)
					if n != 0 {
						b = a
					}
					return b, ok && ok2 && ok3
				}}
			}
			return &intExpr{fn: func(r *Runner) (int64, bool) {
				n, ok := cond.get(r)
				if !ok {
					return 0, false
				}
				if n != 0 {
					return x.get(r)
				}
				return y.get(r)
			}}
		}
		x, y := c.arithm(expr.X), c.arithm(expr.Y)
		if x == nil || y == nil {
			return nil
		}
		if isAnd := expr.Op == syntax.AndArit; (isAnd || expr.Op == syntax.OrArit) && expand.ArithmExpands(expr.Y) {
			return &intExpr{fn: func(r *Runner) (int64, bool) {
				m, ok := x.get(r)
				n, ok2 := y.get(r)
				if isAnd {
					return boolInt(m != 0 && n != 0), ok && ok2
				}
				return boolInt(m != 0 || n != 0), ok && ok2
			}}
		}
		if fn := binaryInt(expr.Op, x, y); fn != nil {
			if word := expand.ArithmJoinsMinus(expr); word != nil {
				first := c.arithm(word)
				if first == nil {
					return nil
				}
				return &intExpr{fn: func(r *Runner) (int64, bool) {
					if n, ok := first.get(r); !ok || n < 0 {
						return 0, false
					}
					return fn(r)
				}}
			}
			return &intExpr{fn: fn}
		}
	}
	return nil
}

// symConstInt is [binaryInt] for a variable and a constant, as most loops use
// them, sparing them calls for either.
func symConstInt(op syntax.BinAritOperator, x *intExpr, n int64) intFunc {
	s := x.sym
	switch op {
	case syntax.Add:
		return func(r *Runner) (int64, bool) {
			if vr := r.sym(s); vr.isNum {
				m := vr.num
				return m + n, true
			}
			m, ok := x.get(r)
			return m + n, ok
		}
	case syntax.Sub:
		return func(r *Runner) (int64, bool) {
			if vr := r.sym(s); vr.isNum {
				m := vr.num
				return m - n, true
			}
			m, ok := x.get(r)
			return m - n, ok
		}
	case syntax.Eql:
		return func(r *Runner) (int64, bool) {
			if vr := r.sym(s); vr.isNum {
				m := vr.num
				return boolInt(m == n), true
			}
			m, ok := x.get(r)
			return boolInt(m == n), ok
		}
	case syntax.Neq:
		return func(r *Runner) (int64, bool) {
			if vr := r.sym(s); vr.isNum {
				m := vr.num
				return boolInt(m != n), true
			}
			m, ok := x.get(r)
			return boolInt(m != n), ok
		}
	case syntax.Lss:
		return func(r *Runner) (int64, bool) {
			if vr := r.sym(s); vr.isNum {
				m := vr.num
				return boolInt(m < n), true
			}
			m, ok := x.get(r)
			return boolInt(m < n), ok
		}
	case syntax.Leq:
		return func(r *Runner) (int64, bool) {
			if vr := r.sym(s); vr.isNum {
				m := vr.num
				return boolInt(m <= n), true
			}
			m, ok := x.get(r)
			return boolInt(m <= n), ok
		}
	case syntax.Gtr:
		return func(r *Runner) (int64, bool) {
			if vr := r.sym(s); vr.isNum {
				m := vr.num
				return boolInt(m > n), true
			}
			m, ok := x.get(r)
			return boolInt(m > n), ok
		}
	case syntax.Geq:
		return func(r *Runner) (int64, bool) {
			if vr := r.sym(s); vr.isNum {
				m := vr.num
				return boolInt(m >= n), true
			}
			m, ok := x.get(r)
			return boolInt(m >= n), ok
		}
	}
	return nil
}

// binaryInt has a function for each operator, rather than one with a switch,
// so that there is less left to do at run time.
func binaryInt(op syntax.BinAritOperator, x, y *intExpr) intFunc {
	if x.sym != nil && y.sym == nil && y.fn == nil {
		if fn := symConstInt(op, x, y.n); fn != nil {
			return fn
		}
	}
	switch op {
	case syntax.Add:
		return func(r *Runner) (int64, bool) {
			m, ok := x.get(r)
			n, ok2 := y.get(r)
			return m + n, ok && ok2
		}
	case syntax.Sub:
		return func(r *Runner) (int64, bool) {
			m, ok := x.get(r)
			n, ok2 := y.get(r)
			return m - n, ok && ok2
		}
	case syntax.Mul:
		return func(r *Runner) (int64, bool) {
			m, ok := x.get(r)
			n, ok2 := y.get(r)
			return m * n, ok && ok2
		}
	case syntax.Quo:
		return func(r *Runner) (int64, bool) {
			m, ok := x.get(r)
			n, ok2 := y.get(r)
			if !ok || !ok2 || n == 0 {
				return 0, false
			}
			return m / n, true
		}
	case syntax.Rem:
		return func(r *Runner) (int64, bool) {
			m, ok := x.get(r)
			n, ok2 := y.get(r)
			if !ok || !ok2 || n == 0 {
				return 0, false
			}
			return m % n, true
		}
	case syntax.Eql:
		return func(r *Runner) (int64, bool) {
			m, ok := x.get(r)
			n, ok2 := y.get(r)
			return boolInt(m == n), ok && ok2
		}
	case syntax.Neq:
		return func(r *Runner) (int64, bool) {
			m, ok := x.get(r)
			n, ok2 := y.get(r)
			return boolInt(m != n), ok && ok2
		}
	case syntax.Lss:
		return func(r *Runner) (int64, bool) {
			m, ok := x.get(r)
			n, ok2 := y.get(r)
			return boolInt(m < n), ok && ok2
		}
	case syntax.Leq:
		return func(r *Runner) (int64, bool) {
			m, ok := x.get(r)
			n, ok2 := y.get(r)
			return boolInt(m <= n), ok && ok2
		}
	case syntax.Gtr:
		return func(r *Runner) (int64, bool) {
			m, ok := x.get(r)
			n, ok2 := y.get(r)
			return boolInt(m > n), ok && ok2
		}
	case syntax.Geq:
		return func(r *Runner) (int64, bool) {
			m, ok := x.get(r)
			n, ok2 := y.get(r)
			return boolInt(m >= n), ok && ok2
		}
	case syntax.And:
		return func(r *Runner) (int64, bool) {
			m, ok := x.get(r)
			n, ok2 := y.get(r)
			return m & n, ok && ok2
		}
	case syntax.Or:
		return func(r *Runner) (int64, bool) {
			m, ok := x.get(r)
			n, ok2 := y.get(r)
			return m | n, ok && ok2
		}
	case syntax.Xor:
		return func(r *Runner) (int64, bool) {
			m, ok := x.get(r)
			n, ok2 := y.get(r)
			return m ^ n, ok && ok2
		}
	case syntax.Shl:
		return func(r *Runner) (int64, bool) {
			m, ok := x.get(r)
			n, ok2 := y.get(r)
			return m << (uint(n) & 63), ok && ok2
		}
	case syntax.Shr:
		return func(r *Runner) (int64, bool) {
			m, ok := x.get(r)
			n, ok2 := y.get(r)
			return m >> (uint(n) & 63), ok && ok2
		}
	case syntax.AndArit:
		return func(r *Runner) (int64, bool) {
			m, ok := x.get(r)
			if !ok || m == 0 {
				return 0, ok
			}
			n, ok := y.get(r)
			return boolInt(n != 0), ok
		}
	case syntax.OrArit:
		return func(r *Runner) (int64, bool) {
			m, ok := x.get(r)
			if !ok || m != 0 {
				return 1, ok
			}
			n, ok := y.get(r)
			return boolInt(n != 0), ok
		}
	}
	return nil
}

// arithmWord compiles an operand of an arithmetic expression.
func (c *compiler) arithmWord(word *syntax.Word) *intExpr {
	if len(word.Parts) != 1 {
		return nil
	}
	part := word.Parts[0]
	if dq, ok := part.(*syntax.DblQuoted); ok && !dq.Dollar && len(dq.Parts) == 1 {
		part = dq.Parts[0]
		if _, ok := part.(*syntax.Lit); ok {
			return nil
		}
	}
	switch part := part.(type) {
	case *syntax.Lit:
		if s := c.varSymbol(part.Value); s != nil {
			return &intExpr{sym: s}
		}
		if n, ok := expand.ParseArithmNum(part.Value); ok {
			return &intExpr{n: n}
		}
	case *syntax.ArithmExp:
		if !part.Bracket && !part.Unsigned {
			return c.arithm(part.X)
		}
	case *syntax.ParamExp:
		p, ok := c.param(part)
		if !ok {
			return nil
		}
		arithmElem := !part.Dollar.IsValid() // like a[i]
		switch p.kind {
		case partSym:
			return &intExpr{sym: p.sym, dollar: !arithmElem}
		case partInt:
			return p.int
		}
		return &intExpr{fn: func(r *Runner) (int64, bool) {
			str, ok := p.str(r)
			if !ok {
				return 0, false
			}
			if arithmElem {
				return strInt(str) // where empty means zero
			}
			return expand.ParseArithmNum(str)
		}}
	}
	return nil
}

type partKind uint8

const (
	partLit   partKind = iota // lit
	partSym                   // sym
	partParam                 // the positional parameter n
	partInt                   // int
	partFunc                  // fn
)

// wordPart is a compiled part of a word.
type wordPart struct {
	kind   partKind
	quoted bool // or otherwise not subject to splitting
	n      int
	lit    string
	sym    *symbol
	int    *intExpr
	fn     strFunc
}

func (p *wordPart) str(r *Runner) (string, bool) {
	switch p.kind {
	case partLit:
		return p.lit, true
	case partSym:
		return r.varStr(r.sym(p.sym))
	case partParam:
		if p.n <= len(r.Params) {
			return r.Params[p.n-1], true
		}
		return "", !r.opts[optNoUnset]
	case partInt:
		n, ok := p.int.get(r)
		if !ok {
			return "", false
		}
		return r.formatInt(n), true
	}
	return p.fn(r)
}

// add appends the part's value to r.codeBuf.
func (p *wordPart) add(r *Runner) bool {
	switch p.kind {
	case partLit:
		r.codeBuf = append(r.codeBuf, p.lit...)
		return true
	case partSym:
		if vr := r.sym(p.sym); vr.noStr {
			r.codeBuf = strconv.AppendInt(r.codeBuf, vr.num, 10)
			return true
		}
	case partInt:
		n, ok := p.int.get(r)
		if ok {
			r.codeBuf = strconv.AppendInt(r.codeBuf, n, 10)
		}
		return ok
	}
	str, ok := p.str(r)
	if ok {
		r.codeBuf = append(r.codeBuf, str...)
	}
	return ok
}

// wordCode is a compiled word.
type wordCode struct {
	parts  []wordPart
	quoted bool // results in a field even if empty
	params bool // "$@", without any parts
}

// str expands a word which is not subject to splitting.
func (w *wordCode) str(r *Runner) (string, bool) {
	switch len(w.parts) {
	case 0:
		return "", true
	case 1:
		return w.parts[0].str(r)
	}
	base := len(r.codeBuf)
	ok := w.add(r)
	str := ""
	if ok = ok && len(r.codeBuf)-base <= internal.MaxExpandSize; ok {
		str = string(r.codeBuf[base:])
	}
	r.cutCodeBuf(base)
	return str, ok
}

func (w *wordCode) add(r *Runner) bool {
	for i := range w.parts {
		if !w.parts[i].add(r) {
			return false
		}
	}
	return true
}

func (r *Runner) cutCodeBuf(n int) {
	if n == 0 && cap(r.codeBuf) > 1<<16 {
		r.codeBuf = nil // don't keep an unusually large one
		return
	}
	r.codeBuf = r.codeBuf[:n]
}

// field expands a word which is an argument, unless it could result in more
// than one field. It reports whether there is any field.
func (w *wordCode) field(r *Runner) (str string, exists, ok bool) {
	if len(w.parts) != 1 {
		base := len(r.codeBuf)
		if exists, ok = w.addField(r); exists && ok {
			str = string(r.codeBuf[base:])
		}
		r.cutCodeBuf(base)
		return str, exists, ok
	}
	p := &w.parts[0]
	if str, ok = p.str(r); !ok || p.quoted {
		return str, true, ok
	}
	return str, str != "", r.singleField(str)
}

// addField is like [wordCode.field], but appends to r.codeBuf.
func (w *wordCode) addField(r *Runner) (exists, ok bool) {
	if w.params {
		return false, false
	}
	base := len(r.codeBuf)
	for i := range w.parts {
		p := &w.parts[i]
		start := len(r.codeBuf)
		if !p.add(r) {
			return false, false
		}
		if added := r.codeBuf[start:]; !p.quoted && len(added) > 0 &&
			!r.singleField(unsafe.String(&added[0], len(added))) {
			return false, false
		}
	}
	size := len(r.codeBuf) - base
	return size > 0 || w.quoted, size <= internal.MaxExpandSize
}

func (r *Runner) singleField(str string) bool {
	ifs, ok := r.ifs()
	return ok && expand.SingleField(str, ifs)
}

func (r *Runner) ifs() (string, bool) {
	vr := r.sym(r.ifsSym)
	if !vr.Set {
		return expand.DefaultIFS, true
	}
	return vr.Str, vr.Kind == expand.String && !vr.noStr
}

// appendFields expands arguments.
func (r *Runner) appendFields(fields []string, words []wordCode) ([]string, bool) {
	for i := range words {
		w := &words[i]
		if w.params {
			fields = append(fields, r.Params...)
			continue
		}
		str, exists, ok := w.field(r)
		if !ok {
			return fields, false
		}
		if exists {
			fields = append(fields, str)
		}
	}
	return fields, true
}

// words compiles arguments, if it can compile all of them.
func (c *compiler) words(words []*syntax.Word) ([]wordCode, bool) {
	codes := make([]wordCode, len(words))
	for i, word := range words {
		code := c.word(word, true)
		if code == nil {
			return nil, false
		}
		codes[i] = *code
	}
	return codes, true
}

// word compiles a word, given that field is set for an argument, rather than
// one which isn't split into fields. It returns nil if it can't.
func (c *compiler) word(word *syntax.Word, field bool) *wordCode {
	code := &wordCode{}
	if word == nil {
		return code
	}
	if field && len(word.Parts) == 1 {
		if dq, ok := word.Parts[0].(*syntax.DblQuoted); ok && !dq.Dollar && len(dq.Parts) == 1 {
			if pe, ok := dq.Parts[0].(*syntax.ParamExp); ok && expand.PlainParam(pe) && pe.Param.Value == "@" {
				code.params = true
				return code
			}
		}
	}
	for _, part := range word.Parts {
		switch part := part.(type) {
		case *syntax.Lit:
			if !expand.PlainLit(part.Value, field) {
				if field || strings.Contains(part.Value, "~") {
					return nil
				}
			}
			code.lit(c.constant(part))
		case *syntax.SglQuoted:
			code.quoted = true
			code.lit(c.constant(part))
		case *syntax.DblQuoted:
			if part.Dollar {
				return nil
			}
			code.quoted = true
			for _, inner := range part.Parts {
				if lit, ok := inner.(*syntax.Lit); ok {
					code.lit(c.constant(&syntax.DblQuoted{Parts: []syntax.WordPart{lit}}))
					continue
				}
				if !c.expansion(code, inner, true) {
					return nil
				}
			}
		default:
			if !c.expansion(code, part, !field) {
				return nil
			}
		}
	}
	return code
}

// constant returns the value of a part without any expansions.
func (c *compiler) constant(part syntax.WordPart) string {
	return c.r.literal(&syntax.Word{Parts: []syntax.WordPart{part}})
}

func (w *wordCode) lit(s string) {
	if n := len(w.parts); n > 0 && w.parts[n-1].kind == partLit {
		w.parts[n-1].lit += s
		return
	}
	if s != "" || w.quoted {
		w.parts = append(w.parts, wordPart{kind: partLit, lit: s, quoted: true})
	}
}

// constStr returns the word's value if it has no expansions.
func (w *wordCode) constStr() (string, bool) {
	switch {
	case w == nil || w.params || len(w.parts) > 1:
		return "", false
	case len(w.parts) == 0:
		return "", true
	}
	return w.parts[0].lit, w.parts[0].kind == partLit
}

// expansion compiles an expansion into a part of a word.
func (c *compiler) expansion(code *wordCode, part syntax.WordPart, quoted bool) bool {
	var p wordPart
	switch part := part.(type) {
	case *syntax.ParamExp:
		var ok bool
		if p, ok = c.param(part); !ok {
			return false
		}
	case *syntax.ArithmExp:
		if part.Bracket || part.Unsigned {
			return false
		}
		n := c.arithm(part.X)
		if n == nil {
			return false
		}
		p = wordPart{kind: partInt, int: n}
	default:
		return false
	}
	p.quoted = quoted
	code.parts = append(code.parts, p)
	return true
}

// param compiles a parameter expansion with a single value.
func (c *compiler) param(pe *syntax.ParamExp) (wordPart, bool) {
	none := wordPart{}
	if pe.Bad != "" || expand.UnsupportedParam(pe) || pe.Excl || pe.Names != 0 {
		return none, false
	}
	name := pe.Param.Value
	if pe.Length && pe.Index != nil {
		if word, ok := pe.Index.(*syntax.Word); ok && (word.Lit() == "@" || word.Lit() == "*") {
			s := c.varSymbol(name)
			return wordPart{kind: partInt, int: &intExpr{fn: func(r *Runner) (int64, bool) {
				vr := r.sym(s)
				switch {
				case vr.Kind == expand.Indexed:
					return int64(len(vr.List)), true
				case vr.Kind == expand.Associative:
					return int64(len(vr.Map)), true
				}
				return 0, false
			}}}, s != nil
		}
	}
	base, ok := c.paramValue(pe, name)
	if !ok {
		return none, false
	}
	switch {
	case pe.Length:
		return wordPart{kind: partInt, int: &intExpr{fn: func(r *Runner) (int64, bool) {
			str, ok := base.str(r)
			if len(str) < 64 {
				return int64(utf8.RuneCountInString(str)), ok
			}
			return int64(r.runeCount(str)), ok
		}}}, true
	case pe.Slice != nil:
		return c.slice(pe.Slice, base)
	case pe.Repl != nil:
		return c.replace(pe.Repl, base)
	case pe.Exp != nil:
		return c.paramOp(pe.Exp, base)
	}
	return base, true
}

// runeCount counts characters, remembering the last string which only has
// characters of a single byte, such as when a loop goes over each of them.
func (r *Runner) runeCount(s string) int {
	if r.ascii(s) {
		return len(s)
	}
	return utf8.RuneCountInString(s)
}

func (r *Runner) ascii(s string) bool {
	if len(s) == len(r.asciiStr) && (s == "" || unsafe.StringData(s) == unsafe.StringData(r.asciiStr)) {
		return true
	}
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	if len(s) > 64 {
		r.asciiStr = s
	}
	return true
}

// paramValue compiles the parameter of an expansion without its operators.
func (c *compiler) paramValue(pe *syntax.ParamExp, name string) (wordPart, bool) {
	none := wordPart{}
	if pe.Index != nil {
		return c.elem(name, pe.Index)
	}
	switch name {
	case "":
		return none, false
	case "#":
		return wordPart{kind: partInt, int: &intExpr{fn: func(r *Runner) (int64, bool) {
			return int64(len(r.Params)), true
		}}}, true
	case "?":
		return wordPart{kind: partInt, int: &intExpr{fn: func(r *Runner) (int64, bool) {
			return int64(r.lastExit.code), true
		}}}, true
	}
	if name[0] >= '1' && name[0] <= '9' {
		n, err := strconv.Atoi(name)
		return wordPart{kind: partParam, n: n}, err == nil
	}
	s := c.varSymbol(name)
	return wordPart{kind: partSym, sym: s}, s != nil
}

// subscript is a compiled array subscript, which depends on the kind of array.
type subscript struct {
	index *intExpr  // nil if it couldn't be compiled
	key   *wordCode // likewise
}

func (c *compiler) subscript(index syntax.ArithmExpr) subscript {
	if word, ok := index.(*syntax.Word); ok {
		if lit := word.Lit(); lit == "@" || lit == "*" {
			return subscript{}
		}
	}
	if _, ok := index.(*syntax.ArithmText); ok {
		return subscript{}
	}
	return subscript{index: c.arithm(index), key: c.word(arithm.Word(index), false)}
}

// indexIn returns the subscript's position in an indexed array.
func (sub *subscript) indexIn(r *Runner, vr *namedVariable) (int, bool) {
	if sub.index == nil {
		return 0, false
	}
	n, ok := sub.index.get(r)
	if !ok {
		return 0, false
	}
	if n < 0 {
		return internal.IndexedAbs(vr.List, vr.Indexes, int(n))
	}
	return int(n), true
}

// elem compiles an array element like ${a[i]}.
func (c *compiler) elem(name string, index syntax.ArithmExpr) (wordPart, bool) {
	s, sub := c.varSymbol(name), c.subscript(index)
	if s == nil || sub.index == nil && sub.key == nil {
		return wordPart{}, false
	}
	return wordPart{kind: partFunc, fn: func(r *Runner) (string, bool) {
		vr := r.sym(s)
		str, found := "", false
		switch vr.Kind {
		case expand.Indexed:
			i, ok := sub.indexIn(r, vr)
			if !ok {
				return "", false
			}
			if vr.Indexes == nil && i < len(vr.List) {
				return vr.List[i], true
			}
			str, found = internal.IndexedElem(vr.List, vr.Indexes, i)
		case expand.Associative:
			if sub.key == nil {
				return "", false
			}
			base := len(r.codeBuf)
			ok := sub.key.add(r)
			if ok {
				key := r.codeBuf[base:]
				str, found = vr.Map[string(key)]
				ok = len(key) > 0 // or else it is an error in arithmetic
			}
			r.cutCodeBuf(base)
			if !ok {
				return "", false
			}
		default:
			return "", false
		}
		return str, found || !r.opts[optNoUnset]
	}}, true
}

// slice compiles the operator in ${x:1:2}.
func (c *compiler) slice(slice *syntax.Slice, base wordPart) (wordPart, bool) {
	var offset, length *intExpr
	if slice.Offset != nil {
		if offset = c.arithm(slice.Offset); offset == nil {
			return wordPart{}, false
		}
	}
	if slice.Length != nil {
		if length = c.arithm(slice.Length); length == nil {
			return wordPart{}, false
		}
	}
	return wordPart{kind: partFunc, fn: func(r *Runner) (string, bool) {
		str, ok := base.str(r)
		if !ok || !r.ascii(str) {
			return "", false
		}
		if offset != nil {
			n, ok := offset.get(r)
			if !ok {
				return "", false
			}
			str = str[expand.SlicePos(int(n), len(str)):]
		}
		if length != nil {
			n, ok := length.get(r)
			if !ok {
				return "", false
			}
			if int(n) < -len(str) {
				return "", false // an error
			}
			str = str[:expand.SlicePos(int(n), len(str))]
		}
		return str, true
	}}, true
}

// plainWord compiles the operand of an operator. Quotes and escapes in it may
// have another meaning when the entire expansion is within quotes, so it only
// supports a literal without any, or a single expansion like $x or "$x".
func (c *compiler) plainWord(word *syntax.Word) (code *wordCode, quoted bool) {
	if word == nil {
		return &wordCode{}, false
	}
	if len(word.Parts) != 1 {
		return nil, false
	}
	part := word.Parts[0]
	if dq, ok := part.(*syntax.DblQuoted); ok && !dq.Dollar && len(dq.Parts) == 1 {
		if _, ok := dq.Parts[0].(*syntax.Lit); ok {
			return nil, false
		}
		part, quoted = dq.Parts[0], true
	}
	switch part := part.(type) {
	case *syntax.Lit:
		if strings.ContainsAny(part.Value, "\\~'\"\x00") {
			return nil, false
		}
		return &wordCode{parts: []wordPart{{kind: partLit, lit: part.Value}}}, false
	case *syntax.ParamExp:
		if pe := part; expand.PlainParam(pe) {
			if p, ok := c.param(pe); ok {
				return &wordCode{parts: []wordPart{p}}, quoted
			}
		}
	}
	return nil, false
}

// patternChars are those which may have a meaning in a pattern.
const patternChars = "*?[]\\()|@!+"

// paramOp compiles operators such as in ${x#y} and ${x:-y}.
func (c *compiler) paramOp(exp *syntax.Expansion, base wordPart) (wordPart, bool) {
	none := wordPart{}
	part := func(fn strFunc) (wordPart, bool) { return wordPart{kind: partFunc, fn: fn}, true }
	arg, quoted := c.plainWord(exp.Word)
	if arg == nil {
		return none, false
	}
	lit, isLit := arg.constStr()
	switch exp.Op {
	case syntax.RemSmallPrefix, syntax.RemLargePrefix, syntax.RemSmallSuffix, syntax.RemLargeSuffix:
		suffix := exp.Op == syntax.RemSmallSuffix || exp.Op == syntax.RemLargeSuffix
		small := exp.Op == syntax.RemSmallPrefix || exp.Op == syntax.RemSmallSuffix
		if isLit {
			if len(lit) > internal.MaxPatternSize {
				return none, false
			}
			if simple, ok := pattern.ParseSimple(lit); ok {
				if _, ok := simple.TrimPrefix("", small); ok {
					trim := simple.TrimPrefix
					if suffix {
						trim = simple.TrimSuffix
					}
					return part(func(r *Runner) (string, bool) {
						str, ok := base.str(r)
						if ok {
							str, _ = trim(str, small)
						}
						return str, ok
					})
				}
			}
			return part(func(r *Runner) (string, bool) {
				str, ok := base.str(r)
				if ok {
					str = expand.RemovePattern(r.ecfg, str, lit, suffix, small)
				}
				return str, ok
			})
		}
		return part(func(r *Runner) (string, bool) {
			str, ok := base.str(r)
			pat, ok2 := arg.str(r)
			if !ok || !ok2 || !quoted && strings.ContainsAny(pat, patternChars) {
				return "", false
			}
			if suffix {
				return strings.TrimSuffix(str, pat), true
			}
			return strings.TrimPrefix(str, pat), true
		})
	case syntax.DefaultUnsetOrNull, syntax.AlternateUnsetOrNull:
		alternate := exp.Op == syntax.AlternateUnsetOrNull
		return part(func(r *Runner) (string, bool) {
			str, ok := base.str(r)
			if !ok {
				return "", false // such as when unset with nounset
			}
			if (str == "") == alternate {
				return str, true
			}
			return arg.str(r)
		})
	case syntax.UpperAll, syntax.LowerAll:
		if exp.Word != nil {
			return none, false
		}
		return part(func(r *Runner) (string, bool) {
			str, ok := base.str(r)
			if !ok || !r.ascii(str) {
				return "", false
			}
			if exp.Op == syntax.UpperAll {
				return strings.ToUpper(str), true
			}
			return strings.ToLower(str), true
		})
	}
	return none, false
}

// replace compiles the operator in ${x/y/z}, unless y is a pattern.
func (c *compiler) replace(repl *syntax.Replace, base wordPart) (wordPart, bool) {
	orig, _ := c.plainWord(repl.Orig)
	lit, ok := orig.constStr()
	with := c.word(repl.With, false)
	if !ok || with == nil || lit == "" || strings.ContainsAny(lit, patternChars) || lit[0] == '#' || lit[0] == '%' {
		return wordPart{}, false
	}
	n := 1
	if repl.All {
		n = -1
	}
	return wordPart{kind: partFunc, fn: func(r *Runner) (string, bool) {
		str, ok := base.str(r)
		if !ok {
			return "", false
		}
		val, ok := with.str(r)
		if !ok || len(val) > len(lit) && len(str)/len(lit)*len(val) > internal.MaxExpandSize {
			return "", false
		}
		return strings.Replace(str, lit, val, n), true
	}}, true
}
