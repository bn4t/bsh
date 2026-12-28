// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package internal

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// PosixRegexp is a compiled POSIX extended regular expression, as used by the
// =~ operator of [[.
type PosixRegexp struct {
	rx *regexp.Regexp

	// ascii is used instead of rx for strings which only have ASCII
	// characters, if they differ. Classes like [:alpha:] have hundreds of
	// ranges otherwise.
	ascii *regexp.Regexp

	// backRefs is set instead of either if there are any back references.
	backRefs *backRefRegexp
}

type posixRegexpKey struct {
	expr string
	fold bool
}

type posixRegexpResult struct {
	re  *PosixRegexp
	err error
}

var posixRegexps Cache[posixRegexpKey, posixRegexpResult]

// CompilePosixRegexp compiles a regular expression, which ignores case if fold
// is set, remembering recent results.
//
// It supports GNU's extensions, such as \w, \< and back references, on any
// system, and like GNU's it accepts operators in unusual places like a|b| or
// a+*, as Go's do too.
func CompilePosixRegexp(expr string, fold bool) (*PosixRegexp, error) {
	if len(expr) > MaxPatternSize {
		return nil, ErrPatternTooLarge
	}
	if len(expr) > MaxCacheKey {
		return compilePosixRegexp(expr, fold)
	}
	res := posixRegexps.Get(posixRegexpKey{expr, fold}, func() posixRegexpResult {
		re, err := compilePosixRegexp(expr, fold)
		return posixRegexpResult{re, err}
	})
	return res.re, res.err
}

func compilePosixRegexp(expr string, fold bool) (*PosixRegexp, error) {
	fail := func(err error) error {
		return fmt.Errorf("invalid regular expression `%s': %w", expr, err)
	}
	t := posixTranslator{src: expr, fold: fold}
	str, err := t.translate()
	if err != nil {
		return nil, fail(err)
	}
	if t.refs {
		re, err := compileBackRefs(str)
		if err != nil {
			return nil, fail(err)
		}
		return &PosixRegexp{backRefs: re}, nil
	}
	compile := func(str string) (*regexp.Regexp, error) {
		rx, err := regexp.Compile(str)
		if err != nil {
			// Such as when repeating something too often. Go's own text
			// would show the expression it was translated to.
			return nil, fail(errors.New("not supported"))
		}
		rx.Longest()
		return rx, nil
	}
	re := &PosixRegexp{}
	if re.rx, err = compile(str); err != nil || !t.classes {
		return re, err
	}
	t = posixTranslator{src: expr, fold: fold, ascii: true}
	if str, err = t.translate(); err != nil {
		return nil, fail(err)
	}
	re.ascii, err = compile(str)
	return re, err
}

// Match returns the leftmost-longest match in a string and those of the
// groups, which are empty for any that weren't used. It returns nil if there
// is no match. Only expressions with back references may fail.
func (re *PosixRegexp) Match(s string) ([]string, error) {
	if re.backRefs != nil {
		return re.backRefs.match(s)
	}
	if re.ascii != nil && isASCII(s) {
		return re.ascii.FindStringSubmatch(s), nil
	}
	return re.rx.FindStringSubmatch(s), nil
}

// posixTranslator turns a POSIX extended regular expression into one in Go's
// syntax.
type posixTranslator struct {
	src  string
	pos  int
	fold bool
	out  strings.Builder

	ascii   bool // whether classes only have to match ASCII characters
	classes bool // whether there are any classes
	refs    bool // whether there are any back references
}

// posixGroup is an open group, or the entire expression.
type posixGroup struct {
	index int
	start int // the offset of its parenthesis in the output
}

func (t *posixTranslator) translate() (string, error) {
	// A period matches a newline too, whereas ^ and $ only match at the start
	// and at the end of the string.
	t.out.WriteString("(?s")
	if t.fold {
		t.out.WriteByte('i')
	}
	t.out.WriteByte(')')

	var open []posixGroup
	groups := 0
	closed := make(map[int]bool)
	// atom is the offset in the output of what a repetition applies to, or
	// negative if there is nothing to repeat. repeated is set once it is.
	atom, repeated := -1, false
	str := func(s string) {
		atom, repeated = t.out.Len(), false
		t.out.WriteString(s)
	}
	repeat := func(op string) error {
		if atom < 0 {
			return errors.New("repetition-operator operand invalid")
		}
		if repeated {
			// Go doesn't allow a**, and a+? isn't greedy there.
			s := t.out.String()
			t.out.Reset()
			t.out.WriteString(s[:atom] + "(?:" + s[atom:] + ")")
		}
		repeated = true
		t.out.WriteString(op)
		return nil
	}

	for t.pos < len(t.src) {
		c, size := utf8.DecodeRuneInString(t.src[t.pos:])
		char := t.src[t.pos : t.pos+size]
		t.pos += size
		switch c {
		case '\\':
			if t.pos == len(t.src) {
				return "", errors.New("trailing backslash (\\)")
			}
			_, size := utf8.DecodeRuneInString(t.src[t.pos:])
			char := t.src[t.pos : t.pos+size]
			t.pos += size
			if n := int(char[0] - '0'); n >= 1 && n <= 9 && closed[n] {
				t.refs = true
				str(string(backRefRune + rune(n)))
				continue
			}
			str(t.escape(char))
		case '[':
			class, err := t.bracket()
			if err != nil {
				return "", err
			}
			str(class)
		case '(':
			groups++
			open = append(open, posixGroup{groups, t.out.Len()})
			t.out.WriteByte('(')
			atom = -1
		case ')':
			if len(open) == 0 {
				str(`\)`)
				continue
			}
			g := open[len(open)-1]
			open = open[:len(open)-1]
			closed[g.index] = true
			t.out.WriteByte(')')
			atom, repeated = g.start, false
		case '|':
			t.out.WriteByte('|')
			atom = -1
		case '*', '+', '?':
			if err := repeat(char); err != nil {
				return "", err
			}
		case '{':
			op, ok := t.interval()
			if !ok {
				str(`\{`)
				continue
			}
			if err := repeat(op); err != nil {
				return "", err
			}
		case '.', '^', '$':
			str(char)
		default:
			str(regexp.QuoteMeta(char))
		}
	}
	if len(open) > 0 {
		return "", errors.New("parentheses not balanced")
	}
	return t.out.String(), nil
}

// escape translates a character after a backslash.
func (t *posixTranslator) escape(char string) string {
	switch char {
	case "w", "W":
		t.classes = true
		if char == "W" {
			return "[^" + t.class("alnum") + "_]"
		}
		return "[" + t.class("alnum") + "_]"
	case "s", "S":
		t.classes = true
		if char == "S" {
			return "[^" + t.class("space") + "]"
		}
		return "[" + t.class("space") + "]"
	case "b", "B":
		return `\` + char
	case "<", ">":
		return `\b` // the closest there is
	case "`":
		return `\A`
	case "'":
		return `\z`
	}
	return regexp.QuoteMeta(char)
}

// interval translates a repetition like {2,3}, after the opening brace. If it
// isn't one, the brace has no special meaning.
func (t *posixTranslator) interval() (string, bool) {
	body, _, ok := strings.Cut(t.src[t.pos:], "}")
	if !ok {
		return "", false
	}
	low, high, comma := strings.Cut(body, ",")
	if strings.Trim(low+high, "0123456789") != "" || body == "" || body == "," {
		return "", false
	}
	t.pos += len(body) + 1
	if low == "" {
		low = "0" // {,n} as in GNU's
	}
	if comma {
		low += ","
	}
	return "{" + low + high + "}", true
}

// bracket translates a bracket expression, after the opening bracket.
func (t *posixTranslator) bracket() (string, error) {
	unbalanced := errors.New("brackets ([ ]) not balanced")
	var out strings.Builder
	out.WriteByte('[')
	if strings.HasPrefix(t.src[t.pos:], "^") {
		out.WriteByte('^')
		t.pos++
	}
	// char returns the next character or collating element like [.-.].
	// If it is a class, it returns that instead.
	char := func() (c rune, class string, err error) {
		rest := t.src[t.pos:]
		if len(rest) >= 2 && rest[0] == '[' && (rest[1] == ':' || rest[1] == '.' || rest[1] == '=') {
			name, _, ok := strings.Cut(rest[2:], rest[1:2]+"]")
			if !ok {
				return 0, "", unbalanced
			}
			t.pos += 2 + len(name) + 2
			if rest[1] == ':' {
				if class = t.class(name); class == "" {
					return 0, "", errors.New("invalid character class")
				}
				t.classes = true
				return 0, class, nil
			}
			c, size := utf8.DecodeRuneInString(name)
			if size == 0 || size != len(name) {
				return 0, "", errors.New("invalid collating element")
			}
			return c, "", nil
		}
		c, size := utf8.DecodeRuneInString(rest)
		if size == 0 {
			return 0, "", unbalanced
		}
		t.pos += size
		return c, "", nil
	}
	write := func(c rune) {
		if c < utf8.RuneSelf && strings.IndexByte(`\]^-[&~`, byte(c)) >= 0 {
			out.WriteByte('\\')
		}
		out.WriteRune(c)
	}
	for first := true; first || !strings.HasPrefix(t.src[t.pos:], "]"); first = false {
		c, class, err := char()
		if err != nil {
			return "", err
		}
		if class != "" {
			out.WriteString(class)
			continue
		}
		write(c)
		if rest := t.src[t.pos:]; len(rest) < 2 || rest[0] != '-' || rest[1] == ']' {
			continue
		}
		t.pos++
		end, class, err := char()
		if err != nil {
			return "", err
		}
		if class != "" || end < c {
			return "", errors.New("invalid character range")
		}
		out.WriteByte('-')
		write(end)
	}
	t.pos++
	out.WriteByte(']')
	return out.String(), nil
}

// class returns what a class like [:alpha:] has, for use within brackets, or
// an empty string if there is no such class.
func (t *posixTranslator) class(name string) string {
	ascii, unicode := "", ""
	switch name {
	case "alpha":
		ascii, unicode = `A-Za-z`, `\pL\pM`
	case "digit":
		ascii = `0-9`
	case "alnum":
		ascii, unicode = `0-9A-Za-z`, `\pL\pM\p{Nd}`
	case "upper":
		ascii, unicode = `A-Z`, `\p{Lu}`
	case "lower":
		ascii, unicode = `a-z`, `\p{Ll}`
	case "space":
		ascii, unicode = `\t-\r `, `\pZ\x{85}`
	case "blank":
		ascii, unicode = `\t `, `\p{Zs}`
	case "punct":
		ascii, unicode = "!-/:-@\\[-`{-~", `\pP\pS`
	case "print":
		ascii, unicode = ` -~`, `\pL\pM\pN\pP\pS\p{Zs}`
	case "graph":
		ascii, unicode = `!-~`, `\pL\pM\pN\pP\pS`
	case "cntrl":
		ascii, unicode = `\x00-\x1f\x7f`, `\x{80}-\x{9f}`
	case "xdigit":
		ascii = `0-9A-Fa-f`
	}
	if t.ascii {
		return ascii
	}
	return ascii + unicode
}
