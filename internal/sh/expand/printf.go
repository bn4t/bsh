// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package expand

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bn4t/bsh/internal/sh/internal"
)

// PrintfFormat is a format of the printf builtin, parsed once so that using
// it again only takes formatting its arguments.
type PrintfFormat struct {
	verbs []printfVerb
	args  int    // how many arguments a single use takes
	err   string // what ends the format too early, if it isn't valid
}

// printfVerb is a conversion like %5d, along with the text before it.
type printfVerb struct {
	before string   // with its escape sequences decoded
	warn   []string // about the escape sequences in before

	conv byte // the letter, or 0 if only text is left
	wide bool // %ls and %lc count characters rather than bytes

	minus, plus, space, zero, alt, group bool

	width, prec       int  // prec is -1 if there is none
	widthArg, precArg bool // as given by an argument, for *
	plain             bool // nothing but the letter

	layout string // of %(layout)T
}

// Printf holds what formatting takes besides the format, along with the
// state kept while a format is reused for more arguments.
type Printf struct {
	Env  Environ
	Args []string // those not used yet

	// Warn reports an error or warning which formatting goes on after. If
	// it is nil, any of them just set Failed, as does %n.
	Warn func(msg string)
	// SetVar sets a variable, for %n, or reports why it can't.
	SetVar func(name, value string) error

	Start   time.Time // when the shell started, for %(fmt)T
	Written int       // how much earlier output doesn't include, for %n
	Failed  bool      // whether there were any errors
}

func (p *Printf) warn(msg string) {
	if p.Warn == nil {
		p.Failed = true
		return
	}
	p.Warn(msg)
}

func (p *Printf) warnf(format string, args ...any) {
	p.Failed = true
	if p.Warn != nil {
		p.Warn(fmt.Sprintf(format, args...))
	}
}

func (p *Printf) next() (string, bool) {
	if len(p.Args) == 0 {
		return "", false
	}
	arg := p.Args[0]
	p.Args = p.Args[1:]
	return arg, true
}

const printfFlags = "-+ 0#'"

// ParsePrintf parses a format. An invalid one is only reported once
// formatting gets there, like bash does.
func ParsePrintf(format string) *PrintfFormat {
	f := &PrintfFormat{}
	var text []byte
	var warn []string
	add := func(v printfVerb) {
		v.before, v.warn = string(text), warn
		text, warn = text[:0], nil
		f.verbs = append(f.verbs, v)
	}
	for i := 0; i < len(format); {
		next := strings.IndexAny(format[i:], `\%`)
		if next < 0 {
			text = append(text, format[i:]...)
			break
		}
		text = append(text, format[i:i+next]...)
		i += next
		if format[i] == '\\' {
			var n int
			var msg string
			text, n, _, msg = appendEscape(text, format[i+1:], escapePrintf)
			if msg != "" {
				warn = append(warn, msg)
			}
			i += 1 + n
			continue
		}
		if strings.HasPrefix(format[i:], "%%") {
			text = append(text, '%')
			i += 2
			continue
		}
		start := i
		v := printfVerb{prec: -1}
		for i++; i < len(format) && strings.IndexByte(printfFlags, format[i]) >= 0; i++ {
			switch format[i] {
			case '-':
				v.minus = true
			case '+':
				v.plus = true
			case ' ':
				v.space = true
			case '0':
				v.zero = true
			case '#':
				v.alt = true
			case '\'':
				v.group = true
			}
		}
		if i < len(format) && format[i] == '*' {
			v.widthArg = true
			f.args++
			i++
		} else {
			v.width, i = printfNum(format, i)
		}
		if i < len(format) && format[i] == '.' {
			i++
			switch {
			case i < len(format) && format[i] == '*':
				v.precArg = true
				f.args++
				i++
			case i < len(format) && format[i] == '-':
				// Like without a precision.
				_, i = printfNum(format, i+1)
			default:
				v.prec, i = printfNum(format, i)
			}
		}
		for i < len(format) && strings.IndexByte("hjlLtz", format[i]) >= 0 {
			v.wide = v.wide || format[i] == 'l'
			i++
		}
		if i == len(format) {
			add(printfVerb{})
			f.err = fmt.Sprintf("`%s': missing format character", format[start:])
			return f
		}
		v.conv = format[i]
		v.plain = i == start+1
		i++
		switch v.conv {
		case 's', 'b', 'q', 'Q', 'c', 'd', 'i', 'o', 'u', 'x', 'X',
			'a', 'A', 'e', 'E', 'f', 'F', 'g', 'G', 'n':
		case 'S', 'C':
			v.conv, v.wide = v.conv|0x20, true
		case '(':
			end := strings.IndexByte(format[i:], ')')
			if end < 0 {
				warn = append(warn, "warning: `': invalid time format specification")
				text = append(text, "%("...)
				i = start + 2
				continue
			}
			v.layout = format[i : i+end]
			i += end + 1
			if i == len(format) || format[i] != 'T' {
				bad := format[i:min(i+1, len(format))]
				warn = append(warn, fmt.Sprintf("warning: `%s': invalid time format specification", bad))
				i += len(bad)
				text = append(text, format[start:i]...)
				continue
			}
			v.conv = 'T'
			i++
		default:
			add(printfVerb{})
			f.err = fmt.Sprintf("`%c': invalid format character", v.conv)
			return f
		}
		f.args++
		add(v)
	}
	if len(text) > 0 || len(warn) > 0 {
		add(printfVerb{})
	}
	return f
}

// printfNum parses the digits of a width or precision at s[i:], up to a
// number which is too large either way.
func printfNum(s string, i int) (n, end int) {
	for ; i < len(s) && s[i] >= '0' && s[i] <= '9'; i++ {
		if n <= internal.MaxExpandSize {
			n = n*10 + int(s[i]-'0')
		}
	}
	return n, i
}

// NumArgs returns how many arguments the format takes each time it is used.
func (f *PrintfFormat) NumArgs() int { return f.args }

// Simple returns the text before the conversion with index i along with its
// letter, or the text at the end and 0 after the last one. It reports whether
// this is all, with a conversion which is nothing more than %s or %d.
func (f *PrintfFormat) Simple(i int) (before string, conv byte, ok bool) {
	if i >= len(f.verbs) {
		return "", 0, f.err == ""
	}
	v := &f.verbs[i]
	switch {
	case len(v.warn) > 0:
	case v.conv == 0:
		return v.before, 0, i == f.args && f.err == ""
	case v.plain && (v.conv == 's' || v.conv == 'd'):
		return v.before, v.conv, true
	}
	return "", 0, false
}

// Append adds the output of using the format once, reporting whether to use it
// again for the arguments left. The error is for output which is too large.
// p is only used until it returns.
func (f *PrintfFormat) Append(dst []byte, p *Printf) (_ []byte, more bool, _ error) {
	base := len(dst)
	nargs := len(p.Args)
	for i := range f.verbs {
		v := &f.verbs[i]
		dst = append(dst, v.before...)
		for _, msg := range v.warn {
			p.warn(msg)
		}
		if v.conv == 0 {
			break
		}
		if v.plain && v.conv == 's' {
			arg, _ := p.next()
			dst = append(dst, arg...)
		} else {
			var stop bool
			var err error
			if dst, stop, err = v.append(dst, base, p); err != nil {
				return dst, false, err
			} else if stop {
				p.Written += len(dst) - base
				return dst, false, nil
			}
		}
		// A format can repeat a large argument or width many times.
		if len(dst)-base > internal.MaxExpandSize {
			return dst, false, errTooLarge
		}
	}
	p.Written += len(dst) - base
	if f.err != "" {
		p.warnf("%s", f.err)
		return dst, false, nil
	}
	return dst, len(p.Args) > 0 && len(p.Args) < nargs, nil
}

// append adds a formatted argument. It reports whether to stop all output.
func (v *printfVerb) append(dst []byte, base int, p *Printf) (_ []byte, stop bool, _ error) {
	if v.widthArg || v.precArg {
		c := *v // as the arguments differ each time
		v = &c
		if v.widthArg {
			if v.width = p.size(); v.width < 0 {
				v.minus, v.width = true, -v.width
			}
		}
		if v.precArg {
			v.prec = max(p.size(), -1)
		}
	}
	if v.width > internal.MaxExpandSize || v.prec > internal.MaxExpandSize {
		return dst, false, errTooLarge
	}
	arg, exists := p.next()
	switch v.conv {
	case 's':
		dst = v.appendStr(dst, arg)
	case 'c':
		// Like bash, an empty argument prints a NUL byte.
		n := min(len(arg), 1)
		if v.wide && n > 0 {
			_, n = utf8.DecodeRuneInString(arg)
		}
		if n == 0 {
			arg, n = "\x00", 1
		}
		dst = v.pad(dst, arg[:n], v.width-1)
	case 'b':
		var buf []byte
		buf, stop = p.unescape(arg)
		dst = v.appendStr(dst, string(buf))
	case 'q':
		if exists {
			arg = ShellQuote(arg)
		} else {
			arg = "''"
		}
		dst = v.appendStr(dst, arg)
	case 'Q':
		// The precision applies before quoting.
		c := *v
		if c.prec >= 0 {
			arg, c.prec = arg[:min(c.prec, len(arg))], -1
		}
		dst = c.appendStr(dst, ShellQuote(arg))
	case 'n':
		if p.Warn == nil {
			p.Failed = true
		} else if exists && arg != "" {
			if p.SetVar(arg, strconv.Itoa(p.Written+len(dst)-base)) != nil {
				p.Failed = true
				return dst, true, nil
			}
		}
	case 'T':
		dst = v.appendStr(dst, p.time(v.layout, arg, exists))
	case 'd', 'i':
		var n int64
		if exists {
			n = p.signed(arg)
		}
		if v.plain {
			dst = strconv.AppendInt(dst, n, 10)
			break
		}
		u := uint64(n)
		if n < 0 {
			u = -u
		}
		dst = v.appendInt(dst, u, v.sign(n < 0), p.Env)
	case 'u', 'o', 'x', 'X':
		var u uint64
		if exists {
			u = p.unsigned(arg)
		}
		dst = v.appendInt(dst, u, "", p.Env)
	default:
		n := 0.0
		if exists {
			n = p.float(arg)
		}
		dst = v.appendFloat(dst, n, p.Env)
	}
	return dst, stop, nil
}

func (v *printfVerb) sign(neg bool) string {
	switch {
	case neg:
		return "-"
	case v.plus:
		return "+"
	case v.space:
		return " "
	}
	return ""
}

// appendStr adds a string cut to the precision and padded to the width.
func (v *printfVerb) appendStr(dst []byte, s string) []byte {
	if !v.wide {
		if v.prec >= 0 && v.prec < len(s) {
			s = s[:v.prec]
		}
		return v.pad(dst, s, v.width-len(s))
	}
	if v.prec >= 0 {
		n := 0
		for i := range s {
			if n == v.prec {
				s = s[:i]
				break
			}
			n++
		}
	}
	return v.pad(dst, s, v.width-utf8.RuneCountInString(s))
}

func (v *printfVerb) pad(dst []byte, s string, n int) []byte {
	if v.minus {
		return appendRepeat(append(dst, s...), ' ', n)
	}
	return append(appendRepeat(dst, ' ', n), s...)
}

func appendRepeat(dst []byte, c byte, n int) []byte {
	for ; n > 0; n-- {
		dst = append(dst, c)
	}
	return dst
}

// appendInt adds an integer, which sign tells the sign of.
func (v *printfVerb) appendInt(dst []byte, n uint64, sign string, env Environ) []byte {
	var buf [32]byte
	base := 10
	switch v.conv {
	case 'o':
		base = 8
	case 'x', 'X':
		base = 16
	}
	digits := strconv.AppendUint(buf[:0], n, base)
	if n == 0 && v.prec == 0 {
		digits = digits[:0]
	}
	if v.conv == 'X' {
		for i, c := range digits {
			if c >= 'a' {
				digits[i] = c - 'a' + 'A'
			}
		}
	}
	zeros := v.prec - len(digits)
	if v.alt {
		switch {
		case base == 16 && n != 0:
			sign = "0" + string(v.conv)
		case base == 8 && zeros <= 0 && (len(digits) == 0 || digits[0] != '0'):
			zeros = 1
		}
	}
	if v.group && base == 10 {
		digits = groupDigits(digits, env)
	}
	if v.zero && !v.minus && v.prec < 0 {
		zeros = max(zeros, v.width-len(sign)-len(digits))
	}
	return v.appendNum(dst, sign, zeros, digits)
}

// appendNum adds a number padded to the width.
func (v *printfVerb) appendNum(dst []byte, sign string, zeros int, digits []byte) []byte {
	pad := v.width - len(sign) - max(zeros, 0) - len(digits)
	if !v.minus {
		dst = appendRepeat(dst, ' ', pad)
	}
	dst = append(dst, sign...)
	dst = appendRepeat(dst, '0', zeros)
	dst = append(dst, digits...)
	if v.minus {
		dst = appendRepeat(dst, ' ', pad)
	}
	return dst
}

func (v *printfVerb) appendFloat(dst []byte, n float64, env Environ) []byte {
	sign := v.sign(math.Signbit(n) && !math.IsNaN(n))
	n = math.Abs(n)
	conv, upper := v.conv, false
	if conv < 'a' {
		conv, upper = conv|0x20, true
	}
	var buf [64]byte
	digits := buf[:0]
	finite := true
	prec := v.prec
	switch {
	case math.IsNaN(n):
		digits, finite = append(digits, "nan"...), false
	case math.IsInf(n, 0):
		digits, finite = append(digits, "inf"...), false
	case conv == 'a':
		digits = strconv.AppendFloat(digits, n, 'x', prec, 64)
		// The exponent has at least two digits in Go, but not in C.
		if i := len(digits) - 2; digits[i] == '0' {
			digits = append(digits[:i], digits[i+1])
		}
		digits, sign = digits[2:], sign+"0x"
	default:
		if prec < 0 {
			prec = 6
		}
		if conv == 'g' && prec == 0 {
			prec = 1
		}
		if v.alt {
			digits = fmt.Appendf(digits, "%#.*"+string(conv), prec, n)
		} else {
			digits = strconv.AppendFloat(digits, n, conv, prec, 64)
		}
	}
	if v.group && finite && (conv == 'f' || conv == 'g') {
		end := 0
		for end < len(digits) && digits[end] >= '0' && digits[end] <= '9' {
			end++
		}
		frac := string(digits[end:])
		digits = append(groupDigits(digits[:end], env), frac...)
	}
	if upper {
		sign = strings.ToUpper(sign)
		for i, c := range digits {
			if c >= 'a' {
				digits[i] = c - 'a' + 'A'
			}
		}
	}
	zeros := 0
	if v.zero && !v.minus && finite {
		zeros = v.width - len(sign) - len(digits)
	}
	return v.appendNum(dst, sign, zeros, digits)
}

// groupDigits separates groups of three digits, for the ' flag. Only the
// separator of English locales is known; others don't group any.
func groupDigits(digits []byte, env Environ) []byte {
	locale := ""
	for _, name := range [...]string{"LC_ALL", "LC_NUMERIC", "LANG"} {
		if locale = env.Get(name).String(); locale != "" {
			break
		}
	}
	if !strings.HasPrefix(locale, "en_") {
		return digits
	}
	var out []byte
	for i, c := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, c)
	}
	return out
}

// size returns the next argument as a width or precision.
func (p *Printf) size() int {
	arg, ok := p.next()
	if !ok {
		return 0
	}
	n := p.signed(arg)
	if n > math.MaxInt32 || n < math.MinInt32 {
		p.outOfRange(arg)
		return 0
	}
	return int(n)
}

func (p *Printf) outOfRange(arg string) {
	msg := syscall.ERANGE.Error()
	p.warnf("%s: %s%s", arg, strings.ToUpper(msg[:1]), msg[1:])
}

func (p *Printf) invalidNum(arg string) {
	kind := ""
	if len(arg) > 1 && arg[0] == '0' {
		if arg[1] == 'x' {
			kind = "hex "
		} else if arg[1] >= '0' && arg[1] <= '9' {
			kind = "octal "
		}
	}
	p.warnf("%s: invalid %snumber", arg, kind)
}

// charCode returns the code of the character after a quote.
func charCode(arg string) (int64, bool) {
	if arg == "" || arg[0] != '\'' && arg[0] != '"' {
		return 0, false
	}
	if len(arg) == 1 {
		return 0, true
	}
	c, size := utf8.DecodeRuneInString(arg[1:])
	if c == utf8.RuneError && size == 1 {
		return int64(arg[1]), true
	}
	return int64(c), true
}

// PrintfInt parses an argument for %d, reporting false for any which
// takes more than that or isn't valid.
func PrintfInt(s string) (int64, bool) {
	if s == "" || len(s) > 18 || s[0] == '0' && len(s) > 1 {
		return 0, false
	}
	i := 0
	if s[0] == '-' && len(s) > 1 && s[1] != '0' {
		i = 1
	}
	n := int64(0)
	for _, c := range []byte(s[i:]) {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int64(c-'0')
	}
	if i == 1 {
		n = -n
	}
	return n, true
}

// parseInt parses an integer like C's strtoimax does for any base, returning
// its magnitude. Any text after the integer makes it invalid.
func parseInt(s string) (n uint64, neg, valid, inRange bool) {
	s = strings.TrimLeft(s, " \t\n\v\f\r")
	if s != "" && (s[0] == '-' || s[0] == '+') {
		neg = s[0] == '-'
		s = s[1:]
	}
	base := uint64(10)
	if s != "" && s[0] == '0' {
		base = 8
		if len(s) > 2 && s[1]|0x20 == 'x' && hexDigit(s[2]) >= 0 {
			base, s = 16, s[2:]
		}
	}
	i := 0
	inRange = true
	for ; i < len(s); i++ {
		d := hexDigit(s[i])
		if d < 0 || uint64(d) >= base {
			break
		}
		if n > (math.MaxUint64-uint64(d))/base {
			inRange, n = false, math.MaxUint64
			continue
		}
		if inRange {
			n = n*base + uint64(d)
		}
	}
	return n, neg, i > 0 && i == len(s), inRange
}

func hexDigit(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

func (p *Printf) signed(arg string) int64 {
	if n, ok := PrintfInt(arg); ok {
		return n
	}
	if c, ok := charCode(arg); ok {
		return c
	}
	n, neg, valid, inRange := parseInt(arg)
	limit := uint64(math.MaxInt64)
	if neg {
		limit++
	}
	if n > limit {
		n, inRange = limit, false
	}
	if !valid {
		p.invalidNum(arg)
	} else if !inRange {
		p.outOfRange(arg)
	}
	if neg {
		n = -n
	}
	return int64(n)
}

func (p *Printf) unsigned(arg string) uint64 {
	if c, ok := charCode(arg); ok {
		return uint64(c)
	}
	n, neg, valid, inRange := parseInt(arg)
	if !valid {
		p.invalidNum(arg)
	} else if !inRange {
		p.outOfRange(arg)
	}
	if neg && inRange {
		n = -n
	}
	return n
}

func (p *Printf) float(arg string) float64 {
	if c, ok := charCode(arg); ok {
		return float64(c)
	}
	s := strings.TrimLeft(arg, " \t\n\v\f\r")
	size := floatLen(s)
	num := s[:size]
	if i := strings.IndexByte(num, '('); i >= 0 {
		num = num[:i] // the payload of nan(...)
	} else if strings.ContainsAny(num, "xX") && !strings.ContainsAny(num, "pP") {
		num += "p0" // which is optional in C
	}
	n, err := strconv.ParseFloat(num, 64)
	if size == 0 || size < len(s) {
		p.invalidNum(arg)
	} else if err != nil {
		p.outOfRange(arg)
	}
	return n
}

// floatLen returns the length of the number which s starts with, as C's strtod
// would parse it, in a form which [strconv.ParseFloat] accepts too.
func floatLen(s string) int {
	i := 0
	if s != "" && (s[0] == '-' || s[0] == '+') {
		i++
	}
	word := strings.ToLower(s[i:min(len(s), i+8)])
	switch {
	case word == "infinity":
		return i + 8
	case strings.HasPrefix(word, "inf"):
		return i + 3
	case strings.HasPrefix(word, "nan"):
		if i += 3; i < len(s) && s[i] == '(' {
			if end := strings.IndexByte(s[i:], ')'); end >= 0 {
				return i + end + 1
			}
		}
		return i
	}
	maxDigit, exp := 9, byte('e')
	if len(s) > i+1 && s[i] == '0' && s[i+1]|0x20 == 'x' {
		maxDigit, exp = 15, 'p'
	}
	digits := func(i, maxDigit int) int {
		for i < len(s) {
			if d := hexDigit(s[i]); d < 0 || d > maxDigit {
				break
			}
			i++
		}
		return i
	}
	start := i
	if exp == 'p' {
		start += 2
	}
	end := digits(start, maxDigit)
	n := end - start
	if end < len(s) && s[end] == '.' {
		frac := digits(end+1, maxDigit)
		n += frac - end - 1
		end = frac
	}
	if n == 0 {
		if exp == 'p' {
			return i + 1 // only the zero
		}
		return 0
	}
	if end < len(s) && s[end]|0x20 == exp {
		i := end + 1
		if i < len(s) && (s[i] == '-' || s[i] == '+') {
			i++
		}
		if last := digits(i, 9); last > i {
			return last
		}
	}
	return end
}

// unescape decodes the escape sequences of an argument for %b, reporting
// whether \c stops all output.
func (p *Printf) unescape(s string) (dst []byte, stop bool) {
	for !stop {
		i := strings.IndexByte(s, '\\')
		if i < 0 {
			return append(dst, s...), false
		}
		dst = append(dst, s[:i]...)
		var n int
		var msg string
		dst, n, stop, msg = appendEscape(dst, s[i+1:], escapeArg)
		if msg != "" {
			p.warn(msg)
		}
		s = s[i+1+n:]
	}
	return dst, true
}

// EchoEscapes decodes the escape sequences of echo -e, reporting whether \c
// stops all output.
func EchoEscapes(dst []byte, s string) (_ []byte, stop bool) {
	for !stop {
		i := strings.IndexByte(s, '\\')
		if i < 0 {
			return append(dst, s...), false
		}
		dst = append(dst, s[:i]...)
		var n int
		dst, n, stop, _ = appendEscape(dst, s[i+1:], escapeEcho)
		s = s[i+1+n:]
	}
	return dst, true
}

// escapeMode is where an escape sequence is used, as each has its own rules.
type escapeMode uint8

const (
	escapePrintf escapeMode = iota // the format of printf
	escapeArg                      // an argument for %b
	escapeEcho                     // echo -e
	escapeQuote                    // $'...'
)

// appendEscape decodes the escape sequence whose backslash precedes s,
// returning how much of s belongs to it, whether it stops all output, and
// what is wrong with it, if anything.
func appendEscape(dst []byte, s string, mode escapeMode) (_ []byte, n int, stop bool, warn string) {
	if s == "" {
		return append(dst, '\\'), 0, false, ""
	}
	c := s[0]
	switch c {
	case 'a':
		return append(dst, '\a'), 1, false, ""
	case 'b':
		return append(dst, '\b'), 1, false, ""
	case 'e', 'E':
		return append(dst, '\x1b'), 1, false, ""
	case 'f':
		return append(dst, '\f'), 1, false, ""
	case 'n':
		return append(dst, '\n'), 1, false, ""
	case 'r':
		return append(dst, '\r'), 1, false, ""
	case 't':
		return append(dst, '\t'), 1, false, ""
	case 'v':
		return append(dst, '\v'), 1, false, ""
	case '\\':
		return append(dst, '\\'), 1, false, ""
	case '\'', '"', '?':
		if mode == escapePrintf || mode == escapeQuote {
			return append(dst, c), 1, false, ""
		}
	case '0', '1', '2', '3', '4', '5', '6', '7':
		size := 3
		if mode == escapeEcho && c != '0' {
			break
		} else if c == '0' && (mode == escapeEcho || mode == escapeArg) {
			size = 4
		}
		val, i := 0, 0
		for i < size && i < len(s) && s[i] >= '0' && s[i] <= '7' {
			val = val*8 + int(s[i]-'0')
			i++
		}
		return append(dst, byte(val)), i, false, ""
	case 'c':
		switch {
		case mode == escapeArg || mode == escapeEcho:
			return dst, 1, true, ""
		case mode == escapeQuote && len(s) > 1:
			// A control character; a backslash may be escaped as \c\\.
			n = 2
			if s[1] == '\\' && len(s) > 2 && s[2] == '\\' {
				n = 3
			}
			if s[1] == '?' {
				return append(dst, 0x7f), n, false, ""
			}
			return append(dst, s[1]&0x1f), n, false, ""
		}
	case 'x', 'u', 'U':
		size := map[byte]int{'x': 2, 'u': 4, 'U': 8}[c]
		val, i := uint32(0), 1
		for i <= size && i < len(s) && hexDigit(s[i]) >= 0 {
			val = val<<4 | uint32(hexDigit(s[i]))
			i++
		}
		switch {
		case i > 1 && c == 'x':
			return append(dst, byte(val)), i, false, ""
		case i > 1:
			return appendCodePoint(dst, val), i, false, ""
		case c == 'x':
			warn = `missing hex digit for \x`
		default:
			warn = `missing unicode digit for \` + string(c)
		}
	}
	return append(dst, '\\', c), 1, false, warn
}

// appendCodePoint encodes a code point in UTF-8, like bash also those which
// aren't valid characters.
func appendCodePoint(dst []byte, c uint32) []byte {
	switch {
	case c <= unicode.MaxRune && utf8.ValidRune(rune(c)):
		return utf8.AppendRune(dst, rune(c))
	case c < 1<<16:
		return append(dst, 0xe0|byte(c>>12), 0x80|byte(c>>6)&0x3f, 0x80|byte(c)&0x3f)
	case c < 1<<21:
		return append(dst, 0xf0|byte(c>>18), 0x80|byte(c>>12)&0x3f, 0x80|byte(c>>6)&0x3f, 0x80|byte(c)&0x3f)
	}
	return utf8.AppendRune(dst, utf8.RuneError)
}

// quoteSpecial holds the characters ShellQuote puts a backslash before.
var quoteSpecial = *newCharSet(" \t'\"\\|&;()<>!{}*[]?^$`,")

// ShellQuote quotes s for reuse as shell input, the way bash's printf %q
// does: backslashes before special characters, or $'...' if s has control
// characters or invalid ones.
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	special := 0
	ascii := true
	for i := range len(s) {
		c := s[i]
		if c < 0x20 || c == 0x7f {
			return string(AppendAnsiCQuote(nil, s))
		}
		if quoteSpecial[c] || i == 0 && (c == '~' || c == '#') {
			special++
		}
		ascii = ascii && c < utf8.RuneSelf
	}
	if !ascii && !printable(s) {
		return string(AppendAnsiCQuote(nil, s))
	}
	if special == 0 {
		return s
	}
	buf := make([]byte, 0, len(s)+special)
	for i := range len(s) {
		c := s[i]
		if quoteSpecial[c] || i == 0 && (c == '~' || c == '#') {
			buf = append(buf, '\\')
		}
		buf = append(buf, c)
	}
	return string(buf)
}

// printable reports whether s has no invalid or invisible characters.
func printable(s string) bool {
	for i, c := range s {
		if c == utf8.RuneError {
			if _, size := utf8.DecodeRuneInString(s[i:]); size == 1 {
				return false
			}
		}
		if c >= utf8.RuneSelf && !unicode.IsPrint(c) && !unicode.IsSpace(c) || c >= 0x80 && c < 0xa0 {
			return false
		}
	}
	return true
}

// NeedsAnsiCQuote reports whether bash quotes s like $'...' because of
// control characters or invalid ones.
func NeedsAnsiCQuote(s string) bool {
	ascii := true
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
		ascii = ascii && s[i] < utf8.RuneSelf
	}
	return !ascii && !printable(s)
}

// AppendAnsiCQuote quotes s like $'...', the way bash does.
func AppendAnsiCQuote(dst []byte, s string) []byte {
	dst = append(dst, "$'"...)
	for i := 0; i < len(s); {
		c := s[i]
		if esc := strings.IndexByte("\a\b\x1b\f\n\r\t\v", c); esc >= 0 {
			dst = append(dst, '\\', "abEfnrtv"[esc])
			i++
			continue
		}
		size := 1
		if c >= utf8.RuneSelf {
			if _, size = utf8.DecodeRuneInString(s[i:]); size > 1 && printable(s[i:i+size]) {
				dst = append(dst, s[i:i+size]...)
				i += size
				continue
			}
		}
		for _, c := range []byte(s[i : i+size]) {
			switch {
			case c < 0x20 || c >= 0x7f:
				dst = append(dst, '\\', '0'+c>>6, '0'+c>>3&7, '0'+c&7)
			case c == '\'' || c == '\\':
				dst = append(dst, '\\', c)
			default:
				dst = append(dst, c)
			}
		}
		i += size
	}
	return append(dst, '\'')
}
