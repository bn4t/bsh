// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp

import (
	"strings"

	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// getopts is how far the getopts builtin got in its arguments. Like in Bash,
// it follows OPTIND only when that is assigned to, and a function which has an
// OPTIND of its own doesn't affect its caller; see [Runner.callFunc].
type getopts struct {
	argidx  int // the argument, being OPTIND-1
	charidx int // the next option within it, or zero at its start
}

// resetGetopts continues at the argument which OPTIND was set to.
func (r *Runner) resetGetopts() {
	n := atoi(r.writeEnv.Get("OPTIND").String())
	r.optState = getopts{argidx: int(max(n, 1)) - 1}
}

// getoptsEnd is the result of [getopts.next] after the last option.
const getoptsEnd = 0

// next returns the next option, which is '?' if it isn't one of those in
// optstr, and ':' if its argument is missing. optarg is the option's argument,
// if it takes one, or else the option which '?' or ':' stand for. Like in Bash,
// options are single bytes.
func (g *getopts) next(optstr string, args []string) (opt byte, optarg string, hasArg bool) {
	if g.argidx >= len(args) {
		*g = getopts{argidx: len(args)}
		return getoptsEnd, "", false
	}
	arg := args[g.argidx]
	if g.charidx == 0 || g.charidx >= len(arg) { // the latter if args changed
		g.charidx = 0
		if arg == "--" {
			g.argidx++
			return getoptsEnd, "", false
		}
		if len(arg) < 2 || arg[0] != '-' {
			return getoptsEnd, "", false
		}
		g.charidx = 1
	}
	opt = arg[g.charidx]
	name := arg[g.charidx : g.charidx+1]
	g.charidx++
	rest := arg[g.charidx:]
	if rest == "" {
		*g = getopts{argidx: g.argidx + 1}
	}

	i := strings.IndexByte(optstr, opt)
	if i < 0 || opt == ':' {
		return '?', name, true
	}
	if !strings.HasPrefix(optstr[i+1:], ":") {
		return opt, "", false
	}
	switch {
	case rest != "": // like -bval
		*g = getopts{argidx: g.argidx + 1}
		return opt, rest, true
	case g.argidx < len(args): // the argument which follows
		g.argidx++
		return opt, args[g.argidx-1], true
	}
	return ':', name, true
}

// getoptsBuiltin implements getopts optstring name [arg ...].
func (r *Runner) getoptsBuiltin(args []string) (exit exitStatus) {
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	} else if len(args) > 0 && len(args[0]) > 1 && args[0][0] == '-' {
		return r.badOption("getopts", args[0][:2])
	}
	if len(args) < 2 {
		r.usage("getopts")
		exit.code = 2
		return exit
	}
	optstr, name := args[0], args[1]
	if args = args[2:]; len(args) == 0 {
		args = r.Params
	}
	exit.code = r.getopts(optstr, name, args)
	return exit
}

// getopts gets the next option, storing it in the variable called name.
func (r *Runner) getopts(optstr, name string, args []string) (status uint8) {
	opt, optarg, hasArg := r.optState.next(optstr, args)

	state := r.optState
	if _, vr := r.writeEnv.owned("OPTIND"); vr != nil && vr.Kind == expand.String && !r.opts[optAllExport] {
		vr.setNum(int64(state.argidx) + 1)
	} else {
		r.setVarString("OPTIND", formatInt(int64(state.argidx)+1))
		r.optState = state // which assigning to OPTIND resets
	}

	optstr, silent := strings.CutPrefix(optstr, ":")
	val := "?"
	switch opt {
	case getoptsEnd:
		status = 1
	case '?', ':':
		if silent {
			val = string(rune(opt))
			break
		}
		hasArg = false
		if s := r.envGet("OPTERR"); s != "" && atoi(s) == 0 {
			break
		}
		msg := "illegal option"
		if opt == ':' {
			msg = "option requires an argument"
		}
		prefix := ""
		if r.errPrefixes {
			prefix = r.errName() + ": "
		}
		r.syncIO()
		r.notef("%s%s -- %s\n", prefix, msg, optarg)
	default:
		val = string([]byte{opt})
	}
	if hasArg {
		r.setOptVar("OPTARG", optarg)
	} else if r.writeEnv.Get("OPTARG").Declared() {
		r.delVar("OPTARG")
	}
	if !syntax.ValidName(name) {
		return r.invalidIdent("getopts", name)
	}
	if r.setOptVar(name, val) != nil && status == 0 {
		return 2
	}
	return status
}

// setOptVar is a faster [Runner.setVarString] for most variables.
func (r *Runner) setOptVar(name, value string) error {
	if plainName(name) || name == "OPTARG" {
		_, vr := r.writeEnv.modifiable(name)
		if vr != nil && (vr.Kind == expand.String || vr.Kind == expand.Unknown) && !r.opts[optAllExport] {
			vr.Kind = expand.String
			vr.setStr(value)
			return nil
		}
	}
	return r.setVarString(name, value)
}
