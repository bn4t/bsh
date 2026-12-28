package expand

import "github.com/bn4t/bsh/internal/sh/syntax"

// The functions below let package interp compile expansions, for which it
// needs to know what the functions in this package would do.

// PlainLit reports whether an unquoted literal stands for itself, given that
// field is set if it is subject to globbing and brace expansion too.
func PlainLit(s string, field bool) bool {
	if field {
		return !fieldChars.in(s)
	}
	return !wordChars.in(s)
}

// PlainParam reports whether an expansion only has a parameter's name.
func PlainParam(pe *syntax.ParamExp) bool { return plainParam(pe) }

// UnsupportedParam reports whether an expansion isn't valid in bash.
func UnsupportedParam(pe *syntax.ParamExp) bool { return unsupportedParam(pe) }

// DefaultIFS is how fields are split unless IFS is set.
const DefaultIFS = defaultIFS

// SingleField reports whether the value of an unquoted expansion can't be
// split into fields nor be a pattern.
func SingleField(val, ifs string, extGlob bool) bool { return singleField(val, ifs, extGlob) }

// SlicePos clamps a slice offset or length to a sequence of the given size.
func SlicePos(n, size int) int { return slicePos(n, size) }

// RemovePattern implements expansions like ${x#pat} and ${x%%pat}.
func RemovePattern(cfg *Config, str, pat string, fromEnd, shortest bool) string {
	return removePattern(str, pat, fromEnd, shortest, cfg.ExtGlob)
}

// ReadFieldsIFS is [ReadFields] with the value of IFS, appending to dst.
// It reports false if [ReadFields] must be used.
func ReadFieldsIFS(dst []string, s, ifs string, n int) ([]string, bool) {
	return splitPlain(dst, s, ifs, n)
}

// NewReplacer returns the [Replacer] for an expansion like ${var/pattern/string}
// whose pattern doesn't have any expansions, or nil if it never replaces anything.
func NewReplacer(cfg *Config, repl *syntax.Replace) (*Replacer, error) {
	e := newExpander(cfg)
	defer e.release()
	return e.replacer(repl)
}

// Replacement returns the string of an expansion like ${var/pattern/string}, if
// it doesn't have any expansions, as the parts around each unquoted "&".
func Replacement(cfg *Config, word *syntax.Word) ([]string, error) {
	e := newExpander(cfg)
	defer e.release()
	return e.replacement(word)
}

// Replace replaces what the pattern matches with the given parts, joined by the
// text that matched. It fails if the result is too large.
func (rp *Replacer) Replace(str string, with []string) (string, error) { return rp.replace(str, with) }
