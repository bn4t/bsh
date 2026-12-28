package interp

import (
	"hash/maphash"
	"strings"

	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/internal"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// quickLocal runs a command like local x=$1 y=z, declaring new variables, as
// most functions start with one. It reports false, having done nothing, for
// others, which [Runner.otherCmd] runs. Both must behave the same.
func (r *Runner) quickLocal(cm *syntax.DeclClause) bool {
	if cm.Variant.Value != "local" || !r.inFunc || len(cm.Assigns) > 0 || len(cm.Args) == 0 || r.writeEnv.kind != scopeFunc {
		return false
	}
	for i, as := range cm.Args {
		if as.Name == nil || as.Naked || as.Append || as.Index != nil || as.Array != nil || as.Value == nil {
			return false
		}
		name := as.Name.Value
		if !syntax.ValidName(name) || !plainName(name) && dynamicVar(name) || r.lookupVar(name).ReadOnly {
			return false
		}
		if _, ok := r.writeEnv.held(name); ok {
			return false
		}
		for _, prev := range cm.Args[:i] {
			if prev.Name.Value == name {
				return false // declared twice
			}
		}
	}
	// Like in Bash, all values are expanded before any is assigned.
	var buf [4]string
	values := buf[:0]
	for _, as := range cm.Args {
		exiting := r.exit.exiting
		val := r.assignWord(as.Value)
		if r.exit.exiting && !exiting {
			r.exit.code = 1
			return true
		}
		if len(val) > internal.MaxExpandSize {
			r.expandErr(internal.Fatalf("%s: value would exceed %d bytes", as.Name.Value, internal.MaxExpandSize))
			r.exit.code = 1
			return true
		}
		values = append(values, val)
	}
	for i, as := range cm.Args {
		name := as.Name.Value
		vr := expand.Variable{Set: true, Exported: r.lookupVar(name).Exported, Kind: expand.String, Str: values[i]}
		if r.varErr(r.setVarIn(name, vr, declLocal)) != nil {
			r.exit.code = 1
		}
	}
	return true
}

// evalCache holds the code which eval and aliases ran recently, as loops tend
// to run the same few commands over and over.
type evalCache struct {
	parser  *syntax.Parser
	entries [32]evalEntry // by hash of src
}

type evalEntry struct {
	src  string
	line uint
	file *syntax.File
}

// maxEvalCached is the size of code up to which it is kept.
const maxEvalCached = 4096

var evalSeed = maphash.MakeSeed()

// parseCode parses code given as a string. Like in bash, its lines count from
// the current one.
func (r *Runner) parseCode(src string) (*syntax.File, error) {
	if r.evals == nil {
		r.evals = &evalCache{parser: newParser()}
	}
	c := r.evals
	entry := &c.entries[maphash.String(evalSeed, src)%uint64(len(c.entries))]
	if entry.file != nil && entry.src == src && entry.line == r.line {
		return entry.file, nil
	}
	syntax.StartLine(r.line)(c.parser)
	file, err := c.parser.Parse(strings.NewReader(src), "")
	if err == nil && len(src) <= maxEvalCached {
		*entry = evalEntry{src: src, line: r.line, file: file}
	}
	return file, err
}

// quickBuiltin runs a few builtins which loops tend to call the most, as
// [Runner.builtin] takes a while to get to any of them. It reports false,
// having done nothing, for other builtins or arguments.
// Both must behave the same.
func (r *Runner) quickBuiltin(name string, args []string) (code uint8, ok bool) {
	switch name {
	case ":", "true", "false", "[", "test", "echo":
		if r.customBuiltins[name] != nil {
			return 0, false
		}
	}
	switch name {
	case ":", "true":
		return 0, true
	case "false":
		return 1, true
	case "[":
		if len(args) == 0 || args[len(args)-1] != "]" {
			return 0, false
		}
		args = args[:len(args)-1]
		fallthrough
	case "test":
		res, ok := r.quickTest(args)
		if res {
			return 0, ok
		}
		return 1, ok
	case "echo":
		r.echo(args)
		return 0, true
	}
	return 0, false
}

// quickTest decides the most common tests like [ "$x" = y ] and [ -f x ],
// reporting false as ok for all others, including invalid ones.
func (r *Runner) quickTest(args []string) (res, ok bool) {
	switch len(args) {
	case 1:
		return args[0] != "", true
	case 2:
		switch op := testUnaryOp(args[0]); op {
		case syntax.TsNempStr:
			return args[1] != "", true
		case syntax.TsEmpStr:
			return args[1] == "", true
		case illegalTok, syntax.TsParen, syntax.TsNot, syntax.TsFdTerm, syntax.TsOptSet, syntax.TsVarSet, syntax.TsRefVar:
		default:
			return r.quickFileTest(op, args[1])
		}
	case 3:
		x, y := args[0], args[2]
		op := testBinaryOp(args[1])
		switch op {
		case syntax.TsMatchShort, syntax.TsMatch:
			return x == y, true
		case syntax.TsNoMatch:
			return x != y, true
		case syntax.TsEql, syntax.TsNeq, syntax.TsLeq, syntax.TsGeq, syntax.TsLss, syntax.TsGtr:
			m, ok := testInt(x)
			n, ok2 := testInt(y)
			if ok && ok2 {
				return compareInts(op, m, n), true
			}
		case illegalTok:
			if x == "!" && args[1] != "(" && args[1] != "!" {
				res, ok := r.quickTest(args[1:])
				return !res, ok
			}
		}
	}
	return false, false
}
