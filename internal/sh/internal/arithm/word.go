// Copyright (c) 2026, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

// Package arithm holds helpers for arithmetic expressions shared by the
// expand and interp packages. It is separate from the internal package,
// which cannot import syntax as the syntax tests import it.
package arithm

import (
	"strings"

	"github.com/bn4t/bsh/internal/sh/syntax"
)

// Word rebuilds the word which an arithmetic expression was parsed from.
// Bash expands an associative array subscript as a word, but an unquoted
// subscript like foo-bar or $x - 1 parses as an arithmetic expression.
//
// Whitespace right after the opening bracket and right before the closing one
// is not kept, so m[ x ] is treated like m[x], whereas Bash treats them as
// different elements.
func Word(expr syntax.ArithmExpr) *syntax.Word {
	if word, ok := expr.(*syntax.Word); ok {
		return word
	}
	if text, ok := expr.(*syntax.ArithmText); ok {
		return &syntax.Word{Parts: text.Parts}
	}
	var b wordBuilder
	b.add(expr)
	return &syntax.Word{Parts: b.parts}
}

type wordBuilder struct {
	parts []syntax.WordPart
	end   syntax.Pos // of what was added last
}

// quoted adds a string which must not be expanded, after any spaces before its
// position.
func (b *wordBuilder) quoted(s string, pos syntax.Pos) {
	if b.end.IsValid() && pos.IsValid() {
		n := int(pos.Offset()) - int(b.end.Offset())
		if pos.Line() != b.end.Line() {
			n = 1 // an escaped newline is no part of the word
		}
		if n > 0 {
			s = strings.Repeat(" ", min(n, 64)) + s
		}
	}
	if s != "" {
		b.parts = append(b.parts, &syntax.SglQuoted{Value: s})
	}
}

// op adds an operator, which is quoted so that a key like ~x isn't expanded.
func (b *wordBuilder) op(s string, pos syntax.Pos) {
	b.quoted(s, pos)
	b.end = syntax.Pos{}
	if pos.IsValid() {
		n := uint(len(s))
		b.end = syntax.NewPos(pos.Offset()+n, pos.Line(), pos.Col()+n)
	}
}

func (b *wordBuilder) add(expr syntax.ArithmExpr) {
	switch expr := expr.(type) {
	case *syntax.Word:
		b.quoted("", expr.Pos())
		b.parts = append(b.parts, expr.Parts...)
		b.end = expr.End()
	case *syntax.BinaryArithm:
		b.add(expr.X)
		b.op(expr.Op.String(), expr.OpPos)
		b.add(expr.Y)
	case *syntax.UnaryArithm:
		if expr.Post {
			b.add(expr.X)
			b.op(expr.Op.String(), expr.OpPos)
		} else {
			b.op(expr.Op.String(), expr.OpPos)
			b.add(expr.X)
		}
	case *syntax.ParenArithm:
		b.op("(", expr.Lparen)
		b.add(expr.X)
		b.op(")", expr.Rparen)
	}
}
