package expand

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/bn4t/bsh/internal/sh/internal"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// ifsChars are the characters of IFS.
type ifsChars struct {
	delims [utf8.RuneSelf / 32]uint32 // the ASCII ones
	wide   string                     // all of them, if any aren't ASCII
}

func newIFSChars(ifs string) (chars ifsChars) {
	for i := range len(ifs) {
		if c := ifs[i]; c < utf8.RuneSelf {
			chars.delims[c/32] |= 1 << (c % 32)
		} else {
			chars.wide = ifs
		}
	}
	return chars
}

// next returns the size of the text before the first IFS character in str and
// of that character, which is zero if there is none.
func (chars *ifsChars) next(str string) (text, delim int) {
	for i := 0; i < len(str); i++ {
		if c := str[i]; c < utf8.RuneSelf {
			if chars.delims[c/32]&(1<<(c%32)) != 0 {
				return i, 1
			}
		} else if chars.wide != "" {
			r, size := utf8.DecodeRuneInString(str[i:])
			if strings.Contains(chars.wide, str[i:i+size]) {
				return i, size
			}
			if r != utf8.RuneError {
				i += size - 1
			}
		}
	}
	return len(str), 0
}

// splitter collects the fields which a word expands to. Its methods which may
// end a field report false once there are too many of them.
type splitter struct {
	e      *expander
	fields [][]fieldPart
	cur    []fieldPart // the parts of the current field
	state  splitState
	// lists and elems are set once the current double quotes had a list like
	// "$@", and one with any elements.
	lists, elems bool
}

type splitState uint8

const (
	// betweenFields skips any IFS whitespace, while another delimiter ends
	// an empty field.
	betweenFields splitState = iota
	// inField is set once there is a field, even if it is empty but quoted.
	inField
	// afterSpace follows a field which IFS whitespace ended. If another
	// delimiter is next, it belongs to that whitespace.
	afterSpace
)

func (s *splitter) add(part fieldPart) {
	if len(s.cur) == cap(s.cur) {
		// The fields share memory, as most have a single part.
		s.cur = append(make([]fieldPart, 0, max(2*len(s.cur), min(len(s.fields)+4, 512))), s.cur...)
	}
	s.cur = append(s.cur, part)
}

func (s *splitter) literal(val string) {
	if val != "" {
		s.add(fieldPart{val: val})
		s.state = inField
	}
}

func (s *splitter) quoted(part fieldPart) {
	s.add(part)
	s.state = inField
}

// end ends the current field.
func (s *splitter) end() bool {
	n := len(s.cur)
	s.fields = append(s.fields, s.cur[:n:n])
	s.cur = s.cur[n:]
	s.state = betweenFields
	s.e.fields++
	return s.e.fields <= internal.MaxExpandFields
}

// split adds the result of an unquoted expansion.
func (s *splitter) split(val string) bool {
	chars := s.e.ifsChars()
	for val != "" {
		text, delim := chars.next(val)
		s.literal(val[:text])
		if delim == 0 {
			break
		}
		space := val[text] == ' ' || val[text] == '\t' || val[text] == '\n'
		val = val[text+delim:]
		switch {
		case s.state == inField:
			if !s.end() {
				return false
			}
			if space {
				s.state = afterSpace
			}
		case space:
		case s.state == afterSpace:
			s.state = betweenFields
		default:
			if !s.end() {
				return false
			}
		}
	}
	return true
}

// splitList adds the elements of an unquoted list like $@ or ${a[*]}. They are
// separate fields, but also split like in a string where the first character
// of IFS joins them, which for one like ":" results in fields for empty ones.
func (s *splitter) splitList(elems []string) bool {
	sep := s.e.ifsSep()
	for i, elem := range elems {
		if i > 0 {
			if sep != "" {
				if !s.split(sep) {
					return false
				}
			} else if s.state == inField && !s.end() {
				return false
			}
		}
		if !s.split(elem) {
			return false
		}
	}
	return true
}

func (e *expander) wordFields(wps []syntax.WordPart) ([][]fieldPart, error) {
	s := splitter{e: e, fields: e.fieldsAlloc[:0], cur: e.fieldAlloc[:0]}
	if err := s.parts(wps, false); err != nil {
		return nil, err
	}
	if s.state == inField && !s.end() {
		return nil, errTooManyFields
	}
	return s.fields, nil
}

// parts adds the parts of a word outside of double quotes. operand is set for
// the word of an operator, as in ${x-word}, whose text is also split.
func (s *splitter) parts(wps []syntax.WordPart, operand bool) error {
	e := s.e
	for i, wp := range wps {
		switch wp := wp.(type) {
		case *syntax.Lit:
			val := wp.Value
			if !operand && strings.IndexByte(val, '\\') < 0 && strings.IndexByte(val, '~') < 0 {
				s.literal(val)
				continue
			}
			// Tilde prefixes are also expanded in arguments like dir=~/a:~/b.
			assign := false
			if first, ok := wps[0].(*syntax.Lit); ok && !operand {
				n := assignPrefix(first.Value)
				if assign = n > 0; i == 0 {
					s.literal(val[:n])
					val = val[n:]
				}
			}
			for _, part := range e.unquotedLit(nil, val, i == 0, i < len(wps)-1, assign) {
				switch {
				case part.quote != quoteNone:
					s.quoted(part)
				case operand:
					if !s.split(part.val) {
						return errTooManyFields
					}
				default:
					s.literal(part.val)
				}
			}
		case *syntax.SglQuoted:
			fp := fieldPart{quote: quoteSingle, val: wp.Value}
			if wp.Dollar {
				fp.val = e.ansiCQuoted(fp.val)
			}
			s.quoted(fp)
		case *syntax.DblQuoted:
			// A list expansion like "${a[@]}" produces one field per
			// element, and zero fields when the list is empty.
			// Within a longer string like "x${a[@]}y", the other parts
			// join the first and last elements. Like in Bash, the string
			// produces an empty field unless it holds such a list and
			// expands to nothing, so that "$@$x" produces no fields when
			// there are no parameters and x is empty.
			start, fields := len(s.cur), len(s.fields)
			lists, elems := s.lists, s.elems
			s.lists, s.elems = false, false
			if err := s.dblQuoted(wp.Parts, false); err != nil {
				return err
			}
			if s.lists && !s.elems && len(s.fields) == fields && !slices.ContainsFunc(s.cur[start:], func(part fieldPart) bool { return part.val != "" }) {
				s.cur = s.cur[:start] // the empty parts produce no field
			} else {
				s.state = inField
			}
			s.lists, s.elems = lists, elems
		case *syntax.ParamExp:
			p, err := e.resolveParam(wp)
			if err != nil {
				return err
			}
			if word, ok, err := e.operandWord(wp, &p); err != nil {
				return err
			} else if ok {
				if word != nil {
					e.depth++
					err := s.parts(word.Parts, true)
					e.depth--
					if err != nil {
						return err
					}
				}
				continue
			}
			// Unquoted "*" or "@" expansions produce one field per
			// element; joining and re-splitting them would lose
			// fields when IFS is empty.
			elems, _, err := e.elemFields(wp, p, false)
			if err != nil {
				return err
			}
			if elems != nil {
				if !s.splitList(elems) {
					return errTooManyFields
				}
				continue
			}
			val, err := e.paramExpResolved(wp, p, false)
			if err != nil {
				return err
			}
			if !s.split(val) {
				return errTooManyFields
			}
		case *syntax.CmdSubst:
			val, err := e.cmdSubst(wp)
			if err != nil {
				return err
			}
			if !s.split(val) {
				return errTooManyFields
			}
		case *syntax.ArithmExp:
			val, err := e.arithmExpansion(wp)
			if err != nil {
				return err
			}
			if !s.split(val) {
				return errTooManyFields
			}
		case *syntax.ProcSubst:
			path, err := e.procSubst(wp)
			if err != nil {
				return err
			}
			s.literal(path)
		case *syntax.ExtGlob:
			if !e.ExtGlob {
				return fmt.Errorf("extended globbing operator used without the \"extglob\" option set")
			}
			// Here, all we do is keep the extended globbing expression in
			// string form; it is used later when globbing takes place.
			val, err := e.extGlob(wp)
			if err != nil {
				return err
			}
			s.literal(val)
		default:
			panic(fmt.Sprintf("unhandled word part: %T", wp))
		}
	}
	return nil
}

// assignPrefix returns the size of the prefix of a literal like name= which
// makes a word look like an assignment, or zero if there is none.
func assignPrefix(lit string) int {
	i := strings.IndexByte(lit, '=')
	if i <= 0 || !syntax.ValidName(strings.TrimSuffix(lit[:i], "+")) {
		return 0
	}
	return i + 1
}

// dblQuoted adds the parts of a double-quoted string. A word used by an
// operator, as in "${x-word}", continues the string, and any list in it splits
// fields just the same, but it does not allow the string to produce no fields.
func (s *splitter) dblQuoted(parts []syntax.WordPart, operand bool) error {
	e := s.e
	for j, part := range parts {
		if dq, ok := part.(*syntax.DblQuoted); ok && operand {
			if err := s.dblQuoted(dq.Parts, true); err != nil {
				return err
			}
			continue
		}
		pe, ok := part.(*syntax.ParamExp)
		if !ok {
			ql := quoteDouble
			if operand {
				ql = quoteOperand
			}
			field, err := e.wordField(parts[j:j+1], ql, false)
			if err != nil {
				return err
			}
			for _, part := range field {
				part.quote = quoteDouble
				s.add(part)
			}
			continue
		}
		p, err := e.resolveParam(pe)
		if err != nil {
			return err
		}
		if word, ok, err := e.operandWord(pe, &p); err != nil {
			return err
		} else if ok {
			if word != nil {
				e.depth++
				err := s.dblQuoted(word.Parts, true)
				e.depth--
				if err != nil {
					return err
				}
			}
			continue
		}
		elems, star, err := e.elemFields(pe, p, true)
		if err != nil {
			return err
		}
		if elems != nil {
			if !star && !operand {
				s.lists = true
				s.elems = s.elems || len(elems) > 0
			}
			for k, elem := range elems {
				if k > 0 && !s.end() {
					return errTooManyFields
				}
				s.add(fieldPart{quote: quoteDouble, val: elem})
			}
			continue
		}
		val, err := e.paramExpResolved(pe, p, true)
		if err != nil {
			return err
		}
		s.add(fieldPart{quote: quoteDouble, val: val})
	}
	return nil
}

// unquotedLit appends the parts of an unquoted literal, expanding tilde
// prefixes: at its start if first is set, and after each colon with assign.
// more is set if it isn't the end of the word.
func (e *expander) unquotedLit(field []fieldPart, s string, first, more, assign bool) []fieldPart {
	if strings.IndexByte(s, '~') >= 0 {
		for tilde := first; ; {
			if tilde {
				// The home directory may be empty, so check whether the tilde was consumed.
				if prefix, rest := e.expandUser(s, more, assign); rest != s {
					// Quoted, so that patterns match the home directory literally.
					field = append(field, fieldPart{quote: quoteSingle, val: prefix})
					s = rest
				}
			}
			j := -1
			if assign {
				j = colonTilde(s)
			}
			if j < 0 {
				break
			}
			var head string
			field, head = appendUnescaped(field, s[:j])
			field = append(field, fieldPart{val: head})
			s, tilde = s[j:], true
		}
	}
	field, s = appendUnescaped(field, s)
	return append(field, fieldPart{val: s})
}
