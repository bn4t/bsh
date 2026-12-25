package expand

import (
	"github.com/bn4t/bsh/internal/sh/internal"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// quickArithm evaluates arithmetic expressions on plain numbers and variables
// holding them, like i<n or sum+=i*2, which is what most loops do, without
// turning each number into a string and back. It reports false for any other
// expression, having had no effects, for [expander.arithm] to evaluate it.
// Both must give the same results.
func quickArithm(env Environ, expr syntax.ArithmExpr) (int64, bool) {
	ints, ok := env.(internal.IntVars)
	if !ok {
		return 0, false
	}
	// Only the outermost operator may assign, once nothing else can fail.
	switch expr := expr.(type) {
	case *syntax.UnaryArithm:
		if expr.Op != syntax.Inc && expr.Op != syntax.Dec {
			break
		}
		name := arithmName(expr.X)
		if name == "" {
			return 0, false
		}
		old, ok := ints.IntVar(name)
		if !ok {
			return 0, false
		}
		val := old + 1
		if expr.Op == syntax.Dec {
			val = old - 1
		}
		if !ints.SetIntVar(name, val) {
			return 0, false
		}
		if expr.Post {
			return old, true
		}
		return val, true
	case *syntax.BinaryArithm:
		switch expr.Op {
		case syntax.Assgn, syntax.AddAssgn, syntax.SubAssgn, syntax.MulAssgn,
			syntax.QuoAssgn, syntax.RemAssgn, syntax.AndAssgn, syntax.OrAssgn,
			syntax.XorAssgn, syntax.ShlAssgn, syntax.ShrAssgn:
		default:
			return pureArithm(ints, expr)
		}
		name := arithmName(expr.X)
		if name == "" {
			return 0, false
		}
		val, ok := pureArithm(ints, expr.Y)
		if !ok {
			return 0, false
		}
		if expr.Op != syntax.Assgn {
			old, ok := ints.IntVar(name)
			if !ok {
				return 0, false
			}
			var err error
			if val, err = binArit(assgnBinOp(expr.Op), old, val); err != nil {
				return 0, false
			}
		}
		return val, ints.SetIntVar(name, val)
	}
	return pureArithm(ints, expr)
}

// arithmName returns the name of a plain variable in an expression, if any.
func arithmName(expr syntax.ArithmExpr) string {
	if word, ok := expr.(*syntax.Word); ok && len(word.Parts) == 1 {
		if lit, ok := word.Parts[0].(*syntax.Lit); ok && nameStart(lit.Value) && syntax.ValidName(lit.Value) {
			return lit.Value
		}
	}
	return ""
}

func nameStart(s string) bool {
	return s != "" && (s[0] >= 'a' && s[0] <= 'z' || s[0] >= 'A' && s[0] <= 'Z' || s[0] == '_')
}

// pureArithm implements [quickArithm] for expressions without assignments.
func pureArithm(ints internal.IntVars, expr syntax.ArithmExpr) (int64, bool) {
	switch expr := expr.(type) {
	case *syntax.Word:
		if len(expr.Parts) != 1 {
			return 0, false
		}
		switch part := expr.Parts[0].(type) {
		case *syntax.Lit:
			if nameStart(part.Value) {
				// Not a valid name if it is something like a\b,
				// in which case there is no such variable.
				return ints.IntVar(part.Value)
			}
			return parseArithmNum(part.Value)
		case *syntax.ParamExp:
			if simpleParam(part) {
				return ints.IntVar(part.Param.Value)
			}
		}
	case *syntax.ParenArithm:
		return pureArithm(ints, expr.X)
	case *syntax.UnaryArithm:
		if expr.Op == syntax.Inc || expr.Op == syntax.Dec {
			return 0, false
		}
		x, ok := pureArithm(ints, expr.X)
		if !ok {
			return 0, false
		}
		switch expr.Op {
		case syntax.Not:
			return int64(oneIf(x == 0)), true
		case syntax.BitNegation:
			return ^x, true
		case syntax.Plus:
			return x, true
		case syntax.Minus:
			return -x, true
		}
	case *syntax.BinaryArithm:
		switch expr.Op {
		case syntax.Add, syntax.Sub, syntax.Mul, syntax.Quo, syntax.Rem,
			syntax.Eql, syntax.Neq, syntax.Lss, syntax.Leq, syntax.Gtr, syntax.Geq,
			syntax.And, syntax.Or, syntax.Xor, syntax.Shl, syntax.Shr:
		default:
			return 0, false // such as those which may not evaluate both sides
		}
		x, ok := pureArithm(ints, expr.X)
		if !ok {
			return 0, false
		}
		y, ok := pureArithm(ints, expr.Y)
		if !ok {
			return 0, false
		}
		if word := ArithmJoinsMinus(expr); word != nil {
			if n, ok := pureArithm(ints, word); !ok || n < 0 {
				return 0, false
			}
		}
		val, err := binArit(expr.Op, x, y)
		return val, err == nil
	}
	return 0, false
}
