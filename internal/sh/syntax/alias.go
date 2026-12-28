// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package syntax

import "strings"

// Aliases makes the parser expand aliases as bash does, which replaces the
// name of a command in the input with the alias's text before reading on.
// An alias can thus be any text, such as "a; b |" or "for i in 1 2;".
//
// Like bash, it leaves those within $(...), <(...) and ${ ...; } alone, as they
// depend on when that runs: what does so is to parse the commands again. This
// also goes for `...`, except for what only parses with aliases; see
// [CmdSubst.Aliased].
//
// The parser calls lookup for the unquoted words which may be an alias. To have
// an alias apply right after it's defined, run the program with [Parser.Lines].
func Aliases(lookup func(name string) (text string, ok bool)) ParserOption {
	return func(p *Parser) { p.aliasLookup = lookup }
}

// aliasText is the text of an alias in the input.
type aliasText struct {
	name  string
	end   int64 // its offset
	blank bool  // ends in a blank, so that the word after it may be an alias too
}

// insertion is text which wasn't in the input to begin with.
type insertion struct {
	offs int64
	size int
}

// expandAlias expands the current token if it's an alias, and then the first
// word of its text, and so on. It reports whether there was any alias.
func (p *Parser) expandAlias() bool {
	if p.aliasLookup == nil || p.noAliases > 0 {
		return false
	}
	expanded := false
	for p.tok == _LitWord {
		end := p.offs + int64(p.bsp) - int64(p.w) // as p.r follows the word
		if end == p.notAlias {
			break
		}
		text, ok := p.aliasLookup(p.val)
		for _, outer := range p.aliasTexts {
			// Like bash, don't expand an alias within itself, as in ls='ls -l'.
			ok = ok && (outer.name != p.val || outer.end < end)
		}
		if !ok {
			p.notAlias = end
			break
		}
		p.insertAlias(text)
		p.next()
		expanded, p.aliased = true, true
	}
	return expanded
}

// insertAlias inserts the text of the alias p.val before [Parser.r].
func (p *Parser) insertAlias(text string) {
	blank := strings.HasSuffix(text, " ") || strings.HasSuffix(text, "\t")
	if !blank && (p.r == '<' || p.r == '>') {
		text += " " // so that "echo 1" followed by ">f" doesn't become "1>f"
	}
	for range p.openBquotes {
		text = bquoteEscaper.Replace(text) // the lexer removes these again
	}
	at := min(p.bsp-uint(p.w), uint(len(p.bs)))
	if p.r == '`' {
		at -= uint(p.lastBquoteLen)
	}
	p.bs = p.bs[:at] + text + p.bs[at:]
	offs, size := p.offs+int64(at), int64(len(text))
	if p.marks > 0 {
		p.inserted = append(p.inserted, insertion{offs, len(text)})
	}
	texts := p.aliasTexts[:0]
	for _, outer := range p.aliasTexts {
		if outer.end >= offs {
			outer.end += size
		} else if !outer.blank {
			continue
		}
		texts = append(texts, outer)
	}
	p.aliasTexts = append(texts, aliasText{p.val, offs + size, blank})
	if p.aliasEnd >= offs {
		p.aliasEnd += size
	} else {
		p.aliasEnd = offs + size
	}
	p.bsp, p.r, p.w = at, 0, 0
	p.rune()
}

var bquoteEscaper = strings.NewReplacer("\\", "\\\\", "`", "\\`")

// followsAliasBlank reports whether the current token is the first one after
// the text of an alias ending in a blank.
func (p *Parser) followsAliasBlank() bool {
	follows := false
	for i := range p.aliasTexts {
		if a := &p.aliasTexts[i]; a.blank && a.end <= int64(p.pos.Offset()) {
			a.blank = false
			follows = true
		}
	}
	return follows
}

// removeInserted removes the text inserted since a [Parser.mark].
func (p *Parser) removeInserted(m *parserMark) {
	for len(p.inserted) > m.inserted {
		last := p.inserted[len(p.inserted)-1]
		p.inserted = p.inserted[:len(p.inserted)-1]
		at := int(last.offs - p.offs)
		p.bs = p.bs[:at] + p.bs[at+last.size:]
	}
	p.aliasTexts = append(p.aliasTexts[:0], m.aliasTexts...)
	p.aliasEnd, p.notAlias = m.aliasEnd, -1
}
