package interp

import (
	"context"

	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/internal"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// quickLocal runs a command like local x=$1 y=z, declaring new variables, as
// most functions start with one. It reports false, having done nothing, for
// others, which [Runner.otherCmd] runs. Both must behave the same.
func (r *Runner) quickLocal(ctx context.Context, cm *syntax.DeclClause) bool {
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
	for _, as := range cm.Args {
		if r.stop(ctx) {
			return true
		}
		name := as.Name.Value
		vr := expand.Variable{Set: true, Exported: r.lookupVar(name).Exported, Kind: expand.String}
		exiting := r.exit.exiting
		vr.Str = r.assignWord(as.Value)
		if r.exit.exiting && !exiting {
			r.exit.code = 1
			continue
		}
		if len(vr.Str) > internal.MaxExpandSize {
			r.expandErr(internal.Fatalf("%s: value would exceed %d bytes", name, internal.MaxExpandSize))
			r.exit.code = 1
			continue
		}
		if r.varErr(r.setVarIn(name, vr, declLocal)) != nil {
			r.exit.code = 1
		}
	}
	return true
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
		res, ok := quickTest(args)
		if res {
			return 0, ok
		}
		return 1, ok
	case "echo":
		if len(args) > 0 && len(args[0]) > 0 && args[0][0] == '-' {
			return 0, false // may be a flag
		}
		r.echo(args, true)
		return 0, true
	}
	return 0, false
}

// echo writes arguments with a single call, so that other output can't end
// up in the middle.
func (r *Runner) echo(args []string, newline bool) {
	size := len(args)
	for _, arg := range args {
		size += len(arg)
	}
	buf := make([]byte, 0, size+1)
	for i, arg := range args {
		if i > 0 {
			buf = append(buf, ' ')
		}
		buf = append(buf, arg...)
	}
	if newline {
		buf = append(buf, '\n')
	}
	if len(buf) > 0 {
		_, err := r.stdout.Write(buf)
		r.checkPipe(err)
	}
}

// quickTest decides comparisons and string checks like [ "$x" = y ],
// reporting false as ok for all other tests, including invalid ones.
func quickTest(args []string) (res, ok bool) {
	switch len(args) {
	case 2:
		switch args[0] {
		case "-n":
			return args[1] != "", true
		case "-z":
			return args[1] == "", true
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
		default:
			return false, false
		}
		if !classicInt(x) || !classicInt(y) {
			return false, false
		}
		m, n := atoi(x), atoi(y)
		switch op {
		case syntax.TsEql:
			return m == n, true
		case syntax.TsNeq:
			return m != n, true
		case syntax.TsLeq:
			return m <= n, true
		case syntax.TsGeq:
			return m >= n, true
		case syntax.TsLss:
			return m < n, true
		case syntax.TsGtr:
			return m > n, true
		}
	}
	return false, false
}
