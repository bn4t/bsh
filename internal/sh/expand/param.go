// Copyright (c) 2017, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

package expand

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bn4t/bsh/internal/sh/internal"
	"github.com/bn4t/bsh/internal/sh/internal/arithm"
	"github.com/bn4t/bsh/internal/sh/pattern"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

func nodeLit(node syntax.Node) string {
	if word, ok := node.(*syntax.Word); ok {
		return word.Lit()
	}
	return ""
}

// AssocKey expands an associative array subscript into its key.
func AssocKey(cfg *Config, idx syntax.ArithmExpr) (string, error) {
	e := newExpander(cfg)
	defer e.release()
	return e.assocKey(idx)
}

func (e *expander) assocKey(idx syntax.ArithmExpr) (string, error) {
	if text, ok := idx.(*syntax.ArithmText); ok {
		return e.arithmTextKey(text.Parts)
	}
	return e.literal(arithm.Word(idx))
}

// listIndex reports whether an index is "@" or "*", expanding a list.
func listIndex(index syntax.ArithmExpr) bool {
	switch nodeLit(index) {
	case "@", "*":
		return true
	}
	return false
}

// mayExpandList reports whether an expansion may produce a list, such as
// $@, ${a[*]}, or an indirect expansion like ${!n} which refers to one.
func mayExpandList(pe *syntax.ParamExp) bool {
	if pe.Param == nil {
		return false
	}
	switch pe.Param.Value {
	case "@", "*":
		return true
	}
	return pe.Excl || listIndex(pe.Index)
}

// joinElems joins the elements of a list expansion: with the first IFS
// character for the "*" forms, and with a space otherwise.
func (e *expander) joinElems(elems []string, star bool) (string, error) {
	if star {
		return e.ifsJoin(elems)
	}
	return joinLimited(elems, " ")
}

// joinsNull reports whether [expander.joinElems] would give an empty string.
func (e *expander) joinsNull(elems []string, star bool) bool {
	if len(elems) > 1 && (!star || e.ifs() != "") {
		return false // joined by a separator
	}
	return !slices.ContainsFunc(elems, func(elem string) bool { return elem != "" })
}

// testResult is the outcome of an operator like ${x-y}; see [testParamOp].
type testResult uint8

const (
	testKeep testResult = iota // the parameter's own value is used
	testArg                    // the operator's word is used instead
	testFail                   // the expansion fails with the operator's word
)

// testParamOp applies one of the operators which test whether a parameter
// is set or null, such as ${x-y}, ${x:+y}, or ${x:?y}.
func testParamOp(op syntax.ParExpOperator, set, null bool) testResult {
	switch op {
	case syntax.AlternateUnset:
		if set {
			return testArg
		}
	case syntax.AlternateUnsetOrNull:
		if !null {
			return testArg
		}
	case syntax.DefaultUnset:
		if !set {
			return testArg
		}
	case syntax.DefaultUnsetOrNull:
		if null {
			return testArg
		}
	case syntax.ErrorUnset:
		if !set {
			return testFail
		}
	case syntax.ErrorUnsetOrNull:
		if null {
			return testFail
		}
	}
	return testKeep
}

// param describes the parameter which an expansion refers to.
type param struct {
	name  string
	index syntax.ArithmExpr // [i], or a "@" or "*" word for $@ and $*
	vr    Variable          // with any nameref followed
}

// indirectExp reports whether an expansion like ${!name} refers to the
// parameter named by the value of name. ${!prefix*} lists names and
// ${!name[@]} lists keys instead; see [namesExp].
func indirectExp(pe *syntax.ParamExp) bool {
	return pe.Excl && pe.Names == 0 && !listIndex(pe.Index)
}

// namesExp reports whether an expansion lists names like ${!prefix*}, or
// keys like ${!name[@]}.
func namesExp(pe *syntax.ParamExp) bool {
	return pe.Excl && (pe.Names != 0 || listIndex(pe.Index))
}

// unsupportedParam reports whether an expansion uses syntax
// which only other language variants parse, such as zsh's.
func unsupportedParam(pe *syntax.ParamExp) bool {
	switch {
	case pe.Param == nil, len(pe.Subscripts) > 0: // ${} or ${a[1][2]}
		return true
	case pe.Flags != nil, len(pe.Modifiers) > 0: // ${(U)a} or ${a:h}
		return true
	case pe.Short && pe.Index != nil && pe.Dollar.IsValid(): // $a[1], unlike a[1] in arithmetic
		return true
	case pe.Short && pe.Length: // $#a
		return true
	case pe.Width, pe.IsSet: // ${%a} or ${+a}
		return true
	case pe.Split != syntax.OptUnset, pe.GlobSubst != syntax.OptUnset,
		pe.RcExpand != syntax.OptUnset: // ${=a}, ${~a}, or ${^a}
		return true
	}
	if pe.Exp != nil {
		switch pe.Exp.Op {
		case syntax.MatchEmpty, syntax.ArrayExclude, syntax.ArrayIntersect: // ${a:#x}, ${a:|b}, or ${a:*b}
			return true
		case syntax.OtherParamOps: // ${a@#}
			return pe.Exp.Word != nil && pe.Exp.Word.Lit() == "#"
		}
	}
	return false
}

// resolveParam finds the parameter which an expansion refers to. For an
// indirect expansion like ${!n}, that is the parameter named by the value
// of n, which may be a list like @ or a subscripted name like a[1], so
// that any operators apply to that parameter.
func (e *expander) resolveParam(pe *syntax.ParamExp) (param, error) {
	if pe.Bad != "" {
		return param{}, internal.Fatalf("%s: bad substitution", pe.Bad)
	}
	if unsupportedParam(pe) {
		return param{}, fmt.Errorf("unsupported")
	}
	if text, ok := pe.Index.(*syntax.ArithmText); ok && len(text.Parts) == 0 {
		return param{}, internal.Fatalf("%s: bad substitution", nodeSource(pe))
	}
	p := e.lookupParam(pe, pe.Param.Value, pe.Index)
	if !indirectExp(pe) {
		return p, nil
	}
	if ref := e.Env.Get(pe.Param.Value); ref.Kind == NameRef {
		// ${!ref} on a nameref expands to the name it refers to.
		p.vr = Variable{Set: true, Kind: String, Str: ref.Str}
		p.index = nil
		return p, nil
	}
	str, set, err := e.varInd(p.name, p.vr, p.index)
	if err != nil {
		return p, err
	}
	if !set || str == "" {
		if specialParam(pe.Param.Value) {
			// Like Bash, ${!@} or ${!1} with no parameters expand to nothing.
			return param{}, nil
		}
		if !set {
			return p, internal.Fatalf("%s: invalid indirect expansion", pe.Param.Value)
		}
	}
	name, sub := str, ""
	if i := strings.IndexByte(str, '['); i > 0 && strings.HasSuffix(str, "]") {
		name, sub = str[:i], str[i+1:len(str)-1]
	}
	if !syntax.ValidName(name) && !specialParam(name) {
		return p, internal.Fatalf("%s: invalid variable name", str)
	}
	var index syntax.ArithmExpr
	switch {
	case sub == "" && name != str: // like a[]
		return p, internal.Fatalf("%s: invalid variable name", str)
	case sub == "":
	case sub == "@":
		index = indexAt
	case sub == "*":
		index = indexStar
	default:
		if _, vr := e.Env.Get(name).Resolve(e.Env); vr.Kind == Associative {
			// The key of an associative array is taken as-is.
			index = &syntax.Word{Parts: []syntax.WordPart{&syntax.SglQuoted{Value: sub}}}
			break
		}
		index, err = e.parseArithm(sub)
		if err != nil {
			return p, internal.Fatalf("%s: bad array subscript", str)
		}
	}
	return e.lookupParam(pe, name, index), nil
}

// specialParam reports whether name is a positional or special parameter,
// such as 3, @, or ?.
func specialParam(name string) bool {
	if name == "" {
		return false
	}
	if strings.Trim(name, "0123456789") == "" {
		return true
	}
	return len(name) == 1 && strings.ContainsRune("@*#?-$!", rune(name[0]))
}

// The index words which $@ and $* behave like, for [expander.lookupParam].
var (
	indexAt   = &syntax.Word{Parts: []syntax.WordPart{&syntax.Lit{Value: "@"}}}
	indexStar = &syntax.Word{Parts: []syntax.WordPart{&syntax.Lit{Value: "*"}}}
)

// lookupParam implements [expander.resolveParam] for a parameter name.
func (e *expander) lookupParam(pe *syntax.ParamExp, name string, index syntax.ArithmExpr) param {
	p := param{name: name, index: index}
	switch name {
	case "":
		return p
	case "@":
		p.index = indexAt
	case "*":
		p.index = indexStar
	case "LINENO":
		// The environment may know the line of the current command, which is
		// not necessarily that of the expansion.
		if p.vr = e.Env.Get(name); !p.vr.IsSet() {
			line := uint64(pe.Pos().Line())
			p.vr = Variable{Set: true, Kind: String, Str: strconv.FormatUint(line, 10)}
		}
	}
	if p.vr.Kind == Unknown {
		p.vr = e.Env.Get(name)
	}
	if n, v := p.vr.Resolve(e.Env); n != "" {
		p.name, p.vr = n, v
	}
	return p
}

// UnsetParameterError is returned when a parameter expansion encounters an
// unset variable and [Config.NoUnset] has been set.
type UnsetParameterError struct {
	Node    *syntax.ParamExp
	Message string
}

func (u UnsetParameterError) Error() string {
	return fmt.Sprintf("%s: %s", u.Node.Param.Value, u.Message)
}

func overridingUnset(pe *syntax.ParamExp) bool {
	if pe.Exp == nil {
		return false
	}
	switch pe.Exp.Op {
	case syntax.AlternateUnset, syntax.AlternateUnsetOrNull,
		syntax.DefaultUnset, syntax.DefaultUnsetOrNull,
		syntax.ErrorUnset, syntax.ErrorUnsetOrNull,
		syntax.AssignUnset, syntax.AssignUnsetOrNull:
		return true
	}
	return false
}

// operandWord reports whether an expansion like ${x-word} or ${x:+word}
// results in the operator's word rather than the parameter's value,
// returning the word, which may be nil. A list like ${a[@]} is tested as a
// whole: it is set when it has any elements, and null when they join into
// an empty string. An element like ${a[i]} is replaced in p by its value,
// so that its subscript is not evaluated again.
func (e *expander) operandWord(pe *syntax.ParamExp, p *param) (*syntax.Word, bool, error) {
	if pe.Exp == nil || pe.Length || namesExp(pe) {
		return nil, false, nil
	}
	switch pe.Exp.Op {
	case syntax.AlternateUnset, syntax.AlternateUnsetOrNull,
		syntax.DefaultUnset, syntax.DefaultUnsetOrNull:
	default:
		return nil, false, nil
	}
	var set, null bool
	elems, star, isList, err := e.listElems(pe, *p)
	if err != nil {
		return nil, false, err
	}
	if isList {
		set = len(elems) > 0
		// Only the operators with a colon test for null.
		if op := pe.Exp.Op; op == syntax.AlternateUnsetOrNull || op == syntax.DefaultUnsetOrNull {
			null = e.joinsNull(elems, star)
		}
	} else {
		str, isSet, err := e.varInd(p.name, p.vr, p.index)
		if err != nil {
			return nil, false, err
		}
		set, null = isSet, str == ""
		p.vr, p.index = Variable{Set: isSet, Kind: String, Str: str}, nil
	}
	if testParamOp(pe.Exp.Op, set, null) != testArg {
		return nil, false, nil
	}
	return pe.Exp.Word, true, nil
}

// paramExp expands a parameter expansion, where quoted reports whether it is
// within double quotes or a here-document; see [expander.expArg].
func (e *expander) paramExp(pe *syntax.ParamExp, quoted bool) (string, error) {
	p, err := e.resolveParam(pe)
	if err != nil {
		return "", err
	}
	return e.paramExpResolved(pe, p, quoted)
}

// paramExpResolved implements [expander.paramExp] once the parameter has
// been resolved, so that a caller which already resolved it, such as
// [expander.wordFields], does not evaluate any subscript again.
func (e *expander) paramExpResolved(pe *syntax.ParamExp, p param, quoted bool) (string, error) {
	var err error
	name, index, vr := p.name, p.index, p.vr
	// "*" expansions like ${*}, ${arr[*]}, or ${!prefix*} join their
	// elements with the first IFS character; others use a space.
	star := nodeLit(index) == "*" || pe.Names == syntax.NamesPrefix
	if e.assignment && !star && assignJoinsIFS(pe, quoted) {
		star = e.ifs() != ""
	}
	join := func(elems []string) (string, error) { return e.joinElems(elems, star) }
	list := !pe.Length && (listIndex(index) || namesExp(pe))
	if e.NoUnset && !vr.IsSet() && !list && !overridingUnset(pe) {
		return "", UnsetParameterError{
			Node:    pe,
			Message: "unbound variable",
		}
	}

	var str string
	var set bool
	elems, _, isList, err := e.listElems(pe, p)
	if err != nil {
		return "", err
	}
	if isList {
		// Like Bash, a list is set when it has any elements,
		// so that ${a[@]-x} works on an empty array.
		set = len(elems) > 0
	} else {
		if pe.Length && index != nil && !listIndex(index) && vr.Kind == Indexed {
			// Unlike ${a[-9]}, ${#a[-9]} is an error.
			i, err := e.subscript(index)
			if err != nil {
				return "", err
			}
			abs, ok := internal.IndexedAbs(vr.List, vr.Indexes, i)
			if !ok {
				return "", internal.Fatalf("[%d]: bad array subscript", i)
			}
			str, set = vr.indexedVal(abs)
		} else if str, set, err = e.varInd(name, vr, index); err != nil {
			return "", err
		}
		// Like Bash, an unset element is unbound too,
		// except for ${#a[i]} and arithmetic like $((a[i])).
		arithElem := pe.Short && pe.Index != nil
		if e.NoUnset && !set && !pe.Length && !arithElem && !overridingUnset(pe) {
			return "", UnsetParameterError{Node: pe, Message: "unbound variable"}
		}
		if !listIndex(index) || vr.Kind != Unknown {
			// Other than an unset "${x[@]}", which is an empty list,
			// the single value is the only element.
			elems = []string{str}
		}
	}

	switch {
	case pe.Length:
		n := len(elems)
		if !listIndex(index) {
			n = e.chars.Count(str)
		} else if !isList && !set {
			n = 0 // declared without a value
		}
		return strconv.Itoa(n), nil
	case namesExp(pe):
		return join(e.listNames(pe, vr))
	case pe.Slice != nil:
		if !isList {
			if !set {
				return str, nil // the offset and length are not evaluated
			}
			return e.sliceString(pe, str)
		} // else, elems are already sliced
	case pe.Repl != nil:
		if !isList && !set {
			return "", nil // even if the pattern matches an empty string
		}
		elems, err := e.replaceElems(pe.Repl, elems)
		if err != nil {
			return "", err
		}
		return join(elems)
	case pe.Exp != nil:
		op := pe.Exp.Op
		if overridingUnset(pe) {
			// The word may have effects, so only expand it if it's used.
			null := e.joinsNull(elems, star)
			unused := testParamOp(op, set, null) == testKeep
			if op == syntax.AssignUnset || op == syntax.AssignUnsetOrNull {
				unused = !null || op == syntax.AssignUnset && set
			}
			if unused {
				break
			}
		}
		arg, err := e.expArg(pe.Exp, quoted)
		if err != nil {
			return "", err
		}
		switch op {
		case syntax.AlternateUnset, syntax.AlternateUnsetOrNull,
			syntax.DefaultUnset, syntax.DefaultUnsetOrNull,
			syntax.ErrorUnset, syntax.ErrorUnsetOrNull:
			switch testParamOp(op, set, e.joinsNull(elems, star)) {
			case testArg:
				return arg, nil
			case testFail:
				return "", UnsetParameterError{
					Node:    pe,
					Message: arg,
				}
			}
		case syntax.AssignUnset:
			if set {
				break
			}
			fallthrough
		case syntax.AssignUnsetOrNull:
			if e.joinsNull(elems, star) {
				if err := e.assignElem(name, vr, index, arg); err != nil {
					return "", err
				}
				if index == nil && (vr.Integer || vr.Lower || vr.Upper) {
					// Like Bash, the result is what was assigned.
					return e.Env.Get(name).String(), nil
				}
				return arg, nil
			}
		case syntax.RemSmallPrefix, syntax.RemLargePrefix,
			syntax.RemSmallSuffix, syntax.RemLargeSuffix:
			return join(e.removePatternElems(op, arg, elems))
		case syntax.UpperFirst, syntax.UpperAll,
			syntax.LowerFirst, syntax.LowerAll:
			if elems, err = e.caseConvElems(op, arg, elems); err != nil {
				return "", err
			}
			return join(elems)
		case syntax.OtherParamOps:
			if isList {
				// Joined into one word, like a "*" form.
				if elems, err = e.listParamOp(arg, p, elems, true); err != nil {
					return "", err
				}
				return join(elems)
			}
			return e.paramOp(arg, p, str, set)
		}
	}
	if isList {
		// Only join the elements when the result uses them as a whole,
		// as they may be too large.
		return join(elems)
	}
	return str, nil
}

// assignJoinsIFS reports whether the value of an assignment like x=${a[@]#b}
// joins the elements like "*" does, which in Bash depends on the operator.
func assignJoinsIFS(pe *syntax.ParamExp, quoted bool) bool {
	if pe.Exp != nil {
		switch pe.Exp.Op {
		case syntax.RemSmallPrefix, syntax.RemLargePrefix, syntax.RemSmallSuffix, syntax.RemLargeSuffix, syntax.OtherParamOps:
			return true
		}
		return quoted && !overridingUnset(pe)
	}
	return pe.Names != 0 || quoted && (pe.Slice != nil || pe.Repl != nil || pe.Excl)
}

// extGlobMode returns the mode for patterns in expansions.
func extGlobMode(extGlob bool) pattern.Mode {
	if extGlob {
		return pattern.ExtendedOperators
	}
	return 0
}

func removePattern(str, pat string, fromEnd, shortest, extGlob bool) string {
	if simple, ok := pattern.ParseSimple(pat); ok {
		trim := simple.TrimPrefix
		if fromEnd {
			trim = simple.TrimSuffix
		}
		if res, ok := trim(str, shortest); ok {
			return res
		}
	}
	p := internal.CompilePattern(pat, extGlobMode(extGlob))
	if fromEnd {
		return str[:len(str)-max(p.Suffix(str, shortest), 0)]
	}
	return str[max(p.Prefix(str, shortest), 0):]
}

// The helpers below never modify elems in place, as it may alias a
// variable's list of elements.

// perElemOps applies pattern removal, replacement, or case conversion to
// each element, given the expanded operand of pe.Exp if any, leaving them
// unchanged for any whole-expansion operator.
func (e *expander) perElemOps(pe *syntax.ParamExp, arg string, elems []string) ([]string, error) {
	switch {
	case pe.Repl != nil:
		return e.replaceElems(pe.Repl, elems)
	case pe.Exp != nil:
		switch op := pe.Exp.Op; op {
		case syntax.RemSmallPrefix, syntax.RemLargePrefix,
			syntax.RemSmallSuffix, syntax.RemLargeSuffix:
			return e.removePatternElems(op, arg, elems), nil
		case syntax.UpperFirst, syntax.UpperAll,
			syntax.LowerFirst, syntax.LowerAll:
			return e.caseConvElems(op, arg, elems)
		}
	}
	return elems, nil
}

// paramOp applies a ${var@op} operator to str, the single value of p,
// where set reports whether the value is set.
func (e *expander) paramOp(op string, p param, str string, set bool) (string, error) {
	switch op {
	case "Q", "K", "k": // [expander.listParamOp] lists the keys of arrays
		if !set {
			return "", nil // like Bash, an unset value is not quoted
		}
		str = strings.ReplaceAll(str, "\x00", "") // which Bash can't have in strings
		if NeedsAnsiCQuote(str) {
			return string(AppendAnsiCQuote(nil, str)), nil
		}
		return "'" + strings.ReplaceAll(str, "'", `'\''`) + "'", nil
	case "E":
		return e.ansiCQuoted(str), nil
	case "P":
		return e.prompt(str)
	case "U":
		return convertCase(syntax.UpperAll, str, nil), nil
	case "u":
		return convertCase(syntax.UpperFirst, str, nil), nil
	case "L":
		return convertCase(syntax.LowerAll, str, nil), nil
	case "a", "A":
		if specialParam(p.name) {
			// Like Bash; these have no attributes.
			return "", nil
		}
		flags := p.vr.Flags()
		if op == "a" {
			return flags, nil
		}
		// A declare command which recreates the variable, quoted like @Q.
		quoted, err := e.paramOp("Q", p, str, true)
		if err != nil {
			return "", err
		}
		switch {
		case !set && flags == "":
			return "", nil
		case !set:
			return fmt.Sprintf("declare -%s %s", flags, p.name), nil
		case flags == "":
			return fmt.Sprintf("%s=%s", p.name, quoted), nil
		default:
			return fmt.Sprintf("declare -%s %s=%s", flags, p.name, quoted), nil
		}
	}
	panic(fmt.Sprintf("unexpected @%s param expansion", op))
}

// listParamOp applies a ${var@op} operator to a list like ${a[@]} or $@,
// returning its words. @A gives a set or declare command, as one word with
// join; unlike Bash, its words are not split on IFS.
func (e *expander) listParamOp(op string, p param, elems []string, join bool) ([]string, error) {
	positional := specialParam(p.name)
	var words []string
	switch {
	case op == "A" && positional:
		if len(elems) == 0 {
			return []string{}, nil
		}
		quoted, err := mapElems(elems, func(elem string) (string, error) {
			return e.paramOp("Q", p, elem, true)
		})
		if err != nil {
			return nil, err
		}
		words = append([]string{"set", "--"}, quoted...)
	case op == "A":
		words = []string{"declare", "-" + p.vr.Flags(), p.name}
		if p.vr.IsSet() {
			list, err := arrayAssign(p.vr)
			if err != nil {
				return nil, err
			}
			words[2] += "=" + list
		}
	case op == "k" && !positional:
		return arrayPairs(p.vr), nil
	case op == "K" && !positional:
		// One word with the keys and quoted values.
		if words = arrayPairs(p.vr); len(words) == 0 {
			return words, nil
		}
		quotePairs(p.vr, words)
		if p.vr.Kind == Associative {
			words = append(words, "") // for a space at the end, like bash
		}
		join = true
	default:
		return mapElems(elems, func(elem string) (string, error) {
			return e.paramOp(op, p, elem, true)
		})
	}
	if join {
		joined, err := joinLimited(words, " ")
		return []string{joined}, err
	}
	return words, nil
}

// arrayPairs returns the keys and values of an array, interleaved.
func arrayPairs(vr Variable) []string {
	var keys, vals []string
	if vr.Kind == Associative {
		keys, vals = vr.assocKeys(), vr.assocVals()
	} else {
		keys, vals = vr.indexedKeys(), vr.List
	}
	pairs := make([]string, 0, 2*len(keys))
	for i, key := range keys {
		pairs = append(pairs, key, vals[i])
	}
	return pairs
}

// arrayAssign returns a list like ([0]="x" [1]="y") which recreates an array.
func arrayAssign(vr Variable) (string, error) {
	pairs := arrayPairs(vr)
	quotePairs(vr, pairs)
	elems := make([]string, 0, len(pairs)/2+1)
	for i := 0; i < len(pairs); i += 2 {
		elems = append(elems, "["+pairs[i]+"]="+pairs[i+1])
	}
	if vr.Kind == Associative && len(elems) > 0 {
		elems = append(elems, "") // for a space at the end, like bash
	}
	joined, err := joinLimited(elems, " ")
	return "(" + joined + ")", err
}

// quotePairs quotes the results of [arrayPairs] like bash's declare -p.
func quotePairs(vr Variable, pairs []string) {
	for i, str := range pairs {
		if i%2 == 1 || vr.Kind == Associative && !plainKey(str) {
			pairs[i] = dblQuote(str)
		}
	}
}

// plainKey reports whether the key of an associative array needs no quotes.
func plainKey(key string) bool {
	return key != "" && key != "@" && key != "*" && !strings.ContainsFunc(key, func(r rune) bool {
		return r <= ' ' || r >= 0x7f || strings.ContainsRune("\"$`'\\|&;()<>!{}*[]?^#~=,", r)
	})
}

// dblQuote quotes a string with double quotes, or $'...' if it has characters
// which can't be printed.
func dblQuote(str string) string {
	if NeedsAnsiCQuote(str) {
		return string(AppendAnsiCQuote(nil, str))
	}
	if strings.ContainsAny(str, "\\\"$`") {
		str = dblQuoter.Replace(str)
	}
	return `"` + str + `"`
}

var dblQuoter = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`")

// expArg expands the operand of a parameter expansion operator, such as
// the word in ${x:-word} or the pattern in ${x#pattern}. Like in Bash, when
// quoted reports that the expansion is within double quotes or a
// here-document, an operand word follows the rules of double quotes, so
// that only a backslash before a special character is removed. A pattern
// keeps its quoted characters escaped.
func (e *expander) expArg(exp *syntax.Expansion, quoted bool) (string, error) {
	switch exp.Op {
	case syntax.RemSmallPrefix, syntax.RemLargePrefix,
		syntax.RemSmallSuffix, syntax.RemLargeSuffix,
		syntax.UpperFirst, syntax.UpperAll,
		syntax.LowerFirst, syntax.LowerAll:
		return e.pattern(exp.Word)
	}
	if !quoted || exp.Word == nil {
		return e.literal(exp.Word)
	}
	field, err := e.wordField(exp.Word.Parts, quoteOperand, false)
	if err != nil {
		return "", err
	}
	return e.fieldJoin(field)
}

// replaceElems applies a ${var/pattern/repl} replacement to each element.
func (e *expander) replaceElems(repl *syntax.Replace, elems []string) ([]string, error) {
	rp, err := e.replacer(repl)
	if err != nil || rp == nil {
		return elems, err
	}
	with, err := e.replacement(repl.With)
	if err != nil {
		return nil, err
	}
	return mapElems(elems, func(elem string) (string, error) { return rp.replace(elem, with) })
}

// Replacer implements ${var/pattern/string}.
type Replacer struct {
	lit    string // what to replace, unless there is a pattern
	pat    *pattern.Pattern
	star   bool // whether the pattern starts with "*"
	anchor byte // '#' or '%' if only the start or end is replaced
	all    bool
}

// replacer expands the pattern of ${var/pattern/string}. The result is nil if
// it never replaces anything.
func (e *expander) replacer(repl *syntax.Replace) (*Replacer, error) {
	if repl.Orig == nil {
		return nil, nil
	}
	field, err := e.wordField(repl.Orig.Parts, quoteNone, false)
	if err != nil {
		return nil, err
	}
	rp := &Replacer{all: repl.All}
	// Only a single replacement may be anchored; with //, Bash treats
	// a leading '#' or '%' as part of the pattern.
	if !repl.All {
		rp.anchor = cutAnchor(field)
	}
	orig, err := e.patternField(field)
	if err != nil {
		return nil, err
	}
	if orig == "" && rp.anchor == 0 {
		return nil, nil
	}
	mode := extGlobMode(e.ExtGlob)
	if e.NoCaseMatch {
		mode |= pattern.NoGlobCase
	} else if simple, ok := pattern.ParseSimple(orig); ok {
		if rp.lit, ok = simple.Literal(); ok {
			return rp, nil
		}
	}
	rp.pat, rp.star = internal.CompilePattern(orig, mode), strings.HasPrefix(orig, "*")
	if !rp.pat.Replaces() {
		return nil, nil
	}
	return rp, nil
}

// replace replaces what the pattern matches in str, given the parts of the new
// string around each place which stands for the matching text.
func (rp *Replacer) replace(str string, with []string) (string, error) {
	if rp.pat == nil {
		return replaceLiteral(str, rp.lit, strings.Join(with, rp.lit), rp.anchor, rp.all)
	}
	if str == "" && !rp.star && rp.anchor != '%' {
		return "", nil // like in Bash, even for a pattern like ?(x)
	}
	switch rp.anchor {
	case '#':
		if n := rp.pat.Prefix(str, false); n >= 0 {
			return strings.Join(with, str[:n]) + str[n:], nil
		}
		return str, nil
	case '%':
		if n := rp.pat.Suffix(str, false); n >= 0 {
			rest, match := str[:len(str)-n], str[len(str)-n:]
			return rest + strings.Join(with, match), nil
		}
		return str, nil
	}
	var sb strings.Builder
	last := 0 // the end of the previous match
	rp.pat.Each(str, func(start, end int) bool {
		if sb.Len() == 0 && rp.all {
			sb.Grow(len(str))
		}
		sb.WriteString(str[last:start])
		for i, s := range with {
			if i > 0 {
				sb.WriteString(str[start:end])
			}
			sb.WriteString(s)
		}
		last = end
		return rp.all && sb.Len() <= internal.MaxExpandSize
	})
	if sb.Len()+len(str)-last > internal.MaxExpandSize {
		return "", errTooLarge
	}
	if last == 0 && sb.Len() == 0 {
		return str, nil
	}
	sb.WriteString(str[last:])
	return sb.String(), nil
}

// replacement expands the string in ${var/pattern/string} into the parts
// around each unquoted "&", which stands for the text that the pattern matched.
func (e *expander) replacement(word *syntax.Word) ([]string, error) {
	if word == nil {
		return []string{""}, nil
	}
	if !e.PatsubReplacement {
		str, err := e.literal(word)
		return []string{str}, err
	}
	field, err := e.wordField(word.Parts, quoteNone, false)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(field, func(part fieldPart) bool {
		return part.quote == quoteNone && strings.ContainsAny(part.val, `&\`)
	}) {
		str, err := e.fieldJoin(field)
		return []string{str}, err
	}
	var with []string
	var sb strings.Builder
	for _, part := range field {
		if part.quote != quoteNone {
			sb.WriteString(part.val)
			continue
		}
		for i := 0; i < len(part.val); i++ {
			switch c := part.val[i]; {
			case c == '&':
				with = append(with, sb.String())
				sb.Reset()
				continue
			case c == '\\' && i+1 < len(part.val) && (part.val[i+1] == '&' || part.val[i+1] == '\\'):
				i++
			}
			sb.WriteByte(part.val[i])
		}
	}
	return append(with, sb.String()), nil
}

// replaceLiteral replaces lit with another string, in all places or else in
// the first one, which an anchor of '#' or '%' requires to be the start or
// end of the string.
func replaceLiteral(str, lit, with string, anchor byte, all bool) (string, error) {
	if all && lit != "" {
		if n := strings.Count(str, lit); n > 0 &&
			len(str)+n*(len(with)-len(lit)) > internal.MaxExpandSize {
			return "", errTooLarge
		}
		return strings.ReplaceAll(str, lit, with), nil
	}
	switch anchor {
	case '#':
		if rest, ok := strings.CutPrefix(str, lit); ok {
			return with + rest, nil
		}
	case '%':
		if rest, ok := strings.CutSuffix(str, lit); ok {
			return rest + with, nil
		}
	default:
		return strings.Replace(str, lit, with, 1), nil
	}
	return str, nil
}

// cutAnchor removes and returns the first byte of an expanded pattern
// if it is an unquoted '#' or '%', as in ${var/#pattern/string}.
func cutAnchor(field []fieldPart) byte {
	for i, part := range field {
		if part.val == "" {
			continue
		}
		if b := part.val[0]; part.quote == quoteNone && (b == '#' || b == '%') {
			field[i].val = part.val[1:]
			return b
		}
		break
	}
	return 0
}

// removePatternElems applies a pattern removal operator to each element.
// Unlike [mapElems], it needs no size limit, as each result is a substring.
func (e *expander) removePatternElems(op syntax.ParExpOperator, arg string, elems []string) []string {
	suffix := op == syntax.RemSmallSuffix || op == syntax.RemLargeSuffix
	small := op == syntax.RemSmallPrefix || op == syntax.RemSmallSuffix
	out := make([]string, len(elems))
	for i, elem := range elems {
		out[i] = removePattern(elem, arg, suffix, small, e.ExtGlob)
	}
	return out
}

// mapElems applies fn to each element, failing once the results would
// exceed [internal.MaxExpandSize] in total, as the elements may all share
// one large string which fn copies.
func mapElems(elems []string, fn func(string) (string, error)) ([]string, error) {
	out := make([]string, len(elems))
	size := 0
	for i, elem := range elems {
		s, err := fn(elem)
		if err != nil {
			return nil, err
		}
		if size += len(s); size > internal.MaxExpandSize {
			return nil, errTooLarge
		}
		out[i] = s
	}
	return out, nil
}

// caseConvElems applies a case conversion operator to each element.
func (e *expander) caseConvElems(op syntax.ParExpOperator, arg string, elems []string) ([]string, error) {
	var p *pattern.Pattern
	if arg != "" { // an empty pattern matches any character, like '?'
		p = internal.CompilePattern(arg, extGlobMode(e.ExtGlob))
	}
	return mapElems(elems, func(elem string) (string, error) {
		return convertCase(op, elem, p), nil
	})
}

// convertCase applies a case conversion operator to the characters which
// match the pattern, if any.
func convertCase(op syntax.ParExpOperator, str string, p *pattern.Pattern) string {
	upper := op == syntax.UpperFirst || op == syntax.UpperAll
	all := op == syntax.UpperAll || op == syntax.LowerAll
	convert := func(r rune) rune {
		switch {
		case r < utf8.RuneSelf:
			if upper && 'a' <= r && r <= 'z' {
				return r - ('a' - 'A')
			} else if !upper && 'A' <= r && r <= 'Z' {
				return r + ('a' - 'A')
			}
			return r
		case upper:
			return unicode.ToUpper(r)
		default:
			return unicode.ToLower(r)
		}
	}
	// The string often stays the same, at least up to some character.
	start, size := 0, 0
	var r, to rune
	for ; start < len(str); start += size {
		r, size = utf8.DecodeRuneInString(str[start:])
		if to = convert(r); to != r && (p == nil || p.Match(str[start:start+size])) {
			break
		}
		if !all {
			return str // only the first character is considered
		}
	}
	if start == len(str) {
		return str
	}
	buf := make([]byte, 0, len(str)+utf8.UTFMax)
	buf = append(buf, str[:start]...)
	buf = utf8.AppendRune(buf, to)
	start += size
	if !all {
		return string(append(buf, str[start:]...))
	}
	for ; start < len(str); start += size {
		r, size = utf8.DecodeRuneInString(str[start:])
		if to = convert(r); to != r && (p == nil || p.Match(str[start:start+size])) {
			buf = utf8.AppendRune(buf, to)
		} else {
			buf = append(buf, str[start:start+size]...) // maybe not valid UTF-8
		}
	}
	return string(buf)
}

// varInd expands an indexed variable expansion like ${a[i]}, also reporting
// whether the resulting element is set, which may be false for missing array
// elements such as the holes in a sparse array.
func (e *expander) varInd(name string, vr Variable, idx syntax.ArithmExpr) (string, bool, error) {
	if idx == nil {
		switch vr.Kind {
		case Indexed:
			// A bare $a is the element at index zero, which may be unset.
			str, ok := vr.indexedVal(0)
			return str, ok, nil
		case Associative:
			str, ok := vr.Map["0"]
			return str, ok, nil
		}
		return vr.String(), vr.IsSet(), nil
	}
	switch vr.Kind {
	case Unknown, String, Indexed:
		if listIndex(idx) {
			if vr.Kind == Indexed {
				return strings.Join(vr.List, " "), vr.IsSet(), nil
			}
			return vr.Str, vr.IsSet(), nil
		}
		i, err := e.subscript(idx)
		if err != nil {
			return "", false, err
		}
		if _, ok := idx.(*syntax.Word); !ok && vr.Kind == Indexed {
			// The subscript may have changed the array, like ${a[a[1]=2]}.
			if _, now := e.Env.Get(name).Resolve(e.Env); now.Kind == Indexed {
				vr = now
			}
		}
		if vr.Kind != Indexed {
			if i == 0 {
				return vr.Str, vr.IsSet(), nil
			}
			if i < 0 {
				e.arithmWarn("%s: bad array subscript", name)
			}
			return "", false, nil
		}
		i, ok := internal.IndexedAbs(vr.List, vr.Indexes, i)
		if !ok {
			e.arithmWarn("%s: bad array subscript", name)
			return "", false, nil
		}
		if str, ok := vr.indexedVal(i); ok {
			return str, true, nil
		}
	case Associative:
		val, err := e.assocKey(idx)
		if err != nil {
			return "", false, err
		}
		if val == "" {
			e.arithmWarn("%s: bad array subscript", name)
			return "", false, nil
		}
		str, ok := vr.Map[val]
		return str, ok, nil
	}
	return "", false, nil
}

// assignElem assigns a variable via an expansion like ${a=val} or
// ${a[i]=val}, setting a single element when the variable is an array or is
// indexed, like Bash. ${a[i]=val} on a whole scalar converts it to an array.
func (e *expander) assignElem(name string, vr Variable, idx syntax.ArithmExpr, val string) error {
	if specialParam(name) {
		return internal.Fatalf("$%s: cannot assign in this way", name)
	}
	if _, ok := e.Env.(WriteEnviron); !ok {
		return fmt.Errorf("environment is read-only")
	}
	if listIndex(idx) && vr.Kind != Associative {
		return internal.Fatalf("%s[%s]: bad array subscript", name, nodeLit(idx))
	}
	if idx == nil && vr.Kind != Indexed && vr.Kind != Associative {
		// A plain scalar assignment like ${x=val}.
		return e.envSet(name, val)
	}
	i, key := 0, "0"
	if idx != nil {
		var err error
		if listIndex(idx) {
			key = nodeLit(idx) // an actual key here
		} else if vr.Kind == Associative {
			key, err = e.assocKey(idx)
		} else {
			i, err = e.subscript(idx)
		}
		if err != nil {
			return err
		}
	}
	if vr.Kind == Associative && key == "" {
		return internal.Fatalf("%s[%s]: bad array subscript", name, nodeSource(idx))
	}
	err := e.setElem(name, vr, i, key, val)
	if errors.Is(err, errNegativeIndex) {
		err = internal.Fatalf("%s[%s]: bad array subscript", name, nodeSource(idx))
	}
	return err
}

// nodeSource returns the source of a node, for errors.
func nodeSource(node syntax.Node) string {
	var sb strings.Builder
	if err := syntax.NewPrinter().Print(&sb, node); err != nil {
		return ""
	}
	return sb.String()
}

var errNegativeIndex = errors.New("negative array index")

// setElem assigns the element with the given key, if vr is an associative
// array, or else index.
func (e *expander) setElem(name string, vr Variable, i int, key, val string) error {
	wenv, ok := e.Env.(WriteEnviron)
	if !ok {
		return fmt.Errorf("environment is read-only")
	}
	if name == "IFS" {
		e.ifs() // setting an element only affects later expansions
	}
	switch vr.Kind {
	case Associative:
		if es, ok := wenv.(internal.ElemSetter); ok && es.SetElem(name, true, 0, key, val) {
			return nil
		}
		vr.Map = maps.Clone(vr.Map)
		if vr.Map == nil {
			vr.Map = make(map[string]string, 1)
		}
		vr.Map[key] = val
	default: // assign a single indexed element
		list, indexes := vr.List, vr.Indexes
		if vr.Kind == String && vr.IsSet() {
			list, indexes = []string{vr.Str}, nil
		}
		if i, ok = internal.IndexedAbs(list, indexes, i); !ok {
			return errNegativeIndex
		}
		if es, ok := wenv.(internal.ElemSetter); ok && es.SetElem(name, false, i, "", val) {
			return nil
		}
		list, indexes = internal.SetIndexedElem(slices.Clone(list), slices.Clone(indexes), i, val)
		vr.Kind, vr.Str, vr.List, vr.Indexes = Indexed, "", list, indexes
	}
	vr.Set = true
	return wenv.Set(name, vr)
}

// sliceString applies ${var:offset:length} slicing to a single value,
// in characters rather than bytes.
func (e *expander) sliceString(pe *syntax.ParamExp, str string) (string, error) {
	size := e.chars.Count(str)
	offset := 0
	if pe.Slice.Offset != nil {
		n, err := e.arithmExp(sliceName(pe), pe.Slice.Offset)
		if err != nil {
			return "", err
		}
		if n < 0 {
			n += size
		}
		if n < 0 || n > size {
			return "", nil // like Bash, the length is not evaluated
		}
		offset = n
	}
	end := size
	if pe.Slice.Length != nil {
		n, err := e.arithmExp(sliceName(pe), pe.Slice.Length)
		if err != nil {
			return "", err
		}
		if n >= 0 {
			end = offset + min(n, size-offset)
		} else if end += n; end < offset {
			return "", negativeSliceError(n)
		}
	}
	return e.chars.Slice(str, offset, end), nil
}

// sliceName returns the parameter of a slice like ${a[@]:1}, as errors show it.
func sliceName(pe *syntax.ParamExp) string {
	if pe.Param == nil {
		return ""
	}
	if pe.Index != nil {
		return pe.Param.Value + "[" + nodeLit(pe.Index) + "]"
	}
	return pe.Param.Value
}

func (e *expander) namesByPrefix(prefix string) []string {
	// Later occurrences of a name take priority, as documented by [Environ.Each].
	// Like Bash, only list variables with a value, and do not let a local
	// variable without a value hide an outer variable.
	names := make(map[string]bool)
	for name, vr := range e.Env.Each {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		if vr.IsSet() {
			names[name] = true
		} else if !vr.Local {
			delete(names, name)
		}
	}
	return slices.Sorted(maps.Keys(names))
}
