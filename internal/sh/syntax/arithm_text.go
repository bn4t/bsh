// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package syntax

import (
	"io"
	"slices"
	"strings"
)

// ArithmTexts makes the parser accept any text as an arithmetic expression in
// Bash, as Bash only parses expressions when it evaluates them. Those which
// can't be parsed result in [*ArithmText] nodes, rather than in errors.
//
// It also tells $((cmd); cmd) and ((cmd); cmd) apart from arithmetic, and keeps
// bad substitutions such as ${x y} as [ParamExp.Bad], as Bash rejects them only
// once they're expanded.
func ArithmTexts(enabled bool) ParserOption {
	return func(p *Parser) { p.arithmTexts = enabled }
}

// ArithmText is an arithmetic expression which can't be parsed until its
// expansions have been performed, if at all, such as "1 $x" or "1 +".
//
// Parts are like those of a double-quoted string which may contain further
// double quotes. They are empty for a blank expression, like $(( )).
//
// This node will only appear with the option [ArithmTexts].
type ArithmText struct {
	ValuePos, ValueEnd Pos
	Parts              []WordPart
}

func (*ArithmText) arithmExprNode() {}

func (a *ArithmText) Pos() Pos { return a.ValuePos }
func (a *ArithmText) End() Pos { return a.ValueEnd }

// ArithmeticText parses all of the input as the text of an arithmetic
// expression, only looking for expansions; see [ArithmText].
func (p *Parser) ArithmeticText(r io.Reader) (*ArithmText, error) {
	p.reset()
	p.f = &File{}
	p.src = r
	p.rune()
	x := p.arithmTextUntil(arithmEndEOF)
	return x, p.err
}

// arithmEndKind is what ends the text of an arithmetic expression.
type arithmEndKind uint8

const (
	arithmEndEOF    arithmEndKind = iota
	arithmEndParen                // the first of the two in $((x))
	arithmEndBrack                // $[x]
	arithmEndLoop                 // a semicolon or parenthesis, in for ((x; x; x))
	arithmEndOffset               // a colon or brace, in ${a:x:x}
	arithmEndLength               // ${a:x:x}
)

// arithmTextState tracks what is open in the text being lexed.
type arithmTextState struct {
	end                   arithmEndKind
	parens, bracks, quest int
	sglQuoted             bool
}

// ends reports whether r ends the text.
func (s *arithmTextState) ends(r rune) bool {
	if s.sglQuoted {
		return false
	}
	switch s.end {
	case arithmEndParen:
		return r == ')' && s.parens == 0
	case arithmEndBrack:
		return r == ']' && s.bracks == 0
	case arithmEndLoop:
		return (r == ')' || r == ';') && s.parens == 0
	case arithmEndOffset:
		return r == '}' || r == ':' && s.parens == 0 && s.quest == 0
	case arithmEndLength:
		return r == '}'
	}
	return false
}

func (p *Parser) advanceLitArithmText(r rune) {
	s := &p.arithmText
loop:
	for p.newLit(r); r != runeEOF; r = p.rune() {
		if s.ends(r) {
			break
		}
		switch r {
		case escNewl, '`', '$':
			break loop
		case '\'':
			s.sglQuoted = !s.sglQuoted
			continue
		}
		if s.sglQuoted {
			continue
		}
		switch r {
		case '"':
			break loop
		case '\\':
			if p.rune() == runeEOF {
				break loop
			}
		case '(':
			s.parens++
		case ')':
			s.parens--
		case '[':
			s.bracks++
		case ']':
			s.bracks--
		case '?':
			s.quest++
		case ':':
			s.quest--
		}
	}
	p.tok, p.val = _Lit, p.endLit()
}

// arithmTextUntil parses the text of an expression, leaving the rune which
// ends it as the next one.
func (p *Parser) arithmTextUntil(end arithmEndKind) *ArithmText {
	oldState, oldQuote := p.arithmText, p.quote
	p.arithmText, p.quote = arithmTextState{end: end}, arithmTextQuote
	x := &ArithmText{ValuePos: p.nextPos()}
	p.next()
	x.Parts = p.wordParts()
	x.ValueEnd = p.nextPos()
	p.arithmText, p.quote = oldState, oldQuote
	if len(x.Parts) > 0 {
		if l, ok := x.Parts[0].(*Lit); ok {
			// Bash doesn't show leading spaces in errors either.
			if l.Value = strings.TrimLeft(l.Value, " \t\r\n"); l.Value == "" {
				x.Parts = x.Parts[1:]
			}
		}
	}
	return x
}

// arithmOr calls parse to parse an expression followed by what end says,
// starting after the current token. If that fails, it starts over and takes
// the expression as text. That may fail too, such as when the input ends.
func (p *Parser) arithmOr(end arithmEndKind, parse func() (ArithmExpr, bool)) ArithmExpr {
	if !p.arithmTexts || p.lang != LangBash {
		x, _ := parse()
		return x
	}
	offs := p.offs + int64(p.bsp)
	isText := p.arithmSeen[offs] != 0
	mark := p.mark()
	defer p.unmark()
	if !isText {
		x, ok := parse()
		if ok && p.err == nil {
			return x
		}
		if !p.rewind(mark) {
			return x // not a syntax error
		}
		p.setArithmSeen(offs, arithmSeenText)
	}
	x := p.arithmTextUntil(end)
	p.next()
	return x
}

// arithmSeenKind records how something which looked like an arithmetic
// expression was parsed, as parsing what is around it as text or commands
// comes across it again. Nested ones would take exponential time otherwise.
type arithmSeenKind uint8

const (
	arithmSeenText arithmSeenKind = iota + 1
	arithmSeenCmd
)

func (p *Parser) setArithmSeen(offs int64, kind arithmSeenKind) {
	if p.arithmSeen == nil {
		p.arithmSeen = make(map[int64]arithmSeenKind)
	}
	p.arithmSeen[offs] = kind
}

// dblParenExpr parses the expression in ((x)) or $((x)) up to its closing
// parentheses. It returns false if those aren't next to each other, in which
// case the parser is back where it started, after the opening ones.
func (p *Parser) dblParenExpr(left token, lpos Pos, unsigned *bool) (ArithmExpr, bool) {
	parse := func() (ArithmExpr, bool) {
		p.next()
		if p.got(hash) {
			*unsigned = true
			p.checkLang(lpos, LangMirBSDKorn, "unsigned expressions")
		}
		x := p.followArithm(left, lpos)
		return x, p.peekArithmEnd()
	}
	if !p.arithmTexts || p.lang != LangBash {
		x, _ := parse()
		return x, true
	}
	offs := p.offs + int64(p.bsp)
	if p.arithmSeen[offs] == arithmSeenCmd {
		return nil, false
	}
	mark := p.mark()
	defer p.unmark()
	x := p.arithmOr(arithmEndParen, parse)
	if p.tok == rightParen && p.r == runeEOF {
		p.next() // so that more input may help
	}
	if p.tok == rightParen && p.r != ')' && p.rewind(mark) {
		p.setArithmSeen(offs, arithmSeenCmd)
		return nil, false
	}
	return x, true
}

// secondParen makes the second parenthesis in "((" or "$((" the current
// token, once it is clear that they don't start an arithmetic expression.
func (p *Parser) secondParen(pos Pos) {
	p.tok, p.pos, p.spaced = leftParen, pos, false
	if p.r == '(' {
		p.rune()
		p.tok = dblLeftParen
	}
}

// parserMark is the state of a [Parser] at a position in the input which it
// may return to; see [Parser.mark].
type parserMark struct {
	bsp             uint
	r               rune
	w               int
	offs, line, col int64
	spaced          bool
	tok             token
	val             string
	pos             Pos
	quote           quoteState
	eqlOffs         int
	nakedIndex      bool
	escNewlPos      Pos
	escNewlEnd      int64
	buriedHdocs     int
	heredocs        []*Redirect
	hdocStops       [][]byte
	hdocClosePos    Pos
	openNodes       int
	openBquotes     int
	bquoteDbls      uint64
	lastBquoteEsc   int
	lastBquoteLen   int
	plainBs         int
	lastBsNewl      bool
	rxOpenParens    int
	wordCont        bool
	accComs         []Comment
	stops           [3]string
	unsepEnds       bool
	lineCom         Pos
	arithmText      arithmTextState
	aliasTexts      []aliasText
	aliasEnd        int64
	inserted        int
}

// mark returns the current state for [Parser.rewind]. It must be followed by
// a call to [Parser.unmark], up to which all input is kept.
func (p *Parser) mark() *parserMark {
	if p.marks == 0 {
		p.inserted = p.inserted[:0]
		p.markFrom = p.offs + int64(p.bsp-min(p.bsp, uint(p.w))) // including [Parser.r]
	}
	p.marks++
	return &parserMark{
		bsp: p.bsp, r: p.r, w: p.w, offs: p.offs, line: p.line, col: p.col,
		spaced: p.spaced, tok: p.tok, val: p.val, pos: p.pos,
		quote: p.quote, eqlOffs: p.eqlOffs, nakedIndex: p.nakedIndex,
		escNewlPos: p.escNewlPos, escNewlEnd: p.escNewlEnd,
		buriedHdocs: p.buriedHdocs, heredocs: slices.Clone(p.heredocs),
		hdocStops: p.hdocStops, hdocClosePos: p.hdocClosePos,
		openNodes: p.openNodes, openBquotes: p.openBquotes,
		bquoteDbls: p.bquoteDbls, lastBquoteEsc: p.lastBquoteEsc,
		lastBquoteLen: p.lastBquoteLen, plainBs: p.plainBs, lastBsNewl: p.lastBsNewl,
		rxOpenParens: p.rxOpenParens, wordCont: p.wordCont,
		accComs: slices.Clone(p.accComs), stops: p.stops,
		unsepEnds: p.unsepEnds, lineCom: p.lineCom, arithmText: p.arithmText,
		aliasTexts: slices.Clone(p.aliasTexts), aliasEnd: p.aliasEnd, inserted: len(p.inserted),
	}
}

func (p *Parser) unmark() { p.marks-- }

// rewind returns to an earlier state, clearing any syntax error.
// It returns false after any other error, such as failing to read.
func (p *Parser) rewind(m *parserMark) bool {
	if p.err != nil {
		switch p.err.(type) {
		case ParseError, LangError:
		default:
			return false
		}
	}
	p.removeInserted(m)
	p.bsp = uint(m.offs + int64(m.bsp) - p.offs)
	p.err = nil
	p.r, p.w, p.line, p.col = m.r, m.w, m.line, m.col
	p.spaced, p.tok, p.val, p.pos = m.spaced, m.tok, m.val, m.pos
	p.quote, p.eqlOffs, p.nakedIndex = m.quote, m.eqlOffs, m.nakedIndex
	p.escNewlPos, p.escNewlEnd = m.escNewlPos, m.escNewlEnd
	p.buriedHdocs, p.heredocs = m.buriedHdocs, slices.Clone(m.heredocs)
	p.hdocStops, p.hdocClosePos = m.hdocStops, m.hdocClosePos
	p.openNodes, p.openBquotes = m.openNodes, m.openBquotes
	p.bquoteDbls, p.lastBquoteEsc = m.bquoteDbls, m.lastBquoteEsc
	p.lastBquoteLen, p.plainBs, p.lastBsNewl = m.lastBquoteLen, m.plainBs, m.lastBsNewl
	p.rxOpenParens, p.wordCont = m.rxOpenParens, m.wordCont
	p.accComs, p.stops = slices.Clone(m.accComs), m.stops
	p.unsepEnds, p.lineCom, p.arithmText = m.unsepEnds, m.lineCom, m.arithmText
	p.inLit, p.litCopy = false, false
	return true
}
