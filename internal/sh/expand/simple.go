package expand

import (
	"slices"
	"strings"

	"github.com/bn4t/bsh/internal/sh/internal"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// The functions below are short-cuts for the words which most scripts mostly
// consist of: literals and expansions, possibly within quotes. They skip the lists of fields and parts which other words need.
// They must give the same results as [expander.wordField] and
// [expander.wordFields].

// simpleParts is the maximum number of parts of a simple word.
const simpleParts = 8

// plainWord returns the only field of a word which consists of literals that
// stand for themselves, like most which brace expansion results in.
func plainWord(word *syntax.Word) (string, bool) {
	var j joiner
	if len(word.Parts) > simpleParts {
		return "", false
	}
	for _, wp := range word.Parts {
		lit, ok := wp.(*syntax.Lit)
		if !ok || fieldChars.in(lit.Value) {
			return "", false
		}
		j.add(lit.Value)
	}
	return j.String(), true
}

// simpleParam reports whether an expansion is like $x or ${x}, without any
// operators, for a parameter which holds a single value.
func simpleParam(pe *syntax.ParamExp) bool {
	if !plainParam(pe) {
		return false
	}
	switch pe.Param.Value {
	case "", "@", "*", "LINENO":
		return false
	}
	return true
}

// plainParam reports whether an expansion only has a parameter's name.
func plainParam(pe *syntax.ParamExp) bool {
	return pe.Param != nil && pe.Index == nil && pe.Exp == nil && !pe.Excl && !pe.Length &&
		pe.Slice == nil && pe.Repl == nil && pe.Names == 0 && pe.Bad == "" && !unsupportedParam(pe)
}

// charSet is a set of bytes.
type charSet [256]bool

func newCharSet(chars string) *charSet {
	var set charSet
	for i := range len(chars) {
		set[chars[i]] = true
	}
	return &set
}

// The characters which keep a literal, or the value of a variable, from
// being used as it is.
var (
	// A backslash escapes the next character within double quotes, and a
	// tilde may be expanded outside of them.
	quotedChars = newCharSet("\\\x00")
	wordChars   = newCharSet("\\~\x00")
	// Arguments are also subject to globbing and brace expansion, and the
	// variables in them to globbing and splitting.
	fieldChars = newCharSet("\\~*?[{\x00")
	globChars  = newCharSet("*?[")
	splitChars = newCharSet(defaultIFS + "*?[")
)

// in reports whether s has any of the characters.
func (set *charSet) in(s string) bool {
	for i := range len(s) {
		if set[s[i]] {
			return true
		}
	}
	return false
}

// simplePart reports whether a part of a word is simple, where chars may not
// be in an unquoted literal. quoted is set within double quotes.
func simplePart(wp syntax.WordPart, chars *charSet, quoted bool) bool {
	switch wp := wp.(type) {
	case *syntax.Lit:
		if quoted {
			chars = quotedChars
		}
		return !chars.in(wp.Value)
	case *syntax.SglQuoted:
		return !quoted && !wp.Dollar
	case *syntax.DblQuoted:
		if quoted {
			return false
		}
		for _, part := range wp.Parts {
			if !simplePart(part, chars, true) {
				return false
			}
		}
		return true
	case *syntax.ParamExp, *syntax.CmdSubst, *syntax.ArithmExp:
		return true
	}
	return false
}

// joiner concatenates up to [simpleParts] strings.
type joiner struct {
	strs [simpleParts]string
	n    int
	size int
}

func (j *joiner) add(s string) {
	if s != "" {
		j.strs[j.n] = s
		j.n++
		j.size += len(s)
	}
}

func (j *joiner) String() string {
	switch j.n {
	case 0:
		return ""
	case 1:
		return j.strs[0]
	case 2:
		return j.strs[0] + j.strs[1]
	}
	return strings.Join(j.strs[:j.n], "")
}

// countParts returns the number of parts of a word, including within quotes.
func countParts(wps []syntax.WordPart) int {
	n := len(wps)
	for _, wp := range wps {
		if dq, ok := wp.(*syntax.DblQuoted); ok {
			n += len(dq.Parts)
		}
	}
	return n
}

// simpleValue expands a parameter expansion into a single string.
func (e *expander) simpleValue(pe *syntax.ParamExp, quoted bool) (string, error) {
	if simpleParam(pe) {
		if vr := e.Env.Get(pe.Param.Value); vr.Kind == String && vr.Set {
			return vr.Str, nil
		}
	}
	return e.paramExp(pe, quoted)
}

// simpleAdd expands a simple part of a word.
func (e *expander) simpleAdd(j *joiner, wp syntax.WordPart, quoted bool) error {
	switch wp := wp.(type) {
	case *syntax.Lit:
		j.add(wp.Value)
	case *syntax.SglQuoted:
		j.add(wp.Value)
	case *syntax.DblQuoted:
		for _, part := range wp.Parts {
			if err := e.simpleAdd(j, part, true); err != nil {
				return err
			}
		}
	case *syntax.ParamExp:
		val, err := e.simpleValue(wp, quoted)
		if err != nil {
			return err
		}
		j.add(val)
	case *syntax.CmdSubst:
		val, err := e.cmdSubst(wp)
		if err != nil {
			return err
		}
		j.add(val)
	case *syntax.ArithmExp:
		val, err := e.arithmExpansion(wp)
		if err != nil {
			return err
		}
		j.add(val)
	}
	return nil
}

// simpleWord expands a word into a single field if it is a simple one, like
// [expander.wordField] and [expander.fieldJoin]. ok is false otherwise.
func (e *expander) simpleWord(word *syntax.Word) (_ string, ok bool, _ error) {
	if len(word.Parts) == 1 {
		switch wp := word.Parts[0].(type) {
		case *syntax.Lit:
			return wp.Value, !wordChars.in(wp.Value), nil
		case *syntax.SglQuoted:
			return wp.Value, !wp.Dollar, nil
		}
	}
	if countParts(word.Parts) > simpleParts {
		return "", false, nil
	}
	for _, wp := range word.Parts {
		if !simplePart(wp, wordChars, false) {
			return "", false, nil
		}
	}
	e.depth++ // like wordField
	var j joiner
	for _, wp := range word.Parts {
		if err := e.simpleAdd(&j, wp, false); err != nil {
			e.depth--
			return "", true, err
		}
	}
	e.depth--
	if j.size > internal.MaxExpandSize {
		return "", true, errTooLarge
	}
	return j.String(), true, nil
}

// simpleFields expands a word if it is a simple one which results in no more
// than one field, or "$@", appending to fields. ok is false otherwise.
//
// As it may only find out when expanding a variable, it doesn't try longer
// words with any arithmetic, which would then be evaluated twice.
func (e *expander) simpleFields(fields []string, word *syntax.Word) (_ []string, ok bool, _ error) {
	if len(word.Parts) == 1 {
		wp := word.Parts[0]
		if dq, ok := wp.(*syntax.DblQuoted); ok && len(dq.Parts) == 1 {
			wp = dq.Parts[0]
			if pe, ok := wp.(*syntax.ParamExp); ok && pe.Param != nil && pe.Param.Value == "@" && plainParam(pe) {
				params := e.Env.Get("@")
				if params.Kind != Indexed {
					return fields, false, nil
				}
				for _, param := range params.List {
					e.size += len(param)
					e.fields++
					fields = append(fields, param)
				}
				return fields, true, nil
			}
		}
		if pe, ok := word.Parts[0].(*syntax.ParamExp); ok && simpleParam(pe) {
			vr := e.Env.Get(pe.Param.Value)
			if vr.Kind != String || !vr.Set || e.mayGlob(vr.Str) {
				return fields, false, nil
			}
			return e.splitSimple(fields, vr.Str), true, nil
		}
		if pe, ok := wp.(*syntax.ParamExp); ok && simpleList(pe) {
			return e.listFields(fields, pe, wp != word.Parts[0])
		}
		// Unless it is quoted, the number is split if IFS has any digits.
		if ae, ok := wp.(*syntax.ArithmExp); ok &&
			(wp != word.Parts[0] || e.ifs() == defaultIFS || !strings.ContainsAny(e.ifs(), "-0123456789")) {
			val, err := e.arithmExpansion(ae)
			if wp == word.Parts[0] && err == nil {
				return e.splitSimple(fields, val), true, nil // IFS may have digits
			}
			e.size += len(val)
			e.fields++
			return append(fields, val), true, err
		}
	}
	if countParts(word.Parts) > simpleParts {
		return fields, false, nil
	}
	for _, wp := range word.Parts {
		if !simplePart(wp, fieldChars, false) {
			return fields, false, nil
		}
	}
	var j joiner
	quoted := false
	for _, wp := range word.Parts {
		switch wp := wp.(type) {
		case *syntax.Lit:
			j.add(wp.Value)
		case *syntax.SglQuoted:
			quoted = true
			j.add(wp.Value)
		case *syntax.DblQuoted:
			quoted = true
			for _, part := range wp.Parts {
				switch part := part.(type) {
				case *syntax.Lit:
					j.add(part.Value)
				case *syntax.ParamExp:
					if !simpleParam(part) {
						return fields, false, nil
					}
					vr := e.Env.Get(part.Param.Value)
					if vr.Kind != String || !vr.Set {
						return fields, false, nil
					}
					j.add(vr.Str)
				default:
					return fields, false, nil
				}
			}
		case *syntax.ParamExp:
			if !simpleParam(wp) {
				return fields, false, nil
			}
			vr := e.Env.Get(wp.Param.Value)
			if vr.Kind != String || !vr.Set || !e.singleField(vr.Str) {
				return fields, false, nil
			}
			j.add(vr.Str)
		default:
			return fields, false, nil
		}
	}
	if j.n > 0 || quoted {
		e.size += j.size
		e.fields++
		fields = append(fields, j.String())
	}
	return fields, true, nil
}

// simpleList reports whether an expansion results in a list, or the only value
// of a variable like in ${x[@]}, whatever its operator results in.
func simpleList(pe *syntax.ParamExp) bool {
	return mayExpandList(pe) && !pe.Excl && !pe.Length && pe.Bad == "" && !unsupportedParam(pe) && !overridingUnset(pe)
}

// listFields expands a word which is only a list, as in "${a[@]}" or $*. If ok
// is false, it is unquoted and may have patterns, so it must be expanded again.
func (e *expander) listFields(fields []string, pe *syntax.ParamExp, quoted bool) (_ []string, ok bool, _ error) {
	if !quoted && (pe.Exp != nil || pe.Repl != nil || pe.Slice != nil || e.ifs() != defaultIFS) {
		return fields, false, nil // an operand might have side effects
	}
	p, err := e.resolveParam(pe)
	if err != nil {
		return fields, true, err
	}
	elems, _, err := e.elemFields(pe, p, quoted)
	if err != nil {
		return fields, true, err
	}
	if elems == nil {
		val, err := e.paramExpResolved(pe, p, quoted)
		if err != nil {
			return fields, true, err
		}
		elems = []string{val}
	}
	if quoted {
		for _, elem := range elems {
			e.size += len(elem)
		}
		e.fields += len(elems)
		return append(fields, elems...), true, nil
	}
	if slices.ContainsFunc(elems, e.mayGlob) {
		return fields, false, nil
	}
	fields = slices.Grow(fields, len(elems))
	for _, elem := range elems {
		if fields = e.splitDefault(fields, elem); e.fields > internal.MaxExpandFields {
			break // the caller fails
		}
	}
	return fields, true, nil
}

// splitSimple splits a value which is not a pattern, like [splitter.split].
func (e *expander) splitSimple(fields []string, val string) []string {
	if e.ifs() == defaultIFS {
		return e.splitDefault(fields, val)
	}
	chars := e.ifsChars()
	state := betweenFields
	add := func(field string) {
		fields = append(fields, field)
		e.size += len(field)
		e.fields++
	}
	for val != "" && e.fields <= internal.MaxExpandFields {
		text, delim := chars.next(val)
		if text > 0 {
			state = inField
		}
		if delim == 0 {
			add(val)
			break
		}
		space := val[text] == ' ' || val[text] == '\t' || val[text] == '\n'
		switch {
		case state == inField:
			add(val[:text])
			if state = betweenFields; space {
				state = afterSpace
			}
		case space:
		case state == afterSpace:
			state = betweenFields
		default:
			add("")
		}
		val = val[text+delim:]
	}
	return fields
}

// splitDefault splits a value which is not a pattern using the default IFS.
func (e *expander) splitDefault(fields []string, val string) []string {
	if len(val) > 256 {
		// Count the fields of a large value, rather than growing repeatedly.
		n := 1
		for i := range len(val) - 1 {
			if val[i] <= ' ' && val[i+1] > ' ' {
				n++
			}
		}
		fields = slices.Grow(fields, min(n, internal.MaxExpandFields+1))
	}
	start := -1
	for i := range len(val) {
		if c := val[i]; c != ' ' && c != '\t' && c != '\n' {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 {
			fields = append(fields, val[start:i])
			e.size += i - start
			e.fields++
			start = -1
			if e.fields > internal.MaxExpandFields {
				return fields // the caller fails
			}
		}
	}
	if start >= 0 {
		fields = append(fields, val[start:])
		e.size += len(val) - start
		e.fields++
	}
	return fields
}

// singleField reports whether the value of an unquoted expansion can't be
// split into fields nor be a pattern.
func (e *expander) singleField(val string) bool { return singleField(val, e.ifs(), e.ExtGlob) }

// mayGlob reports whether an unquoted string might be a pattern.
func (e *expander) mayGlob(val string) bool {
	return globChars.in(val) || e.ExtGlob && strings.IndexByte(val, '(') >= 0
}

func singleField(val, ifs string, extGlob bool) bool {
	if extGlob && strings.IndexByte(val, '(') >= 0 {
		return false
	}
	if ifs == defaultIFS {
		return !splitChars.in(val)
	}
	return !strings.ContainsAny(val, ifs) && !globChars.in(val)
}
