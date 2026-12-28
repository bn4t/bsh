// Copyright (c) 2016, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

package syntax

import (
	"bytes"
	"io"
	"strings"
	"unicode/utf8"
)

func asciiLetter[T rune | byte](r T) bool {
	return ('a' <= r && r <= 'z') || ('A' <= r && r <= 'Z')
}

func asciiDigit[T rune | byte](r T) bool {
	return r >= '0' && r <= '9'
}

// bytes that form or start a token
func regOps(r rune) bool {
	switch r {
	case ';', '"', '\'', '(', ')', '$', '|', '&', '>', '<', '`':
		return true
	}
	return false
}

// tokenize these inside parameter expansions
func paramOps(r rune) bool {
	switch r {
	case '}', '#', '!', ':', '-', '+', '=', '?', '%', '[', ']', '/', '^',
		',', '@', '*':
		return true
	}
	return false
}

// tokenize these inside arithmetic expansions
func arithmOps(r rune) bool {
	switch r {
	case '+', '-', '!', '~', '*', '/', '%', '(', ')', '^', '<', '>', ':', '=',
		',', '?', '|', '&', '[', ']', '#', '.':
		return true
	}
	return false
}

// letMetaRune reports whether r is a shell metacharacter which ends a let argument
// rather than being an arithmetic operator, as let arguments are regular words.
func letMetaRune(r rune) bool {
	switch r {
	case '|', '&', '<', '>':
		return true
	}
	return false
}

func dquoteEscaped(b byte) bool {
	switch b {
	case '$', '`', '"', '\\':
		return true
	}
	return false
}

// The contexts in which a byte is plain, meaning that it's part of a literal
// and needs no further attention; see [Parser.skipPlain].
const (
	plainNone    uint8 = 1 << iota // unquoted words
	plainOther                     // other words, such as in arithmetic
	plainDquote                    // double quotes
	plainHdoc                      // here-documents
	plainSquote                    // single quotes
	plainComment                   // comments
)

var plainBytes = func() (table [256]uint8) {
	for b := range table {
		table[b] = plainNone | plainOther | plainDquote | plainHdoc | plainSquote | plainComment
	}
	for _, special := range []struct {
		context uint8
		bytes   string
	}{
		{plainNone, " \t&|;()\\><`\"'$?*+@!=}{[#"},
		{plainOther, " \t&|;()\\><`\"'$?*+@!=}{[#]/:%^,~.-"},
		{plainDquote, "\\`\"$"},
		{plainHdoc, "\\`$"},
		{plainSquote, "\\`'"},
		{plainComment, "\\`"},
	} {
		// The lexer counts lines and drops null bytes and
		// carriage returns before newlines everywhere.
		for _, b := range []byte(special.bytes + "\n\r\x00") {
			table[b] &^= special.context
		}
	}
	return table
}()

// Sentinel rune values used by [Parser.rune]. They are above [utf8.MaxRune]
// so that they can never collide with runes decoded from the input.
const (
	runeEOF rune = utf8.MaxRune + 1 // the input ran out, or we stopped early
	escNewl rune = utf8.MaxRune + 2 // an escaped newline, "\\\n"
)

func (p *Parser) rune() rune {
	if p.r == '\n' || p.r == escNewl {
		// p.r instead of b so that newline
		// character positions don't have col 0.
		if p.offs+int64(p.bsp) > p.aliasEnd { // not in the text of an alias
			p.line++
		}
		p.col = 0
	}
	// TODO: an escaped "\r\n" has a width of 2,
	// so the line following it starts at column 2.
	p.col += int64(p.w)
	levels, dropped := 0, 0 // for the backslashes before a backquote
retry:
	if p.bsp >= uint(len(p.bs)) && p.inLit && p.litLen() > bufSize {
		// Don't have fill copy the start of a long literal again and again,
		// as the script on standard input is read one line at a time.
		p.litCut(0)
	}
	if p.bsp >= uint(len(p.bs)) && p.fill() == 0 {
		// Necessary for the last position to be correct,
		// even if the buffer kept consumed bytes when a peek hit EOF.
		// TODO: this is not exactly intuitive; figure out a better way.
		p.bsp = uint(len(p.bs)) + 1
		p.r = runeEOF
		p.w = 1
		return p.r
	}
	if b := p.bs[p.bsp]; b < utf8.RuneSelf {
		p.bsp++
		switch b {
		case '\x00':
			// Ignore null bytes while parsing, like bash.
			p.litCut(1)
			p.col++
			goto retry
		case '\r':
			if p.peek() == '\n' { // \r\n turns into \n
				p.litCut(1)
				p.col++
				goto retry
			}
		case '\\':
			if p.plainBs > 0 {
				if p.plainBs--; p.plainBs == 0 && p.lastBsNewl {
					return p.escapedNewline(0)
				}
				break
			}
			// Look at a run of backslashes as a whole, as each escapes the next.
			run := 1
			for p.peekAt(run-1) == '\\' {
				run++
			}
			next := p.peekAt(run - 1)
			newl := next == '\n' || next == '\r' && p.peekAt(run) == '\n'
			left := run
			if p.bquoteNewl = p.openBquotes > 0 && newl && run%2 == 1; p.bquoteNewl {
				left-- // the last one goes along with the newline, before all else
			}
			for ; levels < p.openBquotes && left > 0; levels++ {
				// We turn backquote command substitutions into $(),
				// so we remove the extra backslashes needed by the backquotes.
				odd := left % 2
				left /= 2
				// Backquotes within double quotes also escape double quotes.
				if next != '$' && next != '`' && (next != '"' || p.bquoteDbls&(1<<levels) == 0) {
					left += odd
				}
			}
			if p.bquoteNewl {
				left++
			}
			if dropped = run - left; dropped > 0 {
				p.litCut(1)
				p.col += int64(dropped)
				if left == 0 {
					p.bsp += uint(dropped - 1)
					goto retry
				}
				p.bsp += uint(dropped)
			}
			p.plainBs = left - 1
			p.lastBsNewl = newl && (left%2 == 1 || p.bquoteNewl)
			if left == 1 && p.lastBsNewl {
				return p.escapedNewline(dropped)
			}
		}
		if b == '`' {
			p.lastBquoteEsc, p.lastBquoteLen = levels, dropped
		}
		if p.litCopy {
			p.litBs = append(p.litBs, b)
		}
		p.w, p.r = 1, rune(b)
		return p.r
	}
decodeRune:
	var w int
	p.r, w = utf8.DecodeRuneInString(p.bs[p.bsp:])
	if p.r == utf8.RuneError && w == 1 && !utf8.FullRuneInString(p.bs[p.bsp:]) {
		// we need more bytes to read a full non-ascii rune
		if p.fill() > 0 {
			goto decodeRune
		}
	}
	// Like bash, keep bytes which aren't valid UTF-8 as they are,
	// each as a rune of its own.
	if p.litCopy {
		p.litBs = append(p.litBs, p.bs[p.bsp:p.bsp+uint(w)]...)
	}
	p.bsp += uint(w)
	p.w = w
	return p.r
}

// skipPlain reads the bytes following [Parser.r] which are plain in the given
// context, without looking at them one by one like [Parser.rune]. The last of
// them becomes [Parser.r], which only matters in that it is not special.
func (p *Parser) skipPlain(context uint8) {
	if p.r == '\n' || p.r == escNewl || p.bsp >= uint(len(p.bs)) {
		return // rune counts lines
	}
	rest := p.bs[p.bsp:]
	n := 0
	for n < len(rest) && plainBytes[rest[n]]&context != 0 {
		n++
	}
	if n == 0 {
		return
	}
	if p.litCopy {
		p.litBs = append(p.litBs, rest[:n]...)
	}
	p.col += int64(p.w) + int64(n) - 1
	p.bsp += uint(n)
	p.r, p.w = rune(rest[n-1]), 1
}

// escapedNewline consumes the newline after the backslash just read,
// and records where its run of escaped newlines starts and ends.
// dropped is the number of backslashes before it removed for backquotes.
func (p *Parser) escapedNewline(dropped int) rune {
	w := 1
	if p.peek() == '\r' { // \\\r\n turns into \\\n
		w = 2
	}
	p.litCut(1)
	if p.r != escNewl {
		p.escNewlPos = p.newPos(p.offs+int64(p.bsp)-1-int64(dropped), p.col-int64(dropped))
	}
	p.col += int64(w - 1)
	p.bsp += uint(w)
	p.escNewlEnd = p.offs + int64(p.bsp)
	p.w, p.r = w, escNewl
	return escNewl
}

// srcText gets the text of a [strings.Reader], without copying it,
// or of a [bytes.Reader], which both write all of it at once.
type srcText struct{ s string }

func (t *srcText) WriteString(s string) (int, error) {
	t.s += s
	return len(s), nil
}

func (t *srcText) Write(b []byte) (int, error) { return t.WriteString(string(b)) }

// The size of the chunks in which the input is read, which starts at bufSize
// and grows up to maxBufSize.
const (
	bufSize    = 1 << 10
	maxBufSize = 64 << 10
)

// fill reads more bytes from the input src into bs, which drops
// the bytes at its beginning which are no longer needed.
// The number of read bytes is returned, which is at least one
// unless a read error occurred, such as [io.EOF].
func (p *Parser) fill() (n int) {
	if p.readEOF || p.r == runeEOF {
		// If the reader already gave us [io.EOF], do not try again.
		// If we decided to stop for any reason, do not bother reading either.
		return 0
	}
	if p.readErr != nil {
		// don't use p.errPass as we don't want to overwrite p.tok
		p.err = p.readErr
		return 0
	}
	// Keep the current rune, and any literal which it is a part of.
	from := p.bsp - min(p.bsp, utf8.UTFMax)
	if p.inLit && !p.litCopy {
		from = min(from, p.litStart)
	}
	if p.marks > 0 {
		from = min(from, uint(p.markFrom-p.offs))
	}
	var more string
	if src, ok := p.src.(interface {
		io.WriterTo
		Len() int
	}); ok {
		// The input is in memory already.
		src.WriteTo(&p.srcText)
		more, p.srcText.s = p.srcText.s, ""
		p.readEOF = true
	} else {
		// Read as much as we keep at least, so that copying
		// the start of a long literal again and again stays cheap.
		size := max(min(2*len(p.readBuf), maxBufSize), len(p.bs)-int(from), bufSize)
		if len(p.readBuf) < size {
			p.readBuf = make([]byte, size)
		}
		var err error
		for n == 0 && err == nil {
			n, err = p.src.Read(p.readBuf)
		}
		more = string(p.readBuf[:n])
		p.readErr = err
		if err == io.EOF {
			p.readEOF = true
		} else if err != nil && n == 0 {
			p.err = err
		}
	}
	if more == "" {
		return 0
	}
	p.bs = p.bs[from:] + more
	p.offs += int64(from)
	p.bsp -= from
	p.litStart -= min(p.litStart, from)
	return len(more)
}

// peekAt returns the byte i places after [Parser.r],
// reading more input if needed, or -1 if the input ends before it.
func (p *Parser) peekAt(i int) int {
	for int(p.bsp)+i >= len(p.bs) {
		if p.fill() == 0 {
			return -1
		}
	}
	return int(p.bs[int(p.bsp)+i])
}

func (p *Parser) nextKeepSpaces() {
	r := p.r
	if p.quote != hdocBody && p.quote != hdocBodyTabs {
		// Heredocs handle escaped newlines in a special way, but others do not.
		for r == escNewl {
			r = p.rune()
		}
	}
	p.pos = p.nextPos()
	switch p.quote {
	case runeByRune:
		p.tok = illegalTok
	case dblQuotes:
		switch r {
		case '`', '"', '$':
			p.tok = p.dqToken(r)
		default:
			p.advanceLitDquote(r)
		}
	case zshSubscript:
		switch {
		case r == '`', r == '$':
			p.tok = p.dqToken(r)
		case r == ']' && p.zshSubDepth == 0:
			p.rune()
			p.tok = rightBrack
		default:
			p.advanceLitZshSubscript(r)
		}
	case arithmTextQuote:
		switch {
		case p.arithmText.ends(r):
			p.tok = illegalTok
		case r == '`', r == '$', r == '"' && !p.arithmText.sglQuoted:
			p.tok = p.dqToken(r)
		default:
			p.advanceLitArithmText(r)
		}
	case hdocBody, hdocBodyTabs:
		if p.hdocStops[len(p.hdocStops)-1] == nil { // just closed
			p.tok = _Newl
			break
		}
		start := p.hdocStart
		p.hdocStart = false
		if start && r == '$' && p.gotHdocStop(p.hdocStops[len(p.hdocStops)-1]) {
			p.hdocClosePos = p.pos
			p.tok = _Newl
			break
		}
		switch r {
		case '`', '$':
			p.tok = p.dqToken(r)
		default:
			p.advanceLitHdoc(r, start)
		}
	case paramExpDblQuoted:
		switch r {
		case '}':
			if p.paramSgl {
				p.advanceLitOther(r)
			} else {
				p.tok = p.paramToken(r)
			}
		case '"':
			if p.loneQuote() {
				p.advanceLitOther(r)
				break
			}
			fallthrough
		case '`', '$':
			p.tok = p.regToken(r)
		default:
			p.advanceLitOther(r)
		}
	case paramExpRepl:
		if r == '/' && !p.slashPattern() {
			p.rune()
			p.tok = slash
			break
		}
		fallthrough
	case paramExpExp:
		switch r {
		case '}':
			p.tok = p.paramToken(r)
		case '`', '"', '$', '\'':
			p.tok = p.regToken(r)
		default:
			p.advanceLitOther(r)
		}
	}
	if p.err != nil {
		p.tok = _EOF
	}
}

func (p *Parser) next() {
	p.lineCom = Pos{}
	if p.zshSplit {
		p.zshSplit, p.zshKeptRbrace = false, Pos{}
	}
	if p.zshRbrace.IsValid() {
		p.tok, p.val, p.pos = _LitWord, "}", p.zshRbrace
		p.spaced, p.eqlOffs, p.zshSplit = true, -1, true
		p.zshRbrace = Pos{}
		return
	}
	if p.r == runeEOF {
		p.tok = _EOF
		return
	}
	p.spaced = false
	if p.quote&allKeepSpaces != 0 {
		p.nextKeepSpaces()
		return
	}
	r := p.r
	for r == escNewl {
		r = p.rune()
	}
skipSpace:
	for {
		switch r {
		case runeEOF:
			p.tok = _EOF
			return
		case escNewl:
			r = p.rune()
		case ' ', '\t', '\r':
			p.spaced = true
			r = p.rune()
		case '\n':
			if p.tok == _Newl {
				// merge consecutive newline tokens
				r = p.rune()
				continue
			}
			p.spaced = true
			p.tok = _Newl
			if p.quote != hdocWord && len(p.heredocs) > p.buriedHdocs {
				p.doHeredocs()
			}
			return
		default:
			break skipSpace
		}
	}
	if p.lang.in(LangZsh) && p.zshWordStart() {
		p.zshBraceDepth = 0 // unmatched braces start over in a new word
	}
	if p.stopAt != "" && (p.spaced || p.tok == illegalTok || p.stopToken()) {
		if w := uint(p.w); p.bsp >= w && strings.HasPrefix(p.bs[p.bsp-w:], p.stopAt) {
			p.r = runeEOF
			p.w = 1
			p.tok = _EOF
			return
		}
	}
	p.pos = p.nextPos()
	switch {
	case p.quote&allRegTokens != 0:
		switch r {
		case ';', '"', '\'', '(', ')', '$', '|', '&', '>', '<', '`':
			if r == '<' && p.lang.in(LangZsh) && p.zshNumRange() {
				p.advanceLitNone(r)
				return
			}
			p.tok = p.regToken(r)
		case '#':
			// If we're parsing $foo#bar, ${foo}#bar, 'foo'#bar, or "foo"#bar,
			// #bar is a continuation of the same word, not a comment.
			if !p.spaced && p.wordCont {
				p.advanceLitNone(r)
				return
			}
			r = p.rune()
			p.newLit(r)
		runeLoop:
			for {
				switch r {
				case '\n', runeEOF:
					break runeLoop
				case escNewl:
					// A backslash has no meaning in a comment, so treat the
					// escaped newline as a backslash and a plain newline.
					p.litAppend("\\\n")
					p.r, p.w = '\n', 1
					break runeLoop
				case '`':
					if p.backquoteEnd() {
						break runeLoop
					}
				}
				p.skipPlain(plainComment)
				r = p.rune()
			}
			if p.keepComments {
				*p.curComs = append(*p.curComs, Comment{
					Hash: p.pos,
					Text: p.endLit(),
				})
			} else {
				p.inLit, p.litCopy = false, false
			}
			hash, trailing := p.pos, p.tok != _Newl
			p.next()
			if trailing {
				p.lineCom = hash
			}
		case '[':
			// `[` only starts an `[idx]=val` element when it begins a new word;
			// otherwise it continues a glob like `foo[0-9]`.
			if p.quote == arrayElems && (p.spaced || p.tok == leftParen || p.tok == _Newl) &&
				(!p.lang.in(langBashLike) || p.elemIndex()) {
				p.rune()
				p.tok = leftBrack
			} else {
				p.advanceLitNone(r)
			}
		case '=':
			if p.peek() == '(' {
				p.rune()
				p.rune()
				p.tok = assgnParen
			} else if p.quote == arrayElems && (p.tok == rightBrack || !p.lang.in(langBashLike)) {
				p.rune()
				p.tok = assgn
			} else {
				p.advanceLitNone(r)
			}
		case '?', '*', '+', '@', '!':
			if p.extendedGlob() {
				switch r {
				case '?':
					p.tok = globQuest
				case '*':
					p.tok = globStar
				case '+':
					p.tok = globPlus
				case '@':
					p.tok = globAt
				case '!':
					p.tok = globExcl
				}
				p.rune()
				p.rune()
			} else {
				p.advanceLitNone(r)
			}
		default:
			p.advanceLitNone(r)
		}
	case p.quote == paramExpArithm && r == '#':
		// '#' is mksh's unsigned prefix, which only [ArithmExp] and [ArithmCmd]
		// can represent, so in a subscript it starts a literal instead;
		// it can be part of an associative array key, like in ${args[cmd,#]}.
		p.advanceLitOther(r)
	case p.quote == arithmExprLet && letMetaRune(r):
		// Like a blank, a shell metacharacter ends a let argument.
		p.spaced = true
		p.tok = p.regToken(r)
	case p.quote&allArithmExpr != 0 && arithmOps(r):
		p.tok = p.arithmToken(r)
	case p.quote&allParamExp != 0 && paramOps(r):
		p.tok = p.paramToken(r)
	case p.quote == testExprRegexp:
		if p.wordCont && p.spaced {
			p.quote = testExpr
			goto skipSpace
		}
		switch r {
		case ';', '"', '\'', '$', '&', '>', '<', '`':
			p.tok = p.regToken(r)
		case ')':
			if p.rxOpenParens > 0 {
				// continuation of open paren
				p.advanceLitRe(r)
			} else {
				p.tok = rightParen
				p.quote = testExpr
				p.rune() // we are tokenizing manually
			}
		default: // including '(', '|'
			p.advanceLitRe(r)
		}
	case regOps(r):
		p.tok = p.regToken(r)
	default:
		p.advanceLitOther(r)
	}
	if p.err != nil {
		p.tok = _EOF
	}
}

// elemIndex reports whether the `[` starting an array element in Bash starts an
// index like `[1]=x`. If not, as in `[0-9]*`, it's part of an ordinary word.
func (p *Parser) elemIndex() bool {
	depth := 1
	quote := 0
	for i := 0; ; i++ {
		switch b := p.peekAt(i); {
		case b < 0:
			return true // for the error
		case b == '\\' && quote != '\'':
			i++
		case b == quote:
			quote = 0
		case quote != 0:
		case b == '\'', b == '"', b == '`':
			quote = b
		case b == '[':
			depth++
		case b == ']':
			if depth--; depth == 0 {
				return p.peekAssign(i + 1)
			}
		}
	}
}

// extendedGlob determines whether we're parsing a Bash extended globbing expression.
// For example, whether `*` or `@` are followed by `(` to form `@(foo)`.
func (p *Parser) extendedGlob() bool {
	if p.lang.in(LangZsh) {
		// Zsh supports Bash extended globs via the KSH_GLOB option.
		// In Bash we would parse extended globs as [ExtGlob] nodes,
		// but trying to do that in Zsh would cause ambiguity with glob qualifiers.
		// Just like glob qualifiers, parse extended globs as literals in Zsh.
		return false
	}
	if p.funcName {
		// We don't support e.g. `function @() { ... }` at the moment, but we could.
		return false
	}
	if p.peek() == '(' {
		// NOTE: empty pattern list is a valid globbing syntax like `@()`,
		// but we'll operate on the "likelihood" that it is a function;
		// only tokenize if its a non-empty pattern list.
		// We do this after peeking for just one byte, so that the input `echo *`
		// followed by a newline does not hang an interactive shell parser until
		// another byte is input.
		_, p2 := p.peekTwo()
		return p2 != ')'
	}
	return false
}

func (p *Parser) peek() byte {
	if int(p.bsp) >= len(p.bs) && p.fill() == 0 {
		return utf8.RuneSelf
	}
	return p.bs[p.bsp]
}

func (p *Parser) peekTwo() (byte, byte) {
	p2 := p.peekAt(1)
	if int(p.bsp) >= len(p.bs) {
		return utf8.RuneSelf, utf8.RuneSelf
	}
	if p2 < 0 {
		return p.bs[p.bsp], utf8.RuneSelf
	}
	return p.bs[p.bsp], byte(p2)
}

// opRune is like [Parser.rune] within an operator, which escaped newlines
// may be in the middle of.
func (p *Parser) opRune() rune {
	r := p.rune()
	for r == escNewl {
		r = p.rune()
	}
	return r
}

func (p *Parser) regToken(r rune) token {
	switch r {
	case '\'':
		p.rune()
		return sglQuote
	case '"':
		p.rune()
		return dblQuote
	case '`':
		// Don't call p.rune, as we need to work out p.openBquotes to
		// properly handle backslashes in the lexer.
		return bckQuote
	case '&':
		switch p.opRune() {
		case '&':
			p.rune()
			return andAnd
		case '>':
			switch p.opRune() {
			case '|':
				p.rune()
				return rdrAllClob
			case '!':
				if p.lang.in(LangZsh) {
					p.rune()
					return rdrAllClob
				}
			case '>':
				switch p.opRune() {
				case '|':
					p.rune()
					return appAllClob
				case '!':
					if p.lang.in(LangZsh) {
						p.rune()
						return appAllClob
					}
				}
				return appAll
			}
			return rdrAll
		case '|':
			if p.lang.in(LangZsh) {
				p.rune()
				return andPipe
			}
		case '!':
			if p.lang.in(LangZsh) {
				p.rune()
				return andBang
			}
		}
		return and
	case '|':
		switch p.opRune() {
		case '|':
			p.rune()
			return orOr
		case '&':
			if !p.lang.in(langBashLike | LangMirBSDKorn | LangZsh) {
				break
			}
			p.rune()
			return orAnd
		}
		return or
	case '$':
		switch p.opRune() {
		case '\'':
			if !p.lang.in(langBashLike | LangMirBSDKorn | LangZsh) {
				break
			}
			p.rune()
			return dollSglQuote
		case '"':
			if !p.lang.in(langBashLike | LangMirBSDKorn) {
				break
			}
			p.rune()
			return dollDblQuote
		case '{':
			p.rune()
			return dollBrace
		case '[':
			if !p.lang.in(langBashLike) {
				// latter to not tokenise ${$[@]} as $[
				break
			}
			p.rune()
			return dollBrack
		case '(':
			if p.opRune() == '(' {
				p.rune()
				return dollDblParen
			}
			return dollParen
		}
		return dollar
	case '(':
		if p.opRune() == '(' && p.lang.in(langBashLike|LangMirBSDKorn|LangZsh) && p.quote != testExpr {
			p.rune()
			return dblLeftParen
		}
		return leftParen
	case ')':
		p.rune()
		return rightParen
	case ';':
		switch p.opRune() {
		case ';':
			if p.opRune() == '&' && p.lang.in(langBashLike) {
				p.rune()
				return dblSemiAnd
			}
			return dblSemicolon
		case '&':
			if !p.lang.in(langBashLike | LangMirBSDKorn | LangZsh) {
				break
			}
			p.rune()
			return semiAnd
		case '|':
			if !p.lang.in(LangMirBSDKorn | LangZsh) {
				break
			}
			p.rune()
			return semiOr
		}
		return semicolon
	case '<':
		switch p.opRune() {
		case '<':
			switch p.opRune() {
			case '-':
				p.rune()
				return dashHdoc
			case '<':
				p.rune()
				return wordHdoc
			}
			return hdoc
		case '>':
			p.rune()
			return rdrInOut
		case '&':
			p.rune()
			return dplIn
		case '(':
			if !p.lang.in(langBashLike | LangZsh) {
				break
			}
			p.rune()
			return cmdIn
		}
		return rdrIn
	case '>':
		switch p.opRune() {
		case '>':
			switch p.opRune() {
			case '|':
				p.rune()
				return appClob
			case '!':
				if p.lang.in(LangZsh) {
					p.rune()
					return appClob
				}
			case '&':
				if !p.lang.in(LangZsh) {
					break
				}
				switch p.opRune() {
				case '|':
					p.rune()
					return appAllClob // >>&| is an alias for &>>|
				case '!':
					p.rune()
					return appAllClob // >>&! is an alias for &>>|
				}
				return appAll // >>& is an alias for &>>
			}
			return appOut
		case '&':
			r = p.opRune()
			if p.lang.in(LangZsh) {
				switch r {
				case '|':
					p.rune()
					return rdrAllClob // >&| is an alias for &>|
				case '!':
					p.rune()
					return rdrAllClob // >&! is an alias for &>|
				}
			}
			return dplOut
		case '|':
			p.rune()
			return rdrClob
		case '!':
			if p.lang.in(LangZsh) {
				p.rune()
				return rdrClob
			}
		case '(':
			if !p.lang.in(langBashLike | LangZsh) {
				break
			}
			p.rune()
			return cmdOut
		}
		return rdrOut
	}
	panic("unreachable")
}

// slashPattern reports whether p.r is a slash which starts the pattern in
// ${x////-}, as Bash takes the character after the operator as is.
func (p *Parser) slashPattern() bool {
	return p.tok == dblSlash && p.lang.in(langBashLike)
}

func (p *Parser) dqToken(r rune) token {
	switch r {
	case '"':
		p.rune()
		return dblQuote
	case '`':
		// Don't call p.rune, as we need to work out p.openBquotes to
		// properly handle backslashes in the lexer.
		return bckQuote
	case '$':
		switch p.opRune() {
		case '{':
			p.rune()
			return dollBrace
		case '[':
			if !p.lang.in(langBashLike) {
				break
			}
			p.rune()
			return dollBrack
		case '(':
			if p.opRune() == '(' {
				p.rune()
				return dollDblParen
			}
			return dollParen
		}
		return dollar
	}
	panic("unreachable")
}

func (p *Parser) paramToken(r rune) token {
	switch r {
	case '}':
		p.rune()
		return rightBrace
	case ':':
		switch p.rune() {
		case '+':
			p.rune()
			return colPlus
		case '-':
			p.rune()
			return colMinus
		case '?':
			p.rune()
			return colQuest
		case '=':
			p.rune()
			return colAssgn
		case '#':
			p.rune()
			return colHash
		case '|':
			p.rune()
			return colPipe
		case '*':
			p.rune()
			return colStar
		}
		return colon
	case '+':
		p.rune()
		return plus
	case '-':
		p.rune()
		return minus
	case '?':
		p.rune()
		return quest
	case '=':
		p.rune()
		return assgn
	case '%':
		if p.rune() == '%' {
			p.rune()
			return dblPerc
		}
		return perc
	case '#':
		if p.rune() == '#' {
			p.rune()
			return dblHash
		}
		return hash
	case '!':
		p.rune()
		return exclMark
	case ']':
		p.rune()
		return rightBrack
	case '/':
		if p.rune() == '/' {
			p.rune()
			return dblSlash
		}
		return slash
	case '^':
		if p.rune() == '^' {
			p.rune()
			return dblCaret
		}
		return caret
	case ',':
		if p.rune() == ',' {
			p.rune()
			return dblComma
		}
		return comma
	case '@':
		p.rune()
		return at
	case '*':
		p.rune()
		return star

	// This func gets called by the parser in [runeByRune] mode;
	// we need to handle EOF and unexpected runes.
	case runeEOF:
		return _EOF
	default:
		return illegalTok
	}
}

func (p *Parser) arithmToken(r rune) token {
	switch r {
	case '!':
		if p.rune() == '=' {
			p.rune()
			return nequal
		}
		return exclMark
	case '=':
		if p.rune() == '=' {
			p.rune()
			return equal
		}
		return assgn
	case '~':
		p.rune()
		return tilde
	case '(':
		p.rune()
		return leftParen
	case ')':
		p.rune()
		return rightParen
	case '&':
		switch p.rune() {
		case '&':
			if p.rune() == '=' && p.lang.in(LangZsh) {
				p.rune()
				return andBoolAssgn
			}
			return andAnd
		case '=':
			p.rune()
			return andAssgn
		}
		return and
	case '|':
		switch p.rune() {
		case '|':
			if p.rune() == '=' && p.lang.in(LangZsh) {
				p.rune()
				return orBoolAssgn
			}
			return orOr
		case '=':
			p.rune()
			return orAssgn
		}
		return or
	case '<':
		switch p.rune() {
		case '<':
			if p.rune() == '=' {
				p.rune()
				return shlAssgn
			}
			return hdoc
		case '=':
			p.rune()
			return lequal
		}
		return rdrIn
	case '>':
		switch p.rune() {
		case '>':
			if p.rune() == '=' {
				p.rune()
				return shrAssgn
			}
			return appOut
		case '=':
			p.rune()
			return gequal
		}
		return rdrOut
	case '+':
		switch p.rune() {
		case '+':
			p.rune()
			return addAdd
		case '=':
			p.rune()
			return addAssgn
		}
		return plus
	case '-':
		switch p.rune() {
		case '-':
			p.rune()
			return subSub
		case '=':
			p.rune()
			return subAssgn
		}
		return minus
	case '%':
		if p.rune() == '=' {
			p.rune()
			return remAssgn
		}
		return perc
	case '*':
		switch p.rune() {
		case '*':
			if p.rune() == '=' && p.lang.in(LangZsh) {
				p.rune()
				return powAssgn
			}
			return power
		case '=':
			p.rune()
			return mulAssgn
		}
		return star
	case '/':
		if p.rune() == '=' {
			p.rune()
			return quoAssgn
		}
		return slash
	case '^':
		switch p.rune() {
		case '^':
			if p.rune() == '=' && p.lang.in(LangZsh) {
				p.rune()
				return xorBoolAssgn
			}
			return dblCaret
		case '=':
			p.rune()
			return xorAssgn
		}
		return caret
	case '[':
		p.rune()
		return leftBrack
	case ']':
		p.rune()
		return rightBrack
	case ',':
		p.rune()
		return comma
	case '?':
		p.rune()
		return quest
	case ':':
		p.rune()
		return colon
	case '#':
		p.rune()
		return hash
	case '.':
		p.rune()
		return period
	}
	panic("unreachable")
}

// newLit starts a literal with r, which must be [Parser.r].
func (p *Parser) newLit(r rune) {
	p.inLit, p.litCopy = true, false
	switch r {
	case runeEOF:
		p.litStart = uint(len(p.bs))
	case escNewl:
		p.litStart = p.bsp // the escaped newline isn't part of the literal
	default:
		p.litStart = p.bsp - uint(p.w)
	}
}

// litCut leaves the last n bytes read out of the literal being lexed, if any,
// which can then no longer be a substring of the input.
func (p *Parser) litCut(n uint) {
	if p.inLit && !p.litCopy {
		p.litBs = append(p.litBs[:0], p.bs[p.litStart:p.bsp-n]...)
		p.litCopy = true
	}
}

// litAppend adds s to the literal being lexed instead of the last rune.
// That is an escaped newline, which is not in the literal yet.
func (p *Parser) litAppend(s string) {
	if !p.litCopy {
		p.litBs, p.litCopy = p.litBs[:0], true // starts with the escaped newline
	}
	p.litBs = append(p.litBs, s...)
}

// litLen returns the length of the literal being lexed, including [Parser.r].
func (p *Parser) litLen() int {
	if p.litCopy {
		return len(p.litBs)
	}
	return int(min(p.bsp, uint(len(p.bs))) - p.litStart)
}

// litSoFar returns the literal being lexed before [Parser.r],
// which must be a single byte in the input.
func (p *Parser) litSoFar() string {
	if p.litCopy {
		return string(p.litBs[:len(p.litBs)-1])
	}
	return p.bs[p.litStart : p.bsp-1]
}

func (p *Parser) endLit() (s string) {
	end := p.litLen()
	if p.r != runeEOF && p.r != escNewl {
		end -= p.w
	}
	if p.litCopy {
		s = string(p.litBs[:end])
	} else if end > 0 {
		s = p.bs[p.litStart : p.litStart+uint(end)]
	}
	p.inLit, p.litCopy = false, false
	return s
}

func (p *Parser) isLitRedir() bool {
	lit := p.litSoFar()
	if lit[0] == '{' && lit[len(lit)-1] == '}' {
		name := lit[1 : len(lit)-1]
		// Bash also allows an array element such as {name[idx]}.
		if p.lang.in(langBashLike) && len(name) > 0 && name[len(name)-1] == ']' {
			if i := strings.IndexByte(name, '['); i > 0 && i < len(name)-2 {
				name = name[:i]
			}
		}
		return ValidName(name)
	}
	return numberLiteral(lit)
}

func singleRuneParam[T rune | byte](r T) bool {
	switch r {
	case '@', '*', '#', '$', '?', '!', '-':
		return true
	}
	return asciiDigit(r)
}

func paramNameRune[T rune | byte](r T) bool {
	return asciiLetter(r) || asciiDigit(r) || r == '_'
}

// paramNameStartRune reports whether a parameter name can begin with r,
// be it a single-rune name like $@ or a regular name like $foo.
func paramNameStartRune[T rune | byte](r T) bool {
	return singleRuneParam(r) || paramNameRune(r)
}

// loneQuote reports whether p.r is a double quote without another one before
// the end of the single quotes it's in, within [paramExpDblQuoted].
// Bash drops it, so that "${x:-'"'}" results in two single quotes.
func (p *Parser) loneQuote() bool {
	if p.quote != paramExpDblQuoted || !p.paramSgl {
		return false
	}
	for i := 0; ; i++ {
		switch p.peekAt(i) {
		case '\'':
			return true
		case '"', -1:
			return false
		}
	}
}

func (p *Parser) advanceLitOther(r rune) {
	tok := _LitWord
	rbraceEnd, rbrace := -1, Pos{} // an unmatched `}` in a let argument
loop:
	for p.newLit(r); r != runeEOF; r = p.rune() {
		switch r {
		case '\\': // escaped byte follows
			if p.quote == paramExpDblQuoted && p.paramSgl && p.peek() == '\'' {
				break
			}
			p.rune()
		case '\'':
			if p.quote == paramExpDblQuoted {
				p.paramSgl = !p.paramSgl
				break
			}
			tok = _Lit
			break loop
		case '"', '`', '$':
			if r == '"' && p.loneQuote() {
				if p.litCopy {
					p.litBs = p.litBs[:len(p.litBs)-1]
				}
				p.litCut(1)
				break
			}
			tok = _Lit
			break loop
		case '}':
			if p.quote&allParamExp != 0 && !(p.quote == paramExpDblQuoted && p.paramSgl) {
				break loop
			}
			if p.quote == arithmExprLet {
				rbraceEnd, rbrace = p.litLen(), p.nextPos()
			}
		case '/':
			if p.quote != paramExpExp && p.quote != paramExpDblQuoted &&
				!(p.litLen() == 1 && p.slashPattern()) {
				break loop
			}
		case ':', '=', '%', '^', ',', '?', '!', '~', '*':
			if p.quote&allArithmExpr != 0 {
				break loop
			}
		case '.':
			if !p.lang.in(LangZsh) && p.quote&allArithmExpr != 0 {
				break loop
			}
		case '[', ']':
			if p.lang.in(langBashLike|LangMirBSDKorn|LangZsh) && p.quote&allArithmExpr != 0 {
				break loop
			}
			fallthrough
		case '+', '-', ' ', '\t', ';', '&', '>', '<', '|', '(', ')', '\n', '\r':
			if p.quote&allKeepSpaces == 0 {
				break loop
			}
		}
		p.skipPlain(plainOther)
	}
	val := p.endLit()
	// let arguments are words too, as in `{ let x=1}`.
	if rbraceEnd == len(val) && p.lang.in(LangZsh) && p.zshWordEnd(p.r) {
		val = p.zshSplitRbrace(val, rbrace, -1)
	}
	p.tok, p.val = tok, val
}

// zshNumRange peeks at the bytes after '<' to check for a zsh numeric
// range glob pattern like <->, <5->, <-10>, or <5-10>.
func (p *Parser) zshNumRange() bool {
	i := 0
	for i < bufSize && asciiDigit(rune(p.peekAt(i))) {
		i++
	}
	if p.peekAt(i) != '-' {
		return false
	}
	i++
	for i < bufSize && asciiDigit(rune(p.peekAt(i))) {
		i++
	}
	return p.peekAt(i) == '>'
}

// zshBraces reports whether we are lexing unquoted zsh words,
// where braces are tracked via [Parser.zshBraceDepth].
// Like zsh, this covers all words besides array elements,
// where shfmt keeps a trailing '}' rather than reject it.
func (p *Parser) zshBraces() bool {
	return p.lang.in(LangZsh) && p.quote&(allRegTokens&^(subCmdBraces|arrayElems)) != 0
}

// zshWordEnd reports whether r, which follows a `}`, ends an unquoted zsh word.
func (p *Parser) zshWordEnd(r rune) bool {
	switch r {
	case ' ', '\t', '\r', '\n', ';', '&', '|', ')', '<', '>', runeEOF:
		return true
	case '`':
		return p.quote == subCmdBckquo
	}
	return false
}

// zshSplitRbrace splits an unmatched '}' at rbrace off the end of the zsh word val,
// so that it can close a block, as in `{ foo bar}`. prevEnd is the end of
// the unmatched '}' before it in val, or -1 if there is none.
func (p *Parser) zshSplitRbrace(val string, rbrace Pos, prevEnd int) string {
	if len(val) == 1 {
		p.zshSplit = !p.zshWordStart() // even when following `$foo` or `"foo"`
		p.spaced = true
		return val
	}
	// A lone `}` before it, as in `}}`, is not kept in a word.
	if prevEnd == len(val)-1 && (prevEnd > 1 || !p.zshWordStart()) {
		p.zshKeptRbrace = posAddCol(p.pos, prevEnd-1)
	}
	p.zshRbrace = rbrace
	return val[:len(val)-1]
}

// zshWordStart reports whether the token being lexed begins a zsh word,
// which is not the case after a glob qualifier like `{a(N)}`.
func (p *Parser) zshWordStart() bool {
	switch p.tok {
	case illegalTok, _Newl, semicolon, and, or, andAnd, orOr, orAnd, andPipe, andBang,
		dblSemicolon, semiAnd, dblSemiAnd, semiOr:
		return true
	}
	return p.spaced || p.peekRedir()
}

func (p *Parser) advanceLitNone(r rune) {
	p.eqlOffs = -1
	tok := _LitWord
	// The end of the last two unmatched `}` in the word, and the last one's position.
	rbraceEnd, prevEnd, rbrace := -1, -1, Pos{}
	sawBrack := false
loop:
	for p.newLit(r); r != runeEOF; r = p.rune() {
		switch r {
		case ' ', '\t', '\n', '\r', '&', '|', ';', ')':
			break loop
		case '(':
			break loop
		case '\\': // escaped byte follows
			p.rune()
		case '>', '<':
			if r == '<' && p.lang.in(LangZsh) && p.zshNumRange() {
				// Zsh numeric range glob like <-> or <1-100>; consume until '>'.
				for {
					if r = p.rune(); r == '>' || r == runeEOF {
						break
					}
				}
				continue
			}
			if p.peek() == '(' {
				tok = _Lit
			} else if p.isLitRedir() {
				tok = _LitRedir
			}
			break loop
		case '`':
			if p.quote != subCmdBckquo {
				tok = _Lit
			}
			break loop
		case '"', '\'', '$':
			tok = _Lit
			break loop
		case '?', '*', '+', '@', '!':
			if p.extendedGlob() {
				tok = _Lit
				break loop
			}
		case '=':
			if p.eqlOffs < 0 {
				p.eqlOffs = p.litLen() - 1
			}
		case '}':
			if p.quote == subCmdBraces && p.litLen() == 1 {
				// A word-initial `}` closes the substitution even if
				// more characters follow, as in `${ foo;}bar`.
				p.rune()
				break loop
			}
			switch {
			case !p.zshBraces():
			case p.zshBraceDepth > 0:
				p.zshBraceDepth--
			default:
				prevEnd, rbraceEnd, rbrace = rbraceEnd, p.litLen(), p.nextPos()
			}
		case '{':
			if p.zshBraces() {
				p.zshBraceDepth++
			}
		case '[':
			// Split `a[` off so that the parser can read an assignment index
			// as arithmetic, unless the word cannot be an assignment.
			// Words like `{a[i]}` are kept whole to prefix a redirect operator.
			// Only the first '[' can follow a name.
			if !sawBrack && p.lang.in(langBashLike|LangMirBSDKorn|LangZsh) &&
				ValidName(p.litSoFar()) &&
				(p.nakedIndex || p.indexAssign()) {
				tok = _Lit
				break loop
			}
			sawBrack = true
		}
		p.skipPlain(plainNone)
	}
	val := p.endLit()
	// The word ends here, unless a glob qualifier like `a}(N)` follows.
	if tok == _LitWord && rbraceEnd == len(val) && p.r != '(' {
		val = p.zshSplitRbrace(val, rbrace, prevEnd)
	}
	p.tok, p.val = tok, val
}

// indexAssign peeks past the '[' just read to report whether the index is
// followed by '=' or "+=". When unsure, such as with an index which is not
// a plain literal, it reports true.
func (p *Parser) indexAssign() bool {
	i := 0
	for b := p.peekAt(i); b != ']'; b = p.peekAt(i) {
		switch b {
		case -1, ' ', '\t', '\r', '\n', '\\', '[', '{', '}':
			return true
		}
		if regOps(rune(b)) {
			return true
		}
		i++
	}
	return p.peekAssign(i + 1)
}

// peekAssign reports whether '=' or "+=" is i bytes after [Parser.r],
// skipping line continuations like bash.
func (p *Parser) peekAssign(i int) bool {
	next := func() int {
		for p.peekAt(i) == '\\' {
			n := i + 1
			if p.peekAt(n) == '\r' {
				n++
			}
			if p.peekAt(n) != '\n' {
				return '\\'
			}
			i = n + 1
		}
		i++
		return p.peekAt(i - 1)
	}
	b := next()
	if b == '+' {
		b = next()
	}
	return b == '='
}

func (p *Parser) advanceLitDquote(r rune) {
	tok := _LitWord
loop:
	for p.newLit(r); r != runeEOF; r = p.rune() {
		switch r {
		case '"':
			break loop
		case '\\': // escaped byte follows
			p.rune()
		case escNewl, '`', '$':
			tok = _Lit
			break loop
		}
		p.skipPlain(plainDquote)
	}
	p.tok, p.val = tok, p.endLit()
}

// advanceLitZshSubscript lexes a literal in a zsh subscript, which ends at
// the ']' matching the opening bracket. Quotes are literal, while a backslash
// escapes the next byte, which is how zsh allows a literal bracket in a key.
func (p *Parser) advanceLitZshSubscript(r rune) {
	tok := _LitWord
loop:
	for p.newLit(r); r != runeEOF; r = p.rune() {
		switch r {
		case '\\': // escaped byte follows
			p.rune()
		case '[':
			p.zshSubDepth++
		case ']':
			if p.zshSubDepth == 0 {
				break loop
			}
			p.zshSubDepth--
		case escNewl, '`', '$':
			tok = _Lit
			break loop
		}
	}
	p.tok, p.val = tok, p.endLit()
}

// advanceLitHdoc reads literal text in the body of a heredoc.
// lineStart is false in the middle of a line, such as after an expansion.
func (p *Parser) advanceLitHdoc(r rune, lineStart bool) {
	// Unlike the rest of nextKeepSpaces quote states,
	// we handle escaped newlines here.
	continued := false
	for r == escNewl {
		r = p.rune()
		continued = true
	}
	p.pos = p.nextPos()

	p.tok = _Lit
	p.newLit(r)
	for p.quote == hdocBodyTabs && r == '\t' && (lineStart || continued) {
		r = p.rune()
	}
	lStart := -1 // of the line in the literal, if it may end the heredoc
	if lineStart && !continued {
		lStart = p.litLen() - p.w
	}
	atLineStart := true
	var lPos Pos
	stop := p.hdocStops[len(p.hdocStops)-1]
	for ; ; r = p.rune() {
		if atLineStart {
			lPos = p.nextPos() // the first rune in the line
			atLineStart = false
			if lStart >= 0 && p.gotHdocStop(stop) {
				p.hdocClosePos = lPos
				p.val = p.endLit()[:lStart]
				if p.val == "" {
					p.tok = _Newl
				}
				return
			}
		}
		switch r {
		case escNewl, '$':
			p.val = p.endLit()
			return
		case '\\': // escaped byte follows
			p.rune()
		case '`':
			if !p.backquoteEnd() {
				p.val = p.endLit()
				return
			}
			fallthrough
		case '\n', runeEOF:
			// Compare the current line with the stop word.
			if lStart >= 0 && p.litLineIs(lStart, stop) {
				p.tok = _LitWord
				p.val = p.endLit()[:lStart]
				if p.val == "" {
					p.tok = _Newl
				}
				p.hdocClosePos = lPos
				p.hdocStops[len(p.hdocStops)-1] = nil
				return
			}
			if r != '\n' {
				// Like other shells, end an unclosed heredoc
				// at EOF or at a closing backquote.
				if p.val = p.endLit(); p.val == "" {
					p.next()
				}
				return
			}
			for p.quote == hdocBodyTabs && p.peek() == '\t' {
				p.rune()
			}
			lStart = p.litLen()
			atLineStart = true
			continue
		}
		p.skipPlain(plainHdoc)
	}
}

// litLineIs reports whether the last line of the literal being lexed,
// which starts at an offset and is followed by [Parser.r], is the given one.
func (p *Parser) litLineIs(start int, line []byte) bool {
	end := p.litLen()
	if p.r != runeEOF && end > start {
		end-- // the newline or backquote after it
	}
	if end-start != len(line) {
		return false
	}
	if p.litCopy {
		return string(p.litBs[start:end]) == string(line)
	}
	return p.bs[p.litStart+uint(start):p.litStart+uint(end)] == string(line)
}

// gotHdocStop consumes the closing word of a heredoc at the start of a line
// where comparing it to the whole line won't do. That's if the parenthesis
// ending a command substitution follows, as in "$(cat <<EOF", "foo", "EOF)",
// which Bash warns about, or if the word looks like an expansion, as in <<A$x.
func (p *Parser) gotHdocStop(stop []byte) bool {
	expansion := bytes.IndexByte(stop, '$') >= 0
	if len(stop) == 0 || p.r != rune(stop[0]) || p.comSubs == 0 && !expansion || !p.lang.in(langBashLike) {
		return false
	}
	for i, b := range stop[1:] {
		if p.peekAt(i) != int(b) {
			return false
		}
	}
	i := len(stop) - 1
	if next := p.peekAt(i); !expansion || next != '\n' && next >= 0 {
		for p.comSubs > 0 && (p.peekAt(i) == ' ' || p.peekAt(i) == '\t') {
			i++
		}
		if p.comSubs == 0 || p.peekAt(i) != ')' {
			return false
		}
	}
	for range stop {
		p.rune()
	}
	p.hdocStops[len(p.hdocStops)-1] = nil
	return true
}

func (p *Parser) quotedHdocWord() *Word {
	r := p.r
	p.newLit(r)
	pos := p.nextPos()
	stop := p.hdocStops[len(p.hdocStops)-1]
	for ; r != runeEOF; r = p.rune() {
		for p.quote == hdocBodyTabs && r == '\t' {
			r = p.rune()
		}
		lStart := p.litLen() - p.w
		lPos := p.nextPos()
		if p.gotHdocStop(stop) {
			p.hdocClosePos = lPos
			val := p.endLit()[:lStart]
			if val == "" {
				return nil
			}
			return p.wordOne(p.lit(pos, val))
		}
	runeLoop:
		for {
			switch r {
			case runeEOF, '\n':
				break runeLoop
			case '`':
				if p.backquoteEnd() {
					break runeLoop
				}
			case escNewl:
				if p.bquoteNewl {
					break
				}
				p.litAppend("\\\n")
				p.escNewlEnd = -1 // part of the literal, not removed
				break runeLoop
			}
			p.skipPlain(plainHdoc)
			r = p.rune()
		}
		if lStart < 0 {
			continue
		}
		// Compare the current line with the stop word.
		if p.litLineIs(lStart, stop) {
			p.hdocClosePos = lPos
			p.hdocStops[len(p.hdocStops)-1] = nil
			val := p.endLit()[:lStart]
			if val == "" {
				return nil
			}
			return p.wordOne(p.lit(pos, val))
		}
		if r == '`' {
			break // closing backquote
		}
	}
	// Like other shells, end an unclosed heredoc
	// at EOF or at a closing backquote.
	if val := p.endLit(); val != "" {
		return p.wordOne(p.lit(pos, val))
	}
	return nil
}

func (p *Parser) advanceLitRe(r rune) {
	for p.newLit(r); ; r = p.rune() {
		switch r {
		case '\\':
			p.rune()
		case '(':
			p.rxOpenParens++
		case ')':
			if p.rxOpenParens--; p.rxOpenParens < 0 {
				p.tok, p.val = _LitWord, p.endLit()
				p.quote = testExpr
				return
			}
		case ' ', '\t', '\r', '\n', ';', '&', '>', '<':
			if p.rxOpenParens <= 0 {
				p.tok, p.val = _LitWord, p.endLit()
				p.quote = testExpr
				return
			}
		case '"', '\'', '$', '`':
			p.tok, p.val = _Lit, p.endLit()
			return
		case runeEOF:
			p.tok, p.val = _LitWord, p.endLit()
			p.quote = noState
			return
		}
	}
}

func testUnaryOp(val string) UnTestOperator {
	switch val {
	case "!":
		return TsNot
	case "-e", "-a":
		return TsExists
	case "-f":
		return TsRegFile
	case "-d":
		return TsDirect
	case "-c":
		return TsCharSp
	case "-b":
		return TsBlckSp
	case "-p":
		return TsNmPipe
	case "-S":
		return TsSocket
	case "-L", "-h":
		return TsSmbLink
	case "-k":
		return TsSticky
	case "-g":
		return TsGIDSet
	case "-u":
		return TsUIDSet
	case "-G":
		return TsGrpOwn
	case "-O":
		return TsUsrOwn
	case "-N":
		return TsModif
	case "-r":
		return TsRead
	case "-w":
		return TsWrite
	case "-x":
		return TsExec
	case "-s":
		return TsNoEmpty
	case "-t":
		return TsFdTerm
	case "-z":
		return TsEmpStr
	case "-n":
		return TsNempStr
	case "-o":
		return TsOptSet
	case "-v":
		return TsVarSet
	case "-R":
		return TsRefVar
	default:
		return 0
	}
}

func testBinaryOp(val string) BinTestOperator {
	switch val {
	case "=":
		return TsMatchShort
	case "==":
		return TsMatch
	case "!=":
		return TsNoMatch
	case "=~":
		return TsReMatch
	case "-nt":
		return TsNewer
	case "-ot":
		return TsOlder
	case "-ef":
		return TsDevIno
	case "-eq":
		return TsEql
	case "-ne":
		return TsNeq
	case "-le":
		return TsLeq
	case "-ge":
		return TsGeq
	case "-lt":
		return TsLss
	case "-gt":
		return TsGtr
	default:
		return 0
	}
}
