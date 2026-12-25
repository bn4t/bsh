// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package expand

import (
	"fmt"
	"strings"

	"github.com/bn4t/bsh/internal/sh/internal"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// Bash performs all expansions in an arithmetic expression before parsing it,
// so they result in text rather than in values: with e='1+2', $(($e*2)) is 5,
// and with an empty n, $((1+$n)) is an error. All of them are performed, even
// in operands which turn out not to be evaluated, like $(cmd) in 0 && $(cmd).
//
// As we parse expressions along with the program, this matters only if any
// expansion results in something other than a single number or name. Only then
// is the expression put together as text and parsed again.
//
// One difference remains: with n=-3, Bash takes $((x-$n)) for x-- and fails.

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
	}
	return false
}

// arithmElem reports whether pe is an array element without a dollar, as in
// $((a[i])).
func arithmElem(pe *syntax.ParamExp) bool {
	return pe.Short && pe.Index != nil && !pe.Dollar.IsValid()
}

// evalArithm performs the expansions in an expression and evaluates it.
func (e *expander) evalArithm(expr syntax.ArithmExpr) (int, error) {
	if ArithmExpands(expr) {
		var err error
		if expr, err = e.expandArithm(expr); err != nil {
			return 0, err
		}
	}
	return e.arithm(expr)
}

// expandArithm returns an expression with the results of its expansions.
func (e *expander) expandArithm(expr syntax.ArithmExpr) (syntax.ArithmExpr, error) {
	x := arithmExpander{e: e}
	expr, err := x.expand(expr)
	if err != nil || !x.reparse {
		return expr, err
	}
	var text arithmText
	text.add(expr)
	return e.parseArithmText(text.String())
}

// arithmExpander performs the expansions in an expression.
type arithmExpander struct {
	e *expander
	// reparse is set if any of them isn't a single number or name.
	reparse bool
}

// expand returns expr with its expansions performed, as a copy where needed.
// It visits each node once, as expressions may be nested deeply.
func (x *arithmExpander) expand(expr syntax.ArithmExpr) (syntax.ArithmExpr, error) {
	x.e.depth++ // like arithm
	defer func() { x.e.depth-- }()
	var err error
	switch expr := expr.(type) {
	case *syntax.Word:
		return x.word(expr)
	case *syntax.ParenArithm:
		expanded := *expr
		expanded.X, err = x.expand(expr.X)
		return &expanded, err
	case *syntax.UnaryArithm:
		expanded := *expr
		expanded.X, err = x.expand(expr.X)
		return &expanded, err
	case *syntax.BinaryArithm:
		expanded := *expr
		if expanded.X, err = x.expand(expr.X); err != nil {
			return nil, err
		}
		expanded.Y, err = x.expand(expr.Y)
		return &expanded, err
	}
	return expr, nil
}

func (x *arithmExpander) word(word *syntax.Word) (syntax.ArithmExpr, error) {
	if len(word.Parts) == 1 {
		if pe, ok := word.Parts[0].(*syntax.ParamExp); ok && arithmElem(pe) {
			expanded := *pe
			var err error
			if expanded.Index, err = x.index(pe); err != nil {
				return nil, err
			}
			return &syntax.Word{Parts: []syntax.WordPart{&expanded}}, nil
		}
	}
	if !ArithmExpands(word) {
		return word, nil
	}
	str, err := x.e.literal(word)
	if err != nil {
		return nil, internal.ArithmExpandError{Err: err}
	}
	if s := strings.TrimSpace(str); syntax.ValidName(s) {
		str = s
	} else if _, ok := parseArithmNum(s); ok {
		str = s
	} else {
		x.reparse = true
	}
	return &syntax.Word{Parts: []syntax.WordPart{
		&syntax.Lit{ValuePos: word.Pos(), ValueEnd: word.End(), Value: str},
	}}, nil
}

// index expands the subscript of an array element. It is an expression of its
// own, or the key of an associative array.
func (x *arithmExpander) index(pe *syntax.ParamExp) (syntax.ArithmExpr, error) {
	vr := x.e.Env.Get(pe.Param.Value)
	if n, v := vr.Resolve(x.e.Env); n != "" {
		vr = v
	}
	if vr.Kind == Associative {
		key, err := x.e.assocKey(pe.Index)
		if err != nil {
			return nil, internal.ArithmExpandError{Err: err}
		}
		return &syntax.Word{Parts: []syntax.WordPart{&syntax.SglQuoted{Value: key}}}, nil
	}
	idx, err := x.e.expandArithm(pe.Index)
	return idx, internal.Fatal(err)
}

// arithmText turns an expression back into text, with spaces where there were
// any. Unlike [syntax.Printer] it doesn't quote anything.
type arithmText struct {
	strings.Builder
	end syntax.Pos // of what was added last
}

func (t *arithmText) token(s string, pos syntax.Pos) {
	if t.end.IsValid() && pos.IsValid() && pos.Offset() > t.end.Offset() {
		t.WriteByte(' ')
	}
	t.WriteString(s)
}

func (t *arithmText) add(expr syntax.ArithmExpr) {
	switch expr := expr.(type) {
	case *syntax.Word:
		t.token("", expr.Pos())
		for _, part := range expr.Parts {
			switch part := part.(type) {
			case *syntax.Lit:
				t.WriteString(part.Value)
			case *syntax.SglQuoted:
				t.WriteString(part.Value)
			case *syntax.ParamExp:
				var idx arithmText // its positions may be of another text
				idx.add(part.Index)
				t.WriteString(part.Param.Value + "[" + idx.String() + "]")
			}
		}
		t.end = expr.End()
	case *syntax.ParenArithm:
		t.token("(", expr.Lparen)
		t.end = syntax.Pos{}
		t.add(expr.X)
		t.WriteString(")")
		t.end = expr.End()
	case *syntax.UnaryArithm:
		if expr.Post {
			t.add(expr.X)
			t.token(expr.Op.String(), expr.OpPos)
			t.end = expr.End()
			return
		}
		t.token(expr.Op.String(), expr.OpPos)
		op := expr.Op.String()
		t.end = syntax.NewPos(expr.OpPos.Offset()+uint(len(op)), expr.OpPos.Line(), expr.OpPos.Col()+uint(len(op)))
		t.add(expr.X)
	case *syntax.BinaryArithm:
		t.add(expr.X)
		op := expr.Op.String()
		t.token(op, expr.OpPos)
		t.end = syntax.NewPos(expr.OpPos.Offset()+uint(len(op)), expr.OpPos.Line(), expr.OpPos.Col()+uint(len(op)))
		t.add(expr.Y)
	}
}

// parseArithmText parses an expression which is the result of expansions or
// the value of a variable, so that it can't have any expansions itself.
func (e *expander) parseArithmText(str string) (syntax.ArithmExpr, error) {
	str = strings.TrimSpace(str)
	if str == "" {
		str = "0"
	}
	expr, err := e.parseArithm(str)
	if err != nil {
		return nil, fmt.Errorf("%s: arithmetic syntax error in expression", str)
	}
	if !arithmValueExpr(expr) {
		return nil, fmt.Errorf("%s: arithmetic syntax error: operand expected", str)
	}
	if word, ok := expr.(*syntax.Word); ok && word.Lit() == str && !syntax.ValidName(str) {
		if _, ok := parseArithmNum(str); !ok {
			// A single token which is neither a number nor a name.
			return nil, fmt.Errorf("%s: value too great for base", str)
		}
	}
	return expr, nil
}
