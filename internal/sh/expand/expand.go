// Copyright (c) 2017, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

package expand

import (
	"fmt"
	"io"
	"io/fs"
	"iter"
	"os/user"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/bn4t/bsh/internal/sh/internal"
	"github.com/bn4t/bsh/internal/sh/pattern"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// A Config specifies details about how shell expansion should be performed. The
// zero value is a valid configuration.
//
// Expanding never modifies a Config, so it can be reused and shared by
// concurrent calls, as long as fields like Env are safe for concurrent use.
type Config struct {
	// Env is used to get and set environment variables when performing
	// shell expansions. Some special parameters are also expanded via this
	// interface, such as:
	//
	//   * "#", "@", "*", "0"-"9" for the shell's parameters
	//   * "?", "$", "PPID" for the shell's status and process
	//   * "HOME foo" to retrieve user foo's home directory (if unset,
	//     os/user.Lookup will be used)
	//
	// If nil, there are no environment variables set. Use
	// ListEnviron(os.Environ()...) to use the system's environment
	// variables.
	Env Environ

	// TODO(v4): pass the nesting depth to CmdSubst explicitly,
	// rather than via the writer implementing [internal.NestingWriter].
	// TODO(v4): CmdSubst, ProcSubst, and ReadDir2 should take a context.

	// CmdSubst expands a command substitution node, writing its standard
	// output to the provided [io.Writer]. Writes fail once the output
	// is too large, failing the expansion too.
	//
	// If nil, encountering a command substitution will result in an
	// UnexpectedCommandError.
	CmdSubst func(io.Writer, *syntax.CmdSubst) error

	// ProcSubst expands a process substitution node.
	//
	// If nil, encountering a process substitution will result in an error.
	ProcSubst func(*syntax.ProcSubst) (string, error)

	// TODO(v4): replace ReadDir with ReadDir2.

	// ReadDir is the older form of [ReadDir2], before io/fs.
	//
	// Deprecated: use ReadDir2 instead.
	ReadDir func(string) ([]fs.FileInfo, error)

	// ReadDir2 is used for file path globbing.
	// If nil, and [ReadDir] is nil as well, globbing is disabled.
	// Use [os.ReadDir] to use the filesystem directly.
	//
	// TODO(v4): globbing uses OS-specific paths, which is inconsistent and
	// buggy on Windows: backslashes are treated as separators even when they
	// escape pattern metacharacters, such as in '[a]'/*.go, a rooted pattern
	// like /foo/* is treated as relative, and results use backslashes.
	// Switch to slash-separated paths which keep their root or volume prefix;
	// see the TODO on interp.Runner.Dir.
	ReadDir2 func(string) ([]fs.DirEntry, error)

	// GlobStar corresponds to the shell option which allows globbing with "**".
	GlobStar bool

	// DotGlob corresponds to the shell option which allows filenames beginning
	// with a dot to be matched by a pattern which does not begin with a dot.
	DotGlob bool

	// NoCaseGlob corresponds to the shell option which causes case-insensitive
	// pattern matching in pathname expansion.
	NoCaseGlob bool

	// NullGlob corresponds to the shell option which allows globbing
	// patterns which match nothing to result in zero fields.
	NullGlob bool

	// NoUnset corresponds to the shell option which treats unset variables
	// as errors.
	NoUnset bool

	// ExtGlob corresponds to the shell option which allows using extended
	// pattern matching features when performing pathname expansion (globbing).
	ExtGlob bool

	// FailGlob corresponds to the shell option which makes patterns which
	// match nothing in pathname expansion an error.
	FailGlob bool

	// NoCaseMatch corresponds to the shell option which causes
	// case-insensitive matching when replacing patterns, as in ${x/a/b}.
	NoCaseMatch bool

	// PatsubReplacement corresponds to the shell option which makes an
	// unquoted "&" in the string of ${x/pattern/string} stand for the text
	// which the pattern matched.
	PatsubReplacement bool

	// Stat is used along with ReadDir2 to find out whether paths exist. If
	// follow is not set, it is about a symbolic link itself. If nil, only
	// ReadDir2 is used, which takes longer.
	Stat func(path string, follow bool) (fs.FileInfo, error)

	// PromptInfo describes the shell for the escapes in ${x@P}, such as \w.
	// If nil, those which depend on it are empty.
	PromptInfo func() PromptInfo

	// Warn reports an error which doesn't fail the expansion, such as an
	// empty subscript in an arithmetic expression. If nil, it is dropped.
	Warn func(msg string)
}

// UnexpectedCommandError is returned if a command substitution is encountered
// when [Config.CmdSubst] is nil.
type UnexpectedCommandError struct {
	Node *syntax.CmdSubst
}

func (u UnexpectedCommandError) Error() string {
	return fmt.Sprintf("unexpected command substitution at %s", u.Node.Pos())
}

// UnexpectedProcessError is returned if a process substitution is encountered
// when [Config.ProcSubst] is nil.
type UnexpectedProcessError struct {
	Node *syntax.ProcSubst
}

func (u UnexpectedProcessError) Error() string {
	return fmt.Sprintf("unexpected process substitution at %s", u.Node.Pos())
}

// expander holds the state for a single expansion call with a copy of
// a [Config], so that the caller's can be reused and shared by concurrent calls.
type expander struct {
	Config

	// ifsVal is the value of IFS once ifsSet, as most expansions don't use
	// it; see [expander.ifs]. The same goes for ifsTable.
	ifsVal   string
	ifsSet   bool
	ifsTable ifsChars
	tableSet bool

	assignment bool // expanding the value of an assignment

	// chars is kept across [expander.release], like arithmParser.
	chars internal.CharIndex

	bufferAlloc strings.Builder
	fieldAlloc  [4]fieldPart
	fieldsAlloc [4][]fieldPart

	// arithmCmd is the name which arithmetic errors start with, if any.
	arithmCmd string

	// arithmRecursion counts the variables whose values are being
	// evaluated as nested arithmetic expressions; see [arithmEval.nested].
	arithmRecursion int
	// arithmParser parses those values and the subscripts of indirect
	// expansions via [expander.parseArithm]. It is only allocated when
	// needed, and kept across [expander.release].
	arithmParser *syntax.Parser

	// depth counts the levels of recursion in the expansion,
	// reported to [Config.CmdSubst] via [internal.NestingWriter].
	depth int

	// fields counts the fields produced so far, including glob matches,
	// which may not exceed [internal.MaxExpandFields].
	fields int

	// size is the length of the fields produced so far,
	// which may not exceed [internal.MaxExpandSize].
	size int

	// substFailed records a failed write by [nestingWriter],
	// in case [Config.CmdSubst] ignores the error.
	substFailed bool
}

var (
	errTooLarge      = internal.Fatalf("expansion would exceed %d bytes", internal.MaxExpandSize)
	errTooManyFields = internal.Fatalf("expansion would exceed %d fields", internal.MaxExpandFields)
)

// joinLimited is like [strings.Join], failing if the result would exceed
// [internal.MaxExpandSize].
func joinLimited(strs []string, sep string) (string, error) {
	size := -len(sep)
	for _, s := range strs {
		if size += len(sep) + len(s); size > internal.MaxExpandSize {
			return "", errTooLarge
		}
	}
	return strings.Join(strs, sep), nil
}

// nestingWriter is the [internal.NestingWriter] given to [Config.CmdSubst],
// which writes to the expander's buffer, failing once the output would
// exceed [internal.MaxExpandSize].
type nestingWriter struct{ e *expander }

func (w nestingWriter) Write(p []byte) (int, error) {
	if !w.fits(len(p)) {
		return 0, errTooLarge
	}
	return w.e.bufferAlloc.Write(p)
}

func (w nestingWriter) WriteString(s string) (int, error) {
	if !w.fits(len(s)) {
		return 0, errTooLarge
	}
	return w.e.bufferAlloc.WriteString(s)
}

func (w nestingWriter) fits(n int) bool {
	if w.e.bufferAlloc.Len()+n > internal.MaxExpandSize {
		w.e.substFailed = true
		return false
	}
	return true
}

func (w nestingWriter) Nesting() int { return w.e.depth }

// expanderPool avoids allocating an expander for each expansion call,
// as the interpreter makes many of them.
//
// TODO(v4): expose a reusable Expander instead; see doc/plan-v4.md.
var expanderPool = sync.Pool{New: func() any { return new(expander) }}

// newExpander returns an expander for cfg,
// which must be released once its results are no longer used.
func newExpander(cfg *Config) *expander {
	e := expanderPool.Get().(*expander)
	if cfg != nil {
		e.Config = *cfg
	}
	if e.Env == nil {
		e.Env = FuncEnviron(func(string) string { return "" })
	}
	return e
}

func (e *expander) release() {
	*e = expander{arithmParser: e.arithmParser, chars: e.chars}
	expanderPool.Put(e)
}

// parseArithm parses an arithmetic expression held in a string.
func (e *expander) parseArithm(src string) (syntax.ArithmExpr, error) {
	return e.parser().Arithmetic(strings.NewReader(src))
}

func (e *expander) parser() *syntax.Parser {
	if e.arithmParser == nil {
		e.arithmParser = syntax.NewParser(syntax.ArithmTexts(true))
	}
	return e.arithmParser
}

// readDir2 uses [Config.ReadDir2], falling back to [Config.ReadDir].
func (e *expander) readDir2(path string) ([]fs.DirEntry, error) {
	if e.ReadDir2 != nil {
		return e.ReadDir2(path)
	}
	infos, err := e.ReadDir(path)
	if err != nil {
		return nil, err
	}
	entries := make([]fs.DirEntry, len(infos))
	for i, info := range infos {
		entries[i] = fs.FileInfoToDirEntry(info)
	}
	return entries, nil
}

const defaultIFS = " \t\n"

// ifs returns the characters which separate fields.
func (e *expander) ifs() string {
	if !e.ifsSet {
		e.ifsVal, e.ifsSet = defaultIFS, true
		if vr := e.Env.Get("IFS"); vr.IsSet() {
			e.ifsVal = vr.String()
		}
	}
	return e.ifsVal
}

func (e *expander) ifsChars() *ifsChars {
	if !e.tableSet || !e.ifsSet {
		e.ifsTable, e.tableSet = newIFSChars(e.ifs()), true
	}
	return &e.ifsTable
}

// ifsSep returns the first character of IFS, which joins lists like "$*".
func (e *expander) ifsSep() string {
	ifs := e.ifs()
	_, size := utf8.DecodeRuneInString(ifs)
	return ifs[:size]
}

func (e *expander) ifsRune(r rune) bool {
	return strings.ContainsRune(e.ifs(), r)
}

// ifsWhitespace reports whether r is a space, tab, or newline present in IFS.
func (e *expander) ifsWhitespace(r rune) bool {
	return (r == ' ' || r == '\t' || r == '\n') && e.ifsRune(r)
}

func (e *expander) ifsJoin(strs []string) (string, error) {
	return joinLimited(strs, e.ifsSep())
}

func (e *expander) strBuilder() *strings.Builder {
	b := &e.bufferAlloc
	b.Reset()
	return b
}

func (e *expander) envGet(name string) string {
	_, vr := e.Env.Get(name).Resolve(e.Env)
	return vr.String()
}

func (e *expander) envSet(name, value string) error {
	wenv, ok := e.Env.(WriteEnviron)
	if !ok {
		return fmt.Errorf("environment is read-only")
	}
	prev := wenv.Get(name)
	if err := wenv.Set(name, Variable{
		Set: true, Exported: prev.Exported, Integer: prev.Integer, Lower: prev.Lower, Upper: prev.Upper,
		Kind: String, Str: value,
	}); err != nil {
		return err
	}
	if name == "IFS" {
		// Assignments like ${IFS=:} affect the rest of the expansion.
		e.ifsSet = false
	}
	return nil
}

// Literal expands a single shell word. It is similar to [Fields], but the result
// is a single string. This is the behavior when a word is used as the operand
// of a test expression, for example.
//
// The config specifies shell expansion options; nil behaves the same as an
// empty config.
func Literal(cfg *Config, word *syntax.Word) (string, error) {
	e := newExpander(cfg)
	defer e.release()
	return e.literal(word)
}

// AssignValue expands a single shell word as the value in a shell variable
// assignment. It is similar to [Literal], but tilde expansion also happens
// after each unquoted colon, as in PATH=$PATH:~/bin.
//
// The config specifies shell expansion options; nil behaves the same as an
// empty config.
func AssignValue(cfg *Config, word *syntax.Word) (string, error) {
	if word == nil {
		return "", nil
	}
	e := newExpander(cfg)
	defer e.release()
	e.assignment = true
	if str, ok, err := e.simpleWord(word); ok {
		return str, err
	}
	field, err := e.wordField(word.Parts, quoteNone, true)
	if err != nil {
		return "", err
	}
	return e.fieldJoin(field)
}

func (e *expander) literal(word *syntax.Word) (string, error) {
	if word == nil {
		return "", nil
	}
	if str, ok, err := e.simpleWord(word); ok {
		return str, err
	}
	field, err := e.wordField(word.Parts, quoteNone, false)
	if err != nil {
		return "", err
	}
	return e.fieldJoin(field)
}

// Document expands a single shell word as if it were a here-document body.
// It is similar to [Literal], but without brace expansion, tilde expansion, and
// globbing.
//
// The config specifies shell expansion options; nil behaves the same as an
// empty config.
func Document(cfg *Config, word *syntax.Word) (string, error) {
	if word == nil {
		return "", nil
	}
	e := newExpander(cfg)
	defer e.release()
	field, err := e.wordField(word.Parts, quoteHeredoc, false)
	if err != nil {
		return "", err
	}
	return e.fieldJoin(field)
}

// Pattern expands a single shell word as a pattern, using [pattern.QuoteMeta]
// on any quoted parts of the input word. The result can be used with
// [pattern.Compile] directly.
//
// The config specifies shell expansion options; nil behaves the same as an
// empty config.
func Pattern(cfg *Config, word *syntax.Word) (string, error) {
	e := newExpander(cfg)
	defer e.release()
	return e.pattern(word)
}

func (e *expander) pattern(word *syntax.Word) (string, error) {
	if word == nil {
		return "", nil
	}
	field, err := e.wordField(word.Parts, quoteNone, false)
	if err != nil {
		return "", err
	}
	return e.patternField(field)
}

// patternField is like [expander.joinPattern], but limits the pattern size.
func (e *expander) patternField(field []fieldPart) (string, error) {
	pat := e.joinPattern(field)
	if len(pat) > internal.MaxPatternSize {
		return "", internal.ErrPatternTooLarge
	}
	return pat, nil
}

// joinPattern joins an expanded field into a pattern, quoting the
// metacharacters in its quoted parts.
func (e *expander) joinPattern(field []fieldPart) string {
	quote := pattern.QuoteMeta
	for _, part := range field {
		if part.quote == quoteNone && strings.ContainsAny(part.val, "[(") {
			quote = pattern.QuoteWithin // as in [a"-"z]
			break
		}
	}
	sb := e.strBuilder()
	for _, part := range field {
		if part.quote > quoteNone {
			sb.WriteString(quote(part.val))
		} else {
			sb.WriteString(part.val)
		}
	}
	return sb.String()
}

// ansiCQuoted decodes the contents of an ANSI-C quoted string like $'...',
// which ends at the first null byte.
func (e *expander) ansiCQuoted(s string) string {
	if strings.IndexByte(s, '\\') < 0 {
		return s
	}
	var buf []byte
	for {
		i := strings.IndexByte(s, '\\')
		if i < 0 {
			break
		}
		buf = append(buf, s[:i]...)
		var n int
		buf, n, _, _ = appendEscape(buf, s[i+1:], escapeQuote)
		s = s[i+1+n:]
	}
	s, _, _ = strings.Cut(string(append(buf, s...)), "\x00")
	return s
}

// fieldJoin joins the parts of a field, failing if the result would exceed
// [internal.MaxExpandSize].
func (e *expander) fieldJoin(parts []fieldPart) (string, error) {
	size := 0
	for _, part := range parts {
		if size += len(part.val); size > internal.MaxExpandSize {
			return "", errTooLarge
		}
	}
	switch len(parts) {
	case 0:
		return "", nil
	case 1: // short-cut without a string copy
		return parts[0].val, nil
	}
	sb := e.strBuilder()
	for _, part := range parts {
		sb.WriteString(part.val)
	}
	return sb.String(), nil
}

func (e *expander) escapedGlobField(parts []fieldPart) (escaped string, glob bool) {
	candidate := false
	for _, part := range parts {
		if part.quote == quoteNone && e.mayGlob(part.val) {
			candidate = true
			break
		}
	}
	if !candidate {
		return "", false
	}
	// Check the entire escaped word, as a bracket expression could span
	// multiple unquoted parts, such as `[a$x` where x holds "]".
	escaped = e.joinPattern(parts)
	if pattern.HasMeta(escaped, extGlobMode(e.ExtGlob)) {
		return escaped, true
	}
	return "", false
}

// Fields is a pre-iterators API which now wraps [FieldsSeq].
func Fields(cfg *Config, words ...*syntax.Word) ([]string, error) {
	if len(words) == 0 {
		return nil, nil
	}
	e := newExpander(cfg)
	defer e.release()
	fields := make([]string, 0, len(words))
	for i, word := range words {
		var ok bool
		var err error
		if fields, ok, err = e.simpleFields(fields, word); ok {
			if err != nil {
				return nil, err
			}
			if e.size > internal.MaxExpandSize {
				return nil, errTooLarge
			}
			if e.fields > internal.MaxExpandFields {
				return nil, errTooManyFields
			}
			continue
		}
		e.fieldsSeq(words[i:i+1], func(s string, err2 error) bool {
			err = err2
			fields = append(fields, s)
			return true
		})
		if err != nil {
			return nil, err
		}
	}
	if len(fields) == 0 {
		return nil, nil
	}
	return fields, nil
}

// FieldsSeq expands a number of words as if they were arguments in a shell
// command. This includes brace expansion, tilde expansion, parameter expansion,
// command substitution, arithmetic expansion, quote removal, and globbing.
func FieldsSeq(cfg *Config, words ...*syntax.Word) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		e := newExpander(cfg)
		defer e.release()
		e.fieldsSeq(words, yield)
	}
}

// fieldsSeq implements [FieldsSeq]. It is a separate method as a defer
// alongside range-over-func loops would move more variables to the heap.
func (e *expander) fieldsSeq(words []*syntax.Word, yield func(string, error) bool) {
	// yieldField yields a field, failing once the fields would exceed
	// [internal.MaxExpandSize] in total, as an expansion like {1..1000}$x
	// can repeat a large value many times.
	yieldField := func(s string, err error) bool {
		if e.size += len(s); err == nil && e.size > internal.MaxExpandSize {
			err = errTooLarge
		}
		if err != nil {
			yield("", err)
			return false
		}
		return yield(s, nil)
	}
	expandWord := func(w *syntax.Word) (stop bool) {
		if str, ok := plainWord(w); ok {
			e.fields++
			if e.fields > internal.MaxExpandFields {
				yield("", errTooManyFields)
				return true
			}
			return str != "" && !yieldField(str, nil)
		}
		wfields, err := e.wordFields(w.Parts)
		if err != nil {
			yield("", err)
			return true
		}
		for _, field := range wfields {
			path, doGlob := e.escapedGlobField(field)
			if doGlob && (e.ReadDir2 != nil || e.ReadDir != nil) {
				// Note that globbing requires keeping a slice state, so it doesn't
				// really benefit from using an iterator.
				matches, err := e.glob(e.envGet("PWD"), path)
				if err == nil && len(matches) == 0 && e.FailGlob {
					str, _ := e.fieldJoin(field)
					err = internal.Fatalf("no match: %s", str)
				}
				if err != nil {
					yield("", err)
					return true
				}
				if len(matches) > 0 || e.NullGlob {
					// The matches replace the field, already counted.
					if e.fields += len(matches) - 1; e.fields > internal.MaxExpandFields {
						yield("", errTooManyFields)
						return true
					}
					for _, m := range matches {
						if !yieldField(m, nil) {
							return true
						}
					}
					continue
				}
			}
			if !yieldField(e.fieldJoin(field)) {
				return true
			}
		}
		return false
	}
	for _, word := range words {
		word := *word // make a copy, since SplitBraces replaces the Parts slice
		if !syntax.SplitBraces(&word) {
			if expandWord(&word) {
				return
			}
			continue
		}
		if !bracesSeq(&word, func(w *syntax.Word, depth int, err error) bool {
			if err != nil {
				yield("", err)
				return false
			}
			// Each word is expanded within the recursion of brace expansion.
			e.depth += depth
			stop := expandWord(w)
			e.depth -= depth
			return !stop
		}) {
			return
		}
	}
}

type fieldPart struct {
	val   string
	quote quoteLevel
}

type quoteLevel uint

const (
	quoteNone quoteLevel = iota
	quoteDouble
	quoteHeredoc
	// quoteOperand is for the word of an operator, as in "${x-word}", within
	// double quotes or a here-document. A backslash also escapes "}" in it.
	quoteOperand
	quoteSingle
)

// wordField expands a word into a single field. With assign set, tilde
// prefixes may also follow and end at unquoted colons, as in an assignment.
func (e *expander) wordField(wps []syntax.WordPart, ql quoteLevel, assign bool) ([]fieldPart, error) {
	e.depth++
	defer func() { e.depth-- }()
	var field []fieldPart
	for i, wp := range wps {
		switch wp := wp.(type) {
		case *syntax.Lit:
			// The parser drops null bytes, but a hand-built [syntax.Lit] may
			// contain them; end the string there, like Bash's C strings.
			s, _, _ := strings.Cut(wp.Value, "\x00")
			if ql == quoteNone {
				field = e.unquotedLit(field, s, i == 0, i < len(wps)-1, assign)
				continue
			}
			if strings.IndexByte(s, '\\') >= 0 {
				sb := e.strBuilder()
				for i := 0; i < len(s); i++ {
					b := s[i]
					if b == '\\' && i+1 < len(s) {
						switch s[i+1] {
						case '"':
							if ql == quoteHeredoc {
								break
							}
							fallthrough
						case '\\', '$', '`': // special chars
							i++
							b = s[i] // write the special char, skipping the backslash
						case '}':
							if ql == quoteOperand {
								i++
								b = s[i]
							}
						}
					}
					sb.WriteByte(b)
				}
				s = sb.String()
			}
			field = append(field, fieldPart{val: s})
		case *syntax.SglQuoted:
			fp := fieldPart{quote: quoteSingle, val: wp.Value}
			if wp.Dollar {
				fp.val = e.ansiCQuoted(fp.val)
			}
			field = append(field, fp)
		case *syntax.DblQuoted:
			var err error
			if field, err = e.appendDblQuoted(field, wp.Parts); err != nil {
				return nil, err
			}
		case *syntax.ParamExp:
			p, err := e.resolveParam(wp)
			if err != nil {
				return nil, err
			}
			word, ok, err := e.operandWord(wp, &p)
			if err != nil {
				return nil, err
			}
			if !ok {
				val, err := e.paramExpResolved(wp, p, ql != quoteNone)
				if err != nil {
					return nil, err
				}
				field = append(field, fieldPart{val: val})
			} else if word != nil {
				// Keep which parts are quoted, for patterns.
				operandQuote := quoteNone
				if ql != quoteNone {
					operandQuote = quoteOperand
				}
				parts, err := e.wordField(word.Parts, operandQuote, false)
				if err != nil {
					return nil, err
				}
				field = append(field, parts...)
			}
		case *syntax.CmdSubst:
			val, err := e.cmdSubst(wp)
			if err != nil {
				return nil, err
			}
			field = append(field, fieldPart{val: val})
		case *syntax.ArithmExp:
			val, err := e.arithmExpansion(wp)
			if err != nil {
				return nil, err
			}
			field = append(field, fieldPart{val: val})
		case *syntax.ProcSubst:
			path, err := e.procSubst(wp)
			if err != nil {
				return nil, err
			}
			field = append(field, fieldPart{val: path})
		case *syntax.ExtGlob:
			// Like how [expander.wordFields] deals with [syntax.ExtGlob],
			// except that we allow these through even when [Config.ExtGlob]
			// is false, as it only applies to pathname expansion.
			val, err := e.extGlob(wp)
			if err != nil {
				return nil, err
			}
			field = append(field, fieldPart{val: val})
		default:
			panic(fmt.Sprintf("unhandled word part: %T", wp))
		}
	}
	return field, nil
}

// extGlob returns an extended globbing expression like @(a|b) as a pattern.
// The parser keeps its text as it is, so expand any quotes, parameters, command
// substitutions and arithmetic in it, as in *.@($ext). The results are pattern
// text too unless they are quoted, so ext="a|b" works.
func (e *expander) extGlob(wp *syntax.ExtGlob) (string, error) {
	text := wp.Pattern.Value
	if strings.ContainsAny(text, "$`'\"") {
		// It is the same as the pattern of an operator.
		w := parsedTexts.Get("${x#"+text+"}", func() *syntax.Word { return parseText("${x#" + text + "}") })
		if w != nil && len(w.Parts) == 1 {
			if pe, ok := w.Parts[0].(*syntax.ParamExp); ok && pe.Exp != nil && pe.Exp.Word != nil {
				field, err := e.wordField(append([]syntax.WordPart{&syntax.Lit{Value: "("}}, pe.Exp.Word.Parts...), quoteNone, false)
				if err != nil {
					return "", err
				}
				return wp.Op.String()[:1] + e.joinPattern(field) + ")", nil
			}
		}
	}
	return wp.Op.String() + text + ")", nil
}

// parsedTexts remembers the results of [parseText].
var parsedTexts internal.Cache[string, *syntax.Word]

// parseText parses text like that of a here-document, or returns nil if it
// isn't valid.
func parseText(text string) *syntax.Word {
	w, err := syntax.NewParser(syntax.ArithmTexts(true)).Document(strings.NewReader(text))
	if err != nil {
		return nil
	}
	return w
}

func (e *expander) procSubst(ps *syntax.ProcSubst) (string, error) {
	if e.ProcSubst == nil {
		return "", UnexpectedProcessError{Node: ps}
	}
	return e.ProcSubst(ps)
}

func (e *expander) arithmExpansion(ae *syntax.ArithmExp) (string, error) {
	if ae.Unsigned { // mksh's $((# expr))
		return "", internal.Fatalf("unsupported")
	}
	n, err := e.arithmExp("", ae.X)
	if err != nil {
		return "", err
	}
	return strconv.Itoa(n), nil
}

func (e *expander) cmdSubst(cs *syntax.CmdSubst) (string, error) {
	if e.CmdSubst == nil {
		return "", UnexpectedCommandError{Node: cs}
	}
	sb := e.strBuilder()
	if err := e.CmdSubst(nestingWriter{e}, cs); err != nil {
		return "", err
	}
	if e.substFailed {
		return "", errTooLarge // even if the handler ignored the write error
	}
	out := sb.String()
	out = strings.ReplaceAll(out, "\x00", "")
	return strings.TrimRight(out, "\n"), nil
}

// appendUnescaped appends the parts of an unquoted literal up to its last
// backslash escape, returning the rest. Each escaped character is quoted,
// so that it is not treated as a metacharacter when globbing. A trailing
// backslash is kept as-is.
func appendUnescaped(parts []fieldPart, s string) ([]fieldPart, string) {
	for {
		before, escaped, after, ok := internal.CutEscape(s)
		if !ok {
			return parts, s
		}
		parts = append(parts,
			fieldPart{val: before},
			fieldPart{quote: quoteSingle, val: escaped},
		)
		s = after
	}
}

// listElems returns the elements of a "*" or "@" expansion of a list, like
// $@ or ${arr[*]}, with star set for the "*" forms which join into a single
// field when quoted. ok is false for any other parameter expansion.
func (e *expander) listElems(pe *syntax.ParamExp, p param) (elems []string, star, ok bool, err error) {
	switch p.name {
	case "*", "@":
		elems, err = e.sliceElems(pe, p.vr.List, nil, true, false)
		return elems, p.name == "*", true, err
	}
	switch lit := nodeLit(p.index); lit {
	case "@", "*":
		switch vr := p.vr; vr.Kind {
		case Indexed:
			elems, err = e.sliceElems(pe, vr.List, vr.Indexes, false, false)
			return elems, lit == "*", true, err
		case Associative:
			elems, err = e.sliceElems(pe, vr.assocVals(), nil, false, true)
			return elems, lit == "*", true, err
		}
	}
	return nil, false, false, nil
}

// colonTilde returns the index of the first tilde in an unquoted literal
// which follows a colon not escaped by a backslash, or -1 if there is none.
func colonTilde(s string) int {
	for i := 0; i < len(s)-1; i++ {
		switch {
		case s[i] == '\\':
			i++
		case s[i] == ':' && s[i+1] == '~':
			return i + 1
		}
	}
	return -1
}

// appendDblQuoted appends the field parts of a double-quoted string.
func (e *expander) appendDblQuoted(field []fieldPart, wps []syntax.WordPart) ([]fieldPart, error) {
	wfield, err := e.wordField(wps, quoteDouble, false)
	if err != nil {
		return nil, err
	}
	for _, part := range wfield {
		part.quote = quoteDouble
		field = append(field, part)
	}
	return field, nil
}

// elemFields returns the elements of a parameter expansion which results in a
// list, like ${foo[@]}, $*, or ${!prefix@}, given its resolved parameter. The
// result is nil for any other. Within double quotes, the "*" forms like
// "${foo[*]}" join the elements into a single one and report star.
func (e *expander) elemFields(pe *syntax.ParamExp, p param, quoted bool) (elems []string, star bool, err error) {
	if !mayExpandList(pe) || pe.Length || pe.Width || pe.IsSet {
		return nil, false, nil
	}
	if namesExp(pe) {
		elems = e.listNames(pe, p.vr)
		star = pe.Names == syntax.NamesPrefix || nodeLit(pe.Index) == "*"
	} else {
		var ok bool
		elems, star, ok, err = e.listElems(pe, p)
		if err != nil {
			return nil, false, err
		}
		if ok {
			if e.assignsList(pe, elems, star) {
				return nil, false, nil
			}
			if elems, err = e.listOps(pe, p, elems, star, quoted); err != nil {
				return nil, false, err
			}
		} else if !listIndex(p.index) || overridingUnset(pe) || p.vr.IsSet() {
			return nil, false, nil
		} else {
			star = nodeLit(p.index) == "*" // an unset one is like an empty array
		}
	}
	if star && quoted {
		joined, err := e.ifsJoin(elems)
		return []string{joined}, true, err
	}
	if elems == nil {
		elems = []string{} // an empty list still produces zero fields
	}
	return elems, star, nil
}

// assignsList reports whether an expansion like ${a[@]=word} assigns, as the
// list has no elements.
func (e *expander) assignsList(pe *syntax.ParamExp, elems []string, star bool) bool {
	if pe.Exp == nil {
		return false
	}
	return pe.Exp.Op == syntax.AssignUnset && len(elems) == 0 ||
		pe.Exp.Op == syntax.AssignUnsetOrNull && e.joinsNull(elems, star)
}

// listOps applies the operator of an expansion to the elements of a list.
func (e *expander) listOps(pe *syntax.ParamExp, p param, elems []string, star, quoted bool) (_ []string, err error) {
	var arg string
	if pe.Exp != nil {
		op := pe.Exp.Op
		failed := false
		if op == syntax.ErrorUnset || op == syntax.ErrorUnsetOrNull {
			// Like in [expander.operandWord], the list is tested as a whole.
			null := op == syntax.ErrorUnsetOrNull && e.joinsNull(elems, star)
			failed = testParamOp(op, len(elems) > 0, null) == testFail
		}
		if failed || !overridingUnset(pe) { // or else the word isn't used
			if arg, err = e.expArg(pe.Exp, quoted); err != nil {
				return nil, err
			}
		}
		switch {
		case failed:
			return nil, UnsetParameterError{Node: pe, Message: arg}
		case op == syntax.OtherParamOps:
			// Unquoted, words like in ${a[@]@A} are split again.
			join := star
			if !quoted {
				join = e.ifs() != ""
			}
			if elems, err = e.listParamOp(arg, p, elems, join); err != nil {
				return nil, err
			}
		}
	}
	// Operators like "${foo[@]#prefix}" apply to each element.
	return e.perElemOps(pe, arg, elems)
}

// listNames returns the names which an expansion like ${!prefix@} lists, or
// the keys for one like ${!name[@]}.
func (e *expander) listNames(pe *syntax.ParamExp, vr Variable) []string {
	switch {
	case pe.Names != 0:
		return e.namesByPrefix(pe.Param.Value)
	case vr.Kind == Indexed:
		return vr.indexedKeys()
	case vr.Kind == Associative:
		return vr.assocKeys()
	case vr.IsSet():
		return []string{"0"}
	}
	return nil
}

// slicePos clamps a slice offset or length n to a sequence of the given size,
// where a negative n counts from the end.
func slicePos(n, size int) int {
	if n < 0 {
		n = size + n
		if n < 0 {
			n = size
		}
	} else if n > size {
		n = size
	}
	return n
}

// sliceElems applies ${var:offset:length} slicing to a list of elements,
// whose indexes are given if they aren't consecutive ones from zero.
// The elements of an associative array count from one, and zero is the same.
//
// When positional is true, $0 is prepended to the list before slicing.
// In bash, positional parameter offsets ($@ and $*) are 1-based and
// offset 0 includes $0 (the shell or script name). Negative offsets
// count from $# + 1, so $0 is reachable via large enough negative values.
func (e *expander) sliceElems(pe *syntax.ParamExp, elems []string, indexes []int, positional, assoc bool) ([]string, error) {
	if pe.Slice == nil || !positional && len(elems) == 0 {
		return elems, nil
	}
	if positional {
		elems = append([]string{e.Env.Get("0").Str}, elems...)
	}
	if pe.Slice.Offset != nil {
		offset, err := e.arithmExp(sliceName(pe), pe.Slice.Offset)
		if err != nil {
			return nil, err
		}
		size := len(elems)
		if len(indexes) > 0 {
			// Sparse arrays slice by index: the result begins
			// with the first element whose index is at least the offset.
			size = indexes[len(indexes)-1] + 1
		}
		if assoc {
			size++ // counting from one
		}
		if offset < 0 {
			offset += size
		}
		if offset < 0 || offset > size || offset == size && !positional {
			return nil, nil // like Bash, the length is not evaluated
		}
		switch {
		case len(indexes) > 0:
			offset, _ = slices.BinarySearch(indexes, offset)
		case assoc:
			offset = max(offset-1, 0)
		}
		elems = elems[offset:]
	}
	if pe.Slice.Length != nil {
		length, err := e.arithmExp(sliceName(pe), pe.Slice.Length)
		if err != nil {
			return nil, err
		}
		if length < 0 {
			return nil, negativeSliceError(length)
		}
		elems = elems[:min(length, len(elems))]
	}
	return elems, nil
}

func negativeSliceError(length int) error {
	return internal.Fatalf("%d: substring expression < 0", length)
}

// expandUser expands a tilde prefix at the start of an unquoted literal,
// which ends at the first slash, or also at a colon with assign set.
func (e *expander) expandUser(field string, moreFields, assign bool) (prefix, rest string) {
	name, ok := strings.CutPrefix(field, "~")
	if !ok {
		// No tilde prefix to expand, e.g. "foo".
		return "", field
	}
	end := "/"
	if assign {
		end = "/:"
	}
	i := strings.IndexAny(name, end)
	if i < 0 && moreFields {
		// There is a tilde prefix, but followed by more fields, e.g. "~'foo'".
		// We only proceed if the prefix ended in this field, e.g. "~/'foo'".
		return "", field
	}
	if i >= 0 {
		rest = name[i:]
		name = name[:i]
	}
	if name == "" {
		// Current user; try via "HOME", otherwise fall back to the
		// system's appropriate home dir env var. Don't use os/user, as
		// that's overkill. We can't use [os.UserHomeDir], because we want
		// to use e.Env, and we always want to check "HOME" first.

		if vr := e.Env.Get("HOME"); vr.IsSet() {
			return vr.String(), rest
		}

		if runtime.GOOS == "windows" {
			if vr := e.Env.Get("USERPROFILE"); vr.IsSet() {
				return vr.String(), rest
			}
		}
		return "", field
	}

	if name == "+" || name == "-" {
		dir := "PWD"
		if name == "-" {
			dir = "OLDPWD"
		}
		if vr := e.Env.Get(dir); vr.IsSet() {
			return vr.String(), rest
		}
		return "", field
	}

	// Not the current user; try via "HOME <name>", otherwise fall back to
	// os/user. There isn't a way to lookup user home dirs without cgo.

	if vr := e.Env.Get("HOME " + name); vr.IsSet() {
		return vr.String(), rest
	}

	u, err := user.Lookup(name)
	if err != nil {
		return "", field
	}
	return u.HomeDir, rest
}

// ReadFields splits and returns n fields from s, like the "read" shell builtin.
// If raw is set, backslash escape sequences are not interpreted.
//
// The config specifies shell expansion options; nil behaves the same as an
// empty config.
func ReadFields(cfg *Config, s string, n int, raw bool) []string {
	e := newExpander(cfg)
	defer e.release()

	if raw || strings.IndexByte(s, '\\') < 0 {
		if fields, ok := splitPlain(nil, s, e.ifs(), n); ok {
			return fields
		}
	}

	// Decode the line, where a backslash escapes the next character unless raw.
	type char struct {
		r   rune
		esc bool
	}
	chars := make([]char, 0, len(s))
	esc := false
	for _, r := range s {
		if r == '\\' && !raw && !esc {
			esc = true
			continue
		}
		chars = append(chars, char{r, esc})
		esc = false
	}
	isIFS := func(c char) bool { return !c.esc && e.ifsRune(c.r) }
	isSpace := func(c char) bool { return !c.esc && e.ifsWhitespace(c.r) }
	skipSpace := func(cs []char) []char {
		for len(cs) > 0 && isSpace(cs[0]) {
			cs = cs[1:]
		}
		return cs
	}
	text := func(cs []char) string {
		sb := e.strBuilder()
		sb.Grow(len(cs))
		for _, c := range cs {
			sb.WriteRune(c.r)
		}
		return sb.String()
	}
	// word extracts the next field like Bash: it skips leading IFS
	// whitespace, takes the characters up to an IFS character, and
	// consumes that delimiter along with any IFS whitespace around it.
	word := func(cs []char) ([]char, []char) {
		cs = skipSpace(cs)
		i := 0
		for i < len(cs) && !isIFS(cs[i]) {
			i++
		}
		w, cs := cs[:i], cs[i:]
		if len(cs) > 0 {
			if isSpace(cs[0]) {
				cs = skipSpace(cs)
				if len(cs) > 0 && isIFS(cs[0]) {
					cs = skipSpace(cs[1:])
				}
			} else {
				cs = skipSpace(cs[1:])
			}
		}
		return w, cs
	}

	var fields []string
	var w []char
	if n < 0 {
		for len(skipSpace(chars)) > 0 {
			w, chars = word(chars)
			fields = append(fields, text(w))
		}
		return fields
	}
	for range n - 1 {
		w, chars = word(chars)
		fields = append(fields, text(w))
	}
	// Like Bash, the last field is the rest of the line without leading or
	// trailing IFS whitespace, unless it holds a single word, in which
	// case a delimiter following it is dropped as well.
	chars = skipSpace(chars)
	if w, rest := word(chars); len(rest) == 0 {
		chars = w
	} else {
		for len(chars) > 0 && isSpace(chars[len(chars)-1]) {
			chars = chars[:len(chars)-1]
		}
	}
	return append(fields, text(chars))
}
