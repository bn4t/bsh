// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp

import (
	"fmt"
	"strings"

	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// maxPrintfBuf is how much output printf collects before writing it, when
// a format is reused for many arguments.
const maxPrintfBuf = 1 << 15

// printfBuiltin implements printf.
func (r *Runner) printfBuiltin(args []string) exitStatus {
	usage := func() exitStatus {
		r.usage("printf")
		return exitStatus{code: 2}
	}
	target, hasTarget := "", false
	for len(args) > 0 && len(args[0]) > 1 && args[0][0] == '-' {
		arg := args[0]
		args = args[1:]
		if arg == "--" {
			break
		}
		if arg[1] != 'v' {
			r.errf("printf: %s: invalid option\n", arg[:2])
			return usage()
		}
		if target = arg[2:]; target == "" {
			if len(args) == 0 {
				r.errf("printf: -v: option requires an argument\n")
				return usage()
			}
			target, args = args[0], args[1:]
		}
		hasTarget = true
		if _, _, elem := cutElemSubscript(target); !elem && !syntax.ValidName(target) {
			r.errf("printf: `%s': not a valid identifier\n", target)
			return exitStatus{code: 2}
		}
	}
	if len(args) == 0 {
		return usage()
	}
	if args[0] == "" && !hasTarget {
		return exitStatus{}
	}
	return r.printf(expand.ParsePrintf(args[0]), args[1:], target)
}

// printf formats arguments for the printf builtin, storing the output in the
// variable or array element called target, if any.
func (r *Runner) printf(format *expand.PrintfFormat, args []string, target string) (exit exitStatus) {
	p := expand.Printf{
		Env:   r.writeEnv,
		Args:  args,
		Warn:  func(msg string) { r.errf("printf: %s\n", msg) },
		Start: r.startTime,
		SetVar: func(name, value string) error {
			if !syntax.ValidName(name) {
				return r.failVar("printf: `%s': not a valid identifier", name)
			}
			// Output so far is in the part of codeBuf which isn't in use.
			old := r.codeBuf
			r.codeBuf = nil
			defer func() { r.codeBuf = old }()
			return r.setVarString(name, value)
		},
	}
	base := len(r.codeBuf)
	buf := r.codeBuf
	for more := true; more; {
		var err error
		if buf, more, err = format.Append(buf, &p); err != nil {
			r.expandErr(fmt.Errorf("printf: %w", err)) // the output is too large
			return exit
		}
		if target == "" && (!more || len(buf)-base > maxPrintfBuf) {
			r.outBytes(buf[base:])
			buf = buf[:base]
			if r.brokenPipe || r.writeErr != nil {
				break
			}
		}
	}
	if target != "" && r.setVarString(target, string(buf[base:])) != nil {
		p.Failed = true
	}
	r.codeBuf = buf
	r.cutCodeBuf(base)
	exit.oneIf(p.Failed)
	return exit
}

// echo implements the echo builtin. It writes all arguments with a single
// call, so that other output can't end up in the middle.
func (r *Runner) echo(args []string) {
	base := len(r.codeBuf)
	r.codeBuf = r.appendEcho(r.codeBuf, args)
	r.outBytes(r.codeBuf[base:])
	r.cutCodeBuf(base)
}

// appendEcho adds the output of echo.
func (r *Runner) appendEcho(buf []byte, args []string) []byte {
	newline, escapes := true, r.opts[optXpgEcho]
	flags := !escapes || !r.opts[optPosix]
	for flags && len(args) > 0 {
		// Like Bash, an argument is only parsed as flags if all of them are valid.
		flags, ok := strings.CutPrefix(args[0], "-")
		if !ok || flags == "" || strings.Trim(flags, "neE") != "" {
			break
		}
		for _, flag := range flags {
			switch flag {
			case 'n':
				newline = false
			case 'e':
				escapes = true
			case 'E':
				escapes = false
			}
		}
		args = args[1:]
	}
	for i, arg := range args {
		if i > 0 {
			buf = append(buf, ' ')
		}
		if !escapes {
			buf = append(buf, arg...)
			continue
		}
		var stop bool
		if buf, stop = expand.EchoEscapes(buf, arg); stop {
			newline = false // \c stops all output
			break
		}
	}
	if newline {
		buf = append(buf, '\n')
	}
	return buf
}
