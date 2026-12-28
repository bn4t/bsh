// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp

import (
	"context"

	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// program is what to run for a command.
type program struct {
	path    string // relative to the current directory
	args    []string
	env     []string
	replace bool // run it instead of the shell, if possible
}

// execOpts change how the next program is run, set by the command and exec
// builtins.
type execOpts struct {
	builtin  string // to report that there is no such program
	argv0    string // instead of its name, if set
	stdPath  bool   // look for it in the standard directories
	login    bool   // start argv0 with a dash
	emptyEnv bool
	replace  bool
}

// startError is why a program could not be started.
type startError struct{ error }

func (e startError) Unwrap() error { return e.error }

// execBuiltin implements exec [-cl] [-a name] [command [args ...]].
func (r *Runner) execBuiltin(ctx context.Context, pos syntax.Pos, args []string) exitStatus {
	opts := execOpts{builtin: "exec", replace: true}
	fp := flagParser{remaining: args}
	for fp.more() {
		switch flag := fp.flag(); flag {
		case "-a":
			var ok bool
			if opts.argv0, ok = fp.optValue(); !ok {
				r.errf("exec: -a: option requires an argument\n")
				r.usage("exec")
				return exitStatus{code: 2}
			}
		case "-c":
			opts.emptyEnv = true
		case "-l":
			opts.login = true
		default:
			return r.badOption("exec", flag)
		}
	}
	args = fp.args()
	if len(args) == 0 {
		r.keepRedirs = true
		return exitStatus{}
	}
	r.execOpts = opts
	r.exit.exiting = true
	r.exec(ctx, pos, args)
	if r.execFailed && !r.exit.fatalExit && !r.forked && (r.interactive || r.shopt("execfail")) {
		r.exit.exiting = false
	}
	r.execFailed = false
	return r.exit
}

// dropTraps resets all traps, as the exec builtin does before it runs a
// program, whose signals they then don't catch.
func (r *Runner) dropTraps() {
	for name, t := range r.traps {
		if t.cmd != "" || name == "EXIT" {
			r.setTrap(name, "", true)
		}
	}
}

// setLastCommand records the command after which the shell has nothing left
// to do, if it is known.
func (r *Runner) setLastCommand(stmts []*syntax.Stmt) {
	r.lastCommand = syntax.Pos{}
	if !r.main || r.interactive || r.invocationFlags != "c" || len(stmts) == 0 {
		return
	}
	st := stmts[len(stmts)-1]
	if cm, ok := st.Cmd.(*syntax.CallExpr); ok && len(cm.Args) > 0 &&
		!st.Negated && !st.Background && !st.Coprocess && !st.Disown {
		r.lastCommand = cm.Args[0].Pos()
	}
}

// isLastCommand reports whether the shell can run a program in place of
// itself for the command at pos. Like bash, it does so for the last command
// given to -c, so that e.g. signals sent to it reach the program.
func (r *Runner) isLastCommand(pos syntax.Pos) bool {
	return r.lastCommand.IsValid() && pos == r.lastCommand &&
		r.subshellLevel == 0 && r.callDepth == 0 && r.evalDepth == 0 && len(r.traps) == 0
}

// isProgram reports whether a job is a single program, which doesn't need
// the shell to run.
func (r *Runner) isProgram(bg *bgProc) bool {
	r.bgProcID(bg) // waits until it is known
	return bg.program
}

// programEnv returns the environment to run a program with.
func (r *Runner) programEnv(env expand.Environ, path string, empty bool) []string {
	if empty {
		return []string{} // package os takes nil for its own
	}
	return append(r.appendFuncEnv(execEnv(env)), "_="+path)
}
