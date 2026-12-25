// Copyright (c) 2017, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

package interp

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bn4t/bsh/internal/term"

	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/internal"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// TODO: given the categories below, perhaps this should be more like:
//
//   func IsBuiltin(lang syntax.LangVariant, name string) bool
//
// or perhaps some API that also lets the user iterate through the builtins?
//
// Also, should we move this to the syntax package too?
// It's not a syntactical property strictly speaking,
// but it's also odd to require importing the interp package for it.

// IsBuiltin returns true if the given word is a POSIX Shell
// or Bash builtin.
func IsBuiltin(name string) bool {
	switch name {
	case
		// POSIX Shell regular built-ins, that is, the utilities which the shell
		// must provide as built-ins, from section 1.d obtained in September 2025 from:
		// https://pubs.opengroup.org/onlinepubs/9699919799/utilities/V3_chap02.html#tag_18_09_01_01
		"alias",
		"bg",
		"cd",
		"command",
		"false",
		"fc",
		"fg",
		"getopts",
		"hash",
		"jobs",
		"kill",
		"newgrp",
		"pwd",
		"read",
		"true",
		"umask",
		"unalias",
		"wait",

		// POSIX Shell special built-ins, obtained in September 2025 from:
		// https://pubs.opengroup.org/onlinepubs/9699919799/utilities/V3_chap02.html#tag_18_14
		"break",
		":",
		"continue",
		".",
		"eval",
		"exec",
		"exit",
		"export",   // NOTE: our parser treats this as a keyword
		"readonly", // NOTE: our parser treats this as a keyword
		"return",
		"set",
		"shift",
		"times",
		"trap",
		"unset",

		// Bash built-ins which are not present in POSIX, obtained in September 2025 from:
		// https://man.archlinux.org/man/bash.1.en#SHELL_BUILTIN_COMMANDS
		"source",
		"bind",
		"builtin",
		"caller",
		"compgen",
		"complete",
		"compopt",
		"declare", // NOTE: our parser treats this as a keyword
		"typeset", // NOTE: our parser treats this as a keyword
		"dirs",
		"disown",
		"enable",
		"history",
		"help",
		"let", // NOTE: our parser treats this as a keyword
		"local",
		"logout",
		"mapfile",
		"readarray",
		"popd",
		"pushd",
		"shopt",
		"suspend",
		"type",
		"ulimit",

		// POSIX utilities which the shell need not provide as built-ins,
		// so they are separate executables found via PATH, but which we
		// implement as built-ins just like Bash does. Obtained in September
		// 2025 from https://pubs.opengroup.org/onlinepubs/9699919799/utilities/contents.html
		"echo",
		"printf",
		"test",
		"[": // NOTE: an alias for "test", not documented separately
		return true
	}
	return false
}

// posixSpecialBuiltins are the ones POSIX calls special, listed by `enable -s`.
var posixSpecialBuiltins = []string{
	".", ":", "break", "continue", "eval", "exec", "exit", "export",
	"readonly", "return", "set", "shift", "source", "times", "trap", "unset",
}

// declBuiltins are parsed as declaration or let clauses rather than calls,
// so `enable -n` cannot turn them off.
var declBuiltins = []string{"declare", "export", "let", "local", "readonly", "typeset"}

// bashBuiltin reports whether bash has a builtin by this name, which `enable` lists.
// POSIX lists newgrp as a builtin, but bash leaves it to an external program.
func bashBuiltin(name string) bool {
	return IsBuiltin(name) && name != "newgrp"
}

// isBuiltin is like [IsBuiltin], but leaves out the builtins turned off
// by `enable -n`, which bash then looks up as external commands.
func (r *Runner) isBuiltin(name string) bool {
	if r.customBuiltins[name] != nil {
		return !r.disabledBuiltins[name]
	}
	return IsBuiltin(name) && !r.disabledBuiltins[name]
}

// atoi is like [strconv.ParseInt](s, 10, 64), but it ignores errors and trims whitespace.
func atoi(s string) int64 {
	s = strings.TrimSpace(s)
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

// newParser returns a parser for code run by the shell itself, which accepts
// malformed arithmetic, as that is only an error once it is evaluated.
func newParser(options ...syntax.ParserOption) *syntax.Parser {
	return syntax.NewParser(append(options, syntax.ArithmTexts(true))...)
}

type errBuiltinExitStatus exitStatus

func (e errBuiltinExitStatus) Error() string {
	return fmt.Sprintf("builtin exit status %d", e.code)
}

// Builtin allows [ExecHandlerFunc] implementations to execute any builtin,
// which can be useful for an exec handler to wrap or combine builtin calls.
//
// Note that a non-nil error may be returned in cases where the builtin
// alters the control flow of the runner, even if the builtin did not fail.
// For example, this is the case with `exit 0` or `return`.
func (hc HandlerContext) Builtin(ctx context.Context, args []string) error {
	if hc.kind != handlerKindExec {
		return fmt.Errorf("HandlerContext.Builtin can only be called via an ExecHandlerFunc")
	}
	exit := hc.runner.builtin(ctx, hc.Pos, args[0], args[1:])
	if exit != (exitStatus{}) {
		return errBuiltinExitStatus(exit)
	}
	return nil
}

func (r *Runner) builtin(ctx context.Context, pos syntax.Pos, name string, args []string) (exit exitStatus) {
	failf := func(code uint8, format string, args ...any) exitStatus {
		r.errf(format, args...)
		exit.code = code
		return exit
	}
	// fatal reports an error like that of an expansion, such as a limit.
	fatal := func(err error) exitStatus {
		r.expandErr(fmt.Errorf("%s: %w", name, err))
		return exit
	}
	// checkVar fails the builtin after a variable error, which is
	// already reported; see [Runner.varErr].
	checkVar := func(err error) {
		if err != nil {
			exit.code = 1
		}
	}
	// The builtin and command builtins jump back here to run another builtin,
	// as recursing could overflow the stack with a long chain of them.
dispatch:
	if fn := r.customBuiltins[name]; fn != nil {
		exit.fromHandlerError(fn(r.handlerCtx(ctx, handlerKindExec, pos), append([]string{name}, args...)))
		return exit
	}
	switch name {
	case ":", "true":
	case "false":
		exit.code = 1
	case "let":
		// Only with arguments which the parser doesn't take as expressions.
		if len(args) == 0 {
			return failf(1, "let: expression expected\n")
		}
		var val int
		for _, arg := range args {
			n, err := expand.ArithmString(r.ecfg, "let", arg)
			if r.arithmErr(err) != nil {
				exit = r.exit
				exit.code = 1
				return exit
			}
			val = n
		}
		exit.oneIf(val == 0)
	case "help":
		return r.runHelp(args)
	case "jobs":
		return r.jobsBuiltin(args)
	case "kill":
		return r.killBuiltin(ctx, args)
	case "disown":
		return r.disownBuiltin(args)
	case "fg":
		return r.fgBuiltin(ctx, args)
	case "bg":
		return r.bgBuiltin(args)
	case "enable":
		return r.runEnable(args)
	case "times":
		// The shell's user and system time, then its children's.
		su, ss, cu, cs := cpuTimes()
		r.outf("%s %s\n%s %s\n", elapsedString(su, false), elapsedString(ss, false),
			elapsedString(cu, false), elapsedString(cs, false))
	case "umask":
		asCommand, symbolic := false, false
		fp := flagParser{remaining: args}
		for fp.more() {
			switch flag := fp.flag(); flag {
			case "-p":
				asCommand = true
			case "-S":
				symbolic = true
			default:
				return failf(2, "umask: invalid option %q\n", flag)
			}
		}
		if rest := fp.args(); len(rest) > 0 {
			mask, ok := parseUmask(r.umask, rest[0])
			if !ok {
				return failf(1, "umask: %s: invalid mode\n", rest[0])
			}
			r.umask = mask
			if symbolic {
				r.out(umaskString(mask) + "\n")
			}
			break
		}
		mode, prefix := fmt.Sprintf("%04o", r.umask), "umask "
		if symbolic {
			mode, prefix = umaskString(r.umask), "umask -S "
		}
		if !asCommand {
			prefix = ""
		}
		r.out(prefix + mode + "\n")
	case "exit":
		switch len(args) {
		case 0:
			exit = r.lastExit
			exit.discarding = false // a Ctrl-Z'd or interrupted command doesn't stop exit
		case 1:
			n, err := strconv.Atoi(args[0])
			if err != nil {
				return failf(2, "invalid exit status code: %q\n", args[0])
			}
			exit.code = uint8(n)
		default:
			return failf(1, "exit cannot take multiple arguments\n")
		}
		exit.exiting = true
	case "set":
		if err := Params(args...)(r); err != nil {
			return failf(2, "set: %v\n", err)
		}
		r.updateExpandOpts()
	case "shift":
		n := 1
		switch len(args) {
		case 0:
		case 1:
			if n2, err := strconv.Atoi(args[0]); err == nil {
				n = n2
				break
			}
			fallthrough
		default:
			return failf(2, "usage: shift [n]\n")
		}
		if n < 0 {
			return failf(1, "shift: %d: shift count out of range\n", n)
		}
		if n > len(r.Params) {
			// Like Bash, fail silently and leave the parameters alone.
			exit.code = 1
			break
		}
		r.Params = r.Params[n:]
	case "unset":
		vars := true
		funcs := true
		nameref := false
		fp := flagParser{remaining: args}
		for fp.more() {
			switch flag := fp.flag(); flag {
			case "-v":
				funcs = false
			case "-f":
				vars = false
			case "-n":
				nameref = true
			default:
				return failf(2, "unset: invalid option %q\n", flag)
			}
		}
		if !vars && !funcs {
			return failf(1, "unset: cannot simultaneously unset a function and a variable\n")
		}

		for _, arg := range fp.args() {
			if vars && nameref {
				// Like Bash, -n only unsets namerefs themselves,
				// but a readonly variable is still an error.
				if vr := r.lookupVar(arg); vr.Kind == expand.NameRef || vr.ReadOnly {
					checkVar(r.varErr(r.writeEnv.unset(arg)))
				}
			} else if name, sub, ok := cutElemSubscript(arg); vars && ok {
				checkVar(r.unsetElem(name, sub))
				if r.stop(ctx) {
					break // an error in the subscript
				}
			} else if vars && r.lookupVar(arg).Declared() {
				checkVar(r.delVar(arg))
			} else if _, ok := r.Funcs[arg]; ok && funcs {
				r.unshareFuncs()
				delete(r.Funcs, arg)
				r.funcGen++
			}
		}
	case "echo":
		newline, doExpand := true, false
		for len(args) > 0 {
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
					doExpand = true
				case 'E':
					doExpand = false
				}
			}
			args = args[1:]
		}
		if doExpand {
			// One format for all arguments, so that \c stops all output.
			format := strings.TrimSuffix(strings.Repeat("%b ", len(args)), " ")
			if newline {
				format += "\n"
			}
			s, _, err := expand.Format(r.ecfg, format, args)
			if err != nil {
				return fatal(err) // the output is too large
			}
			r.out(s)
			break
		}
		r.echo(args, newline)
	case "printf":
		if len(args) == 0 {
			return failf(2, "usage: printf format [arguments]\n")
		}
		toVar := ""
		if args[0] == "-v" {
			if len(args) < 3 {
				return failf(2, "usage: printf [-v var] format [arguments]\n")
			}
			toVar, args = args[1], args[2:]
			if !syntax.ValidName(strings.SplitN(toVar, "[", 2)[0]) {
				return failf(2, "printf: `%s': not a valid identifier\n", toVar)
			}
		}
		if len(args) > 0 && args[0] == "--" {
			args = args[1:]
		}
		if len(args) == 0 {
			return failf(2, "usage: printf [-v var] format [arguments]\n")
		}
		format, args := args[0], args[1:]
		var result strings.Builder
		for {
			s, n, err := expand.Format(r.ecfg, format, args)
			if _, ok := errors.AsType[internal.FatalError](err); ok {
				return fatal(err)
			} else if err != nil {
				return failf(1, "%v\n", err)
			}
			if toVar != "" {
				result.WriteString(s)
			} else {
				r.out(s)
			}
			args = args[n:]
			if n == 0 || len(args) == 0 {
				break
			}
		}
		if toVar != "" {
			r.setVarString(toVar, result.String())
		}
	case "break", "continue":
		if !r.inLoop {
			return failf(0, "%s is only useful in a loop\n", name)
		}
		enclosing := &r.breakEnclosing
		if name == "continue" {
			enclosing = &r.contnEnclosing
		}
		switch len(args) {
		case 0:
			*enclosing = 1
		case 1:
			if n, err := strconv.Atoi(args[0]); err == nil {
				*enclosing = n
				break
			}
			fallthrough
		default:
			return failf(2, "usage: %s [n]\n", name)
		}
	case "pwd":
		evalSymlinks := false
		for len(args) > 0 {
			switch args[0] {
			case "-L":
				evalSymlinks = false
			case "-P":
				evalSymlinks = true
			default:
				return failf(2, "invalid option: %q\n", args[0])
			}
			args = args[1:]
		}
		pwd := r.envGet("PWD")
		if evalSymlinks {
			var err error
			pwd, err = filepath.EvalSymlinks(pwd)
			if err != nil {
				exit.fatal(err) // perhaps overly dramatic?
				return exit
			}
		}
		r.outf("%s\n", pwd)
	case "cd":
		physical := false
		for len(args) > 0 && len(args[0]) > 1 && args[0][0] == '-' {
			flag := args[0]
			if flag == "--" {
				args = args[1:]
				break
			}
			if strings.Trim(flag[1:], "LPe@") != "" {
				return failf(2, "cd: %s: invalid option\ncd: usage: cd [-L|[-P [-e]]] [-@] [dir]\n", flag)
			}
			if i := strings.LastIndexAny(flag, "LP"); i > 0 {
				physical = flag[i] == 'P'
			}
			args = args[1:]
		}
		var path string
		switch len(args) {
		case 0:
			path = r.envGet("HOME")
			if path == "" {
				return failf(1, "cd: HOME not set\n")
			}
		case 1:
			path = args[0]

			// replicate the commonly implemented behavior of `cd -`
			// ref: https://www.man7.org/linux/man-pages/man1/cd.1p.html#OPERANDS
			if path == "-" {
				path = r.envGet("OLDPWD")
				if path == "" {
					return failf(1, "cd: OLDPWD not set\n")
				}
				r.outf("%s\n", path)
			} else if found, ok := r.searchCDPath(ctx, path); ok {
				path = found
				r.outf("%s\n", found) // like bash, show where CDPATH led
			}
		default:
			return failf(2, "cd: too many arguments\n")
		}
		if physical {
			if real, err := filepath.EvalSymlinks(r.absPath(path)); err == nil {
				path = real
			}
		}
		exit.code = r.changeDir(ctx, "cd", path)
	case "wait":
		fp := flagParser{remaining: args}
		next, pidVar := false, ""
		for fp.more() {
			switch flag := fp.flag(); flag {
			case "-n":
				next = true
			case "-f":
				// Waiting for a job to finish rather than change state is
				// all wait does.
			case "-p":
				if pidVar = fp.value(); pidVar == "" {
					return failf(2, "wait: -p: option requires an argument\n")
				}
			default:
				return failf(2, "wait: invalid option %q\n", flag)
			}
		}
		args = fp.args()
		if next || pidVar != "" {
			return r.waitNext(ctx, args, next, pidVar)
		}
		if len(args) == 0 {
			// Note that "wait" without arguments always returns exit status zero.
			for i := range r.bgProcs {
				if bg := &r.bgProcs[i]; !bg.hidden {
					if !r.waitTrapped(ctx, bg.done, &exit) {
						return exit
					}
					bg.hidden = true
				}
			}
			for _, done := range r.pipeProcSubsts {
				if !r.waitTrapped(ctx, done, &exit) {
					return exit
				}
			}
			r.pipeProcSubsts = nil
			break
		}
		for _, arg := range args {
			var bg *bgProc
			if strings.HasPrefix(arg, "%") {
				var err error
				if bg, err = r.findJob(arg); err != nil {
					return failf(127, "wait: %v\n", err)
				}
			} else if bg, _ = r.lookupBgProc(arg); bg == nil {
				return failf(1, "wait: pid %s is not a child of this shell\n", arg)
			}
			if !r.waitTrapped(ctx, bg.done, &exit) {
				return exit
			}
			exit = *bg.exit
			bg.hidden = true
		}
	case "builtin":
		if len(args) < 1 {
			break
		}
		if !r.isBuiltin(args[0]) {
			exit.code = 1
			return exit
		}
		name, args = args[0], args[1:]
		goto dispatch
	case "type":
		return r.typeBuiltin(name, args)
	case "hash":
		return r.hashBuiltin(args)
	case "eval":
		src := strings.Join(args, " ")
		// Like bash, its lines count from the line of eval.
		p := newParser(syntax.StartLine(r.line))
		file, err := p.Parse(strings.NewReader(src), "")
		if err != nil {
			r.syntaxErr("eval", "", err)
			exit.code = 1
			return exit
		}
		if !r.enterCall(name, &r.evalDepth) {
			return r.exit
		}
		r.scriptStmts(ctx, file.Stmts)
		r.evalDepth--
		exit = r.exit
	case "source", ".":
		if len(args) < 1 {
			return failf(2, "%ssource: need filename\n", r.posPrefix(pos))
		}
		path, err := scriptFromPathDir(r.Dir, r.writeEnv, args[0])
		if err != nil {
			// If the script was not found in PATH or there was any error, pass
			// the source path to the open handler so it has a chance to look
			// at files it manages (eg: virtual filesystem), and also allow
			// it to look for the sourced script in the current directory.
			path = args[0]
		}
		f, err := r.open(ctx, path, os.O_RDONLY, 0, false)
		if err != nil {
			return failf(1, "source: %v\n", err)
		}
		defer f.Close()
		p := newParser()
		file, err := p.Parse(f, path)
		if err != nil {
			r.syntaxErr("source", args[0], err)
			exit.code = 1
			return exit
		}

		if !r.enterCall(name, &r.callDepth) {
			return r.exit
		}

		// Keep the current versions of some fields we might modify.
		oldParams := r.Params
		oldSourceSetParams := r.sourceSetParams
		oldInSource := r.inSource

		// If we run "source file args...", set said args as parameters.
		// Otherwise, keep the current parameters.
		sourceArgs := len(args[1:]) > 0
		if sourceArgs {
			r.Params = args[1:]
			r.sourceSetParams = false
		}
		// We want to track if the sourced file explicitly sets the
		// parameters.
		r.sourceSetParams = false
		r.inSource = true // know that we're inside a sourced script.
		// Like bash, a sourced file is a frame named "source".
		r.funcStack = append(r.funcStack, "source")
		r.funcLines = append(r.funcLines, pos.Line())
		shown := path // as BASH_SOURCE: as written, unless found in PATH
		if strings.ContainsRune(args[0], '/') || path == filepath.Join(r.Dir, args[0]) {
			shown = args[0]
		}
		r.funcFiles = append(r.funcFiles, shown)
		r.scriptStmts(ctx, file.Stmts)
		r.funcStack = r.funcStack[:len(r.funcStack)-1]
		r.funcLines = r.funcLines[:len(r.funcLines)-1]
		r.funcFiles = r.funcFiles[:len(r.funcFiles)-1]

		// If we modified the parameters and the sourced file didn't
		// explicitly set them, we restore the old ones.
		if sourceArgs && !r.sourceSetParams {
			r.Params = oldParams
		}
		r.sourceSetParams = oldSourceSetParams
		r.inSource = oldInSource
		r.callDepth--

		exit = r.exit
		exit.returning = false
	case "[":
		if len(args) == 0 || args[len(args)-1] != "]" {
			return failf(2, "%s[: missing matching ]\n", r.posPrefix(pos))
		}
		args = args[:len(args)-1]
		fallthrough
	case "test":
		// Like Bash, two arguments must be "!" or a unary operator and a word.
		if len(args) == 2 {
			if op := testUnaryOp(args[0]); op == illegalTok || op == syntax.TsParen {
				return failf(2, "%s%s: unary operator expected\n", r.posPrefix(pos), args[0])
			}
		}
		expr, ok := posixTest(args)
		parseErr := false
		p := testParser{
			rem: args,
			err: func(err error) {
				r.errf("%s%v\n", r.posPrefix(pos), err)
				parseErr = true
			},
		}
		if !ok {
			p.next()
			expr = p.classicTest("[", false)
			if parseErr {
				exit.code = 2
				return exit
			}
		}
		r.testNotInt = ""
		exit.oneIf(r.bashTest(ctx, expr, true) == "")
		if bad := r.testNotInt; bad != "" {
			r.testNotInt = ""
			return failf(2, "%s%s: %s: integer expression expected\n", r.posPrefix(pos), name, bad)
		}
	case "exec":
		// TODO: Consider syscall.Exec, i.e. actually replacing
		// the process. It's in theory what a shell should do,
		// but in practice it would kill the entire Go process
		// and it's not available on Windows.
		if len(args) == 0 {
			r.keepRedirs = true
			break
		}
		r.exit.exiting = true
		r.exec(ctx, pos, args)
		exit = r.exit
	case "command":
		show := ""
		fp := flagParser{remaining: args}
		for fp.more() {
			switch flag := fp.flag(); flag {
			case "-v", "-V":
				show = flag
			case "-p":
				// the default PATH is the one we have
			default:
				return failf(2, "command: invalid option %q\n", flag)
			}
		}
		args = fp.args()
		if len(args) == 0 {
			break
		}
		if show == "" {
			if r.isBuiltin(args[0]) {
				name, args = args[0], args[1:]
				goto dispatch
			}
			r.exec(ctx, pos, args)
			exit = r.exit
			return exit
		}
		return r.typeBuiltin(name, append([]string{show}, args...))
	case "dirs":
		r.printDirs()
	case "pushd":
		change := true
		if len(args) > 0 && args[0] == "-n" {
			change = false
			args = args[1:]
		}
		swap := func() string {
			oldtop := r.dirStack[len(r.dirStack)-1]
			top := r.dirStack[len(r.dirStack)-2]
			r.dirStack[len(r.dirStack)-1] = top
			r.dirStack[len(r.dirStack)-2] = oldtop
			return top
		}
		switch len(args) {
		case 0:
			if !change {
				break
			}
			if len(r.dirStack) < 2 {
				return failf(1, "pushd: no other directory\n")
			}
			newtop := swap()
			if code := r.changeDir(ctx, "pushd", newtop); code != 0 {
				exit.code = code
				return exit
			}
			r.printDirs()
		case 1:
			if change {
				r.dirStack = append(r.dirStack, r.Dir)
				if code := r.changeDir(ctx, "pushd", args[0]); code != 0 {
					r.dirStack = r.dirStack[:len(r.dirStack)-1]
					exit.code = code
					return exit
				}
			} else {
				r.dirStack = append(r.dirStack, args[0])
				swap()
			}
			r.printDirs()
		default:
			return failf(2, "pushd: too many arguments\n")
		}
	case "popd":
		change := true
		if len(args) > 0 && args[0] == "-n" {
			change = false
			args = args[1:]
		}
		switch len(args) {
		case 0:
			if len(r.dirStack) < 2 {
				return failf(1, "popd: directory stack empty\n")
			}
			oldtop := r.dirStack[len(r.dirStack)-1]
			r.dirStack = r.dirStack[:len(r.dirStack)-1]
			if change {
				newtop := r.dirStack[len(r.dirStack)-1]
				if code := r.changeDir(ctx, "popd", newtop); code != 0 {
					exit.code = code
					return exit
				}
			} else {
				r.dirStack[len(r.dirStack)-1] = oldtop
			}
			r.printDirs()
		default:
			return failf(2, "popd: invalid argument\n")
		}
	case "return":
		if !r.inFunc && !r.inSource {
			return failf(1, "return: can only be done from a func or sourced script\n")
		}
		switch len(args) {
		case 0:
			exit.code = r.lastExit.code
		case 1:
			n, err := strconv.Atoi(args[0])
			if err != nil {
				return failf(2, "invalid return status code: %q\n", args[0])
			}
			exit.code = uint8(n)
		default:
			return failf(2, "return: too many arguments\n")
		}
		exit.returning = true
	case "read":
		var prompt string
		raw := false
		silent := false
		readArray := false
		delim := int('\n')
		nchars := -1
		readFD := -1
		var timeout time.Duration
		fp := flagParser{remaining: args}
		for fp.more() {
			switch flag := fp.flag(); flag {
			case "-u", "-t":
				value, ok := fp.optValue()
				if !ok {
					return failf(2, "read: %s: option requires an argument\n", flag)
				}
				if flag == "-u" {
					n, err := strconv.Atoi(value)
					if err != nil || n < 0 {
						return failf(1, "read: %s: invalid file descriptor specification\n", value)
					}
					readFD = n
				} else {
					secs, err := strconv.ParseFloat(value, 64)
					if err != nil || secs < 0 {
						return failf(1, "read: %s: invalid timeout specification\n", value)
					}
					timeout = time.Duration(secs * float64(time.Second))
					if timeout == 0 {
						timeout = time.Nanosecond // just check for input
					}
				}
			case "-e":
				// Line editing; reading from a terminal works anyway.
			case "-s":
				silent = true
			case "-r":
				raw = true
			case "-a":
				readArray = true
			case "-p", "-d", "-n", "-N":
				value, ok := fp.optValue()
				if !ok {
					return failf(2, "read: %s: option requires an argument\n", flag)
				}
				switch flag {
				case "-p":
					prompt = value
				case "-d":
					// Like Bash, only the first byte is used,
					// and an empty delimiter means NUL.
					delim = 0
					if value != "" {
						delim = int(value[0])
					}
				case "-n", "-N":
					n, err := strconv.Atoi(value)
					if err != nil || n < 0 {
						return failf(1, "read: invalid number %q\n", value)
					}
					nchars = n
					if flag == "-N" {
						delim = -1
					}
				}
			default:
				return failf(2, "read: invalid option %q\n", flag)
			}
		}

		args := fp.args()
		for _, arg := range args {
			if _, _, elem := cutElemSubscript(arg); !syntax.ValidName(arg) && !elem {
				exit.code = r.invalidIdent(name, arg)
				return exit
			}
		}

		if readFD >= 0 {
			rd, _, ok := r.getFD(readFD)
			if !ok || rd == nil {
				return failf(1, "read: %d: invalid file descriptor: Bad file descriptor\n", readFD)
			}
			oldIn := r.stdin
			r.stdin = rd
			defer func() { r.stdin = oldIn }()
		}
		if prompt != "" {
			if _, terminal := stdinTerminal(r.stdin); terminal {
				r.notef("%s", prompt) // like bash, only when reading a terminal
			}
		}
		readCtx := ctx
		if timeout > 0 {
			var cancel context.CancelFunc
			readCtx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}

		var line []byte
		var err error
		fd, terminal := -1, false
		if silent {
			fd, terminal = stdinTerminal(r.stdin)
		}
		if terminal {
			// Only a terminal echoes what we read, so it is the only case
			// where we need to read without echoing.
			// TODO: support -d, -n, and -N here too.
			line, err = term.ReadPassword(fd)
		} else {
			line, err = r.readLine(readCtx, raw, delim, nchars)
		}
		if err == errReadTooLarge {
			return fatal(err)
		}
		timedOut := timeout > 0 && readCtx.Err() != nil && ctx.Err() == nil
		var values []string
		if delim < 0 || (len(args) == 0 && !readArray) {
			// Bare "read" and "read -N" assign the whole input without any
			// field splitting, only discarding backslash escapes unless raw.
			val := string(line)
			if !raw {
				var sb strings.Builder
				esc := false
				for i := range len(val) {
					if val[i] == '\\' && !esc {
						esc = true
						continue
					}
					sb.WriteByte(val[i])
					esc = false
				}
				val = sb.String()
			}
			values = []string{val}
		} else {
			n := len(args)
			if readArray {
				n = -1 // all fields, without joining the last ones
			}
			values = expand.ReadFields(r.ecfg, string(line), n, raw)
		}
		switch {
		case readArray:
			arrayName := shellReplyVar
			if len(args) > 0 {
				arrayName = args[0]
			}
			arrayName, _ = r.resolveName(arrayName)
			checkVar(r.setVar(arrayName, expand.Variable{
				Set:  true,
				Kind: expand.Indexed,
				List: values,
			}))
		case len(args) == 0:
			checkVar(r.setVarString(shellReplyVar, values[0]))
		default:
			for i, name := range args {
				val := ""
				if i < len(values) {
					val = values[i]
				}
				checkVar(r.setVarString(name, val))
			}
		}

		// We can get data back from readLine and an error at the same time, so
		// check err after we process the data.
		if timedOut {
			exit.code = 142 // like bash: 128 + SIGALRM
			return exit
		}
		if err != nil {
			exit.code = 1
			return exit
		}

	case "getopts":
		if len(args) < 2 {
			return failf(2, "getopts: usage: getopts optstring name [arg ...]\n")
		}
		optind, _ := strconv.Atoi(r.envGet("OPTIND"))
		if optind-1 != r.optState.argidx {
			if optind < 1 {
				optind = 1
			}
			r.optState = getopts{argidx: optind - 1}
		}
		optstr := args[0]
		varName := args[1]
		if !syntax.ValidName(varName) {
			exit.code = r.invalidIdent(name, varName)
			return exit
		}
		args = args[2:]
		if len(args) == 0 {
			args = r.Params
		}
		diagnostics := !strings.HasPrefix(optstr, ":")

		opt, optarg, done := r.optState.next(optstr, args)

		if r.setVarString(varName, string(opt)) != nil {
			exit.code = 2
			return exit
		}
		r.delVar("OPTARG")
		switch {
		case opt == '?' && diagnostics && !done:
			r.errf("getopts: illegal option -- %q\n", optarg)
		case opt == ':' && diagnostics:
			r.errf("getopts: option requires an argument -- %q\n", optarg)
		default:
			if optarg != "" {
				r.setVarString("OPTARG", optarg)
			}
		}
		if optind-1 != r.optState.argidx {
			r.setVarString("OPTIND", strconv.Itoa(r.optState.argidx+1))
		}

		exit.oneIf(done)

	case "shopt":
		mode := ""
		quiet, reusable, posixOpts := false, false, false
		fp := flagParser{remaining: args}
		for fp.more() {
			switch flag := fp.flag(); flag {
			case "-s", "-u":
				mode = flag
			case "-o":
				posixOpts = true
			case "-q":
				quiet = true
			case "-p":
				reusable = true
			default:
				return failf(2, "shopt: invalid option %q\n", flag)
			}
		}
		// show prints an option like bash: "name<tab>on", or with -p the
		// command which sets it.
		show := func(name string, on bool) {
			switch {
			case reusable && posixOpts:
				r.outf("set %co %s\n", map[bool]byte{true: '-', false: '+'}[on], name)
			case reusable:
				r.outf("shopt -%c %s\n", map[bool]byte{true: 's', false: 'u'}[on], name)
			default:
				r.printOptLine(name, on, true)
			}
		}
		args := fp.args()
		if len(args) == 0 {
			if quiet {
				// Querying with no names is a no-op, like in Bash.
				break
			}
			// Without names, list the options, or with -s or -u those
			// which are on or off.
			list := func(name string, on bool) {
				if mode == "" || on == (mode == "-s") {
					show(name, on)
				}
			}
			if posixOpts {
				for _, i := range posixOptOrder {
					list(posixOptsTable[i].name, r.opts[i])
				}
			} else {
				order := make([]int, len(bashOptsTable))
				for i := range order {
					order[i] = i
				}
				slices.SortFunc(order, func(a, b int) int {
					return strings.Compare(bashOptsTable[a].name, bashOptsTable[b].name)
				})
				for _, i := range order {
					list(bashOptsTable[i].name, r.opts[len(posixOptsTable)+i])
				}
			}
			break
		}
		allSet := true
		for _, arg := range args {
			opt, supported := (*bool)(nil), true
			if posixOpts {
				opt = r.posixOptByName(arg)
			} else {
				opt, supported = r.bashOptByName(arg)
			}
			if opt == nil {
				r.errf("shopt: %s: invalid shell option name\n", arg)
				allSet = false
				continue
			}

			switch mode {
			case "-s", "-u":
				// Options bsh doesn't implement are kept as set, so that
				// bash startup files setting them work; login_shell is
				// read-only, as in bash.
				if !supported && arg == "login_shell" {
					return failf(1, "shopt: unsupported option %q\n", arg)
				}
				*opt = mode == "-s"
			default:
				// A query fails unless every option is on.
				allSet = allSet && *opt
				if !quiet {
					show(arg, *opt)
				}
			}
		}
		exit.oneIf(!allSet)
		r.updateExpandOpts()

	case "alias":
		show := func(name string, als alias) {
			r.outf("alias %s=%s\n", name, singleQuoted(als.String()))
		}
		if len(args) > 0 && args[0] == "-p" {
			args = args[1:]
			if len(args) == 0 {
				args = nil // list them all
			}
		}
		if len(args) == 0 {
			for _, name := range slices.Sorted(maps.Keys(r.alias)) {
				show(name, r.alias[name])
			}
		}
	argsLoop:
		for _, arg := range args {
			name, src, ok := strings.Cut(arg, "=")
			if !ok {
				als, ok := r.alias[name]
				if !ok {
					r.errf("alias: %s: not found\n", name)
					exit.code = 1
					continue
				}
				show(name, als)
				continue
			}

			// TODO: parse any CallExpr perhaps, or even any Stmt
			parser := newParser()
			var words []*syntax.Word
			for w, err := range parser.WordsSeq(strings.NewReader(src)) {
				if err != nil {
					r.errf("alias: could not parse %q: %v\n", src, err)
					continue argsLoop
				}
				words = append(words, w)
			}

			r.unshareAlias()
			if r.alias == nil {
				r.alias = make(map[string]alias)
			}
			r.alias[name] = alias{
				args:  words,
				blank: strings.TrimRight(src, " \t") != src,
			}
		}
	case "unalias":
		r.unshareAlias()
		if len(args) > 0 && args[0] == "-a" {
			clear(r.alias)
			break
		}
		for _, name := range args {
			if _, ok := r.alias[name]; !ok {
				r.errf("unalias: %s: not found\n", name)
				exit.code = 1
				continue
			}
			delete(r.alias, name)
		}

	case "trap":
		return r.trapBuiltin(args)

	case "readarray", "mapfile":
		dropDelim := false
		delim := "\n"
		fp := flagParser{remaining: args}
		for fp.more() {
			switch flag := fp.flag(); flag {
			case "-t":
				// Remove the delim from each line read
				dropDelim = true
			case "-d":
				value, ok := fp.optValue()
				if !ok {
					return failf(2, "%s: -d: option requires an argument\n", name)
				}
				delim = value
				if delim == "" {
					// Bash sets the delim to an ASCII NUL if provided with an empty
					// string.
					delim = "\x00"
				}
			default:
				return failf(2, "%s: invalid option %q\n", name, flag)
			}
		}

		args := fp.args()
		var arrayName string
		switch len(args) {
		case 0:
			arrayName = "MAPFILE"
		case 1:
			if !syntax.ValidName(args[0]) {
				exit.code = r.invalidIdent(name, args[0])
				return exit
			}
			arrayName = args[0]
		default:
			return failf(2, "%s: Only one array name may be specified, %v\n", name, args)
		}

		vr := expand.Variable{Set: true, Kind: expand.Indexed}
		scanner := bufio.NewScanner(r.stdin)
		scanner.Split(mapfileSplit(delim[0], dropDelim))
		size := 0
		for scanner.Scan() {
			if size += len(scanner.Bytes()); size > internal.MaxExpandSize {
				return fatal(errReadTooLarge)
			} else if len(vr.List) > internal.MaxExpandFields {
				break // [Runner.setVarIn] fails
			}
			vr.List = append(vr.List, scanner.Text())
		}
		if err := scanner.Err(); err != nil {
			return failf(2, "%s: unable to read, %v\n", name, err)
		}
		arrayName, _ = r.resolveName(arrayName)
		checkVar(r.setVar(arrayName, vr))

	case "caller":
		return r.callerBuiltin(args)
	case "ulimit":
		return r.ulimitBuiltin(args)
	default:
		return failf(2, "%s: unsupported builtin\n", name)
	}
	return exit
}

// mapfileSplit returns a suitable Split function for a [bufio.Scanner];
// the code is mostly stolen from [bufio.ScanLines].
func mapfileSplit(delim byte, dropDelim bool) bufio.SplitFunc {
	return func(data []byte, atEOF bool) (advance int, token []byte, err error) {
		if atEOF && len(data) == 0 {
			return 0, nil, nil
		}
		if i := bytes.IndexByte(data, delim); i >= 0 {
			// We have a full newline-terminated line.
			if dropDelim {
				return i + 1, data[0:i], nil
			} else {
				return i + 1, data[0 : i+1], nil
			}
		}
		// If we're at EOF, we have a final, non-terminated line. Return it.
		if atEOF {
			return len(data), data, nil
		}
		// Request more data.
		return 0, nil, nil
	}
}

// printDirs prints the directory stack like `dirs`, top first.
func (r *Runner) printDirs() {
	for i, dir := range slices.Backward(r.dirStack) {
		r.out(dir)
		if i > 0 {
			r.out(" ")
		}
	}
	r.out("\n")
}

func (r *Runner) printOptLine(name string, enabled, supported bool) {
	r.outf("%-15s\t%s\n", name, optStatusText(enabled))
}

// errReadTooLarge is like the size limit of an expansion,
// for builtins which read input into variables.
var errReadTooLarge = internal.Fatalf("input would exceed %d bytes", internal.MaxExpandSize)

// readLine reads from stdin until delim, or EOF if delim is -1,
// or until nchars characters if nchars is not negative.
// Unless raw, it drops line continuations and keeps other escapes.
func (r *Runner) readLine(ctx context.Context, raw bool, delim, nchars int) ([]byte, error) {
	if r.stdin == nil {
		return nil, errors.New("interp: can't read, there's no stdin")
	}
	if nchars == 0 {
		return nil, nil
	}

	line := r.lineBuf[:0]
	defer func() { r.lineBuf = line[:0] }()
	esc := false
	charStart := 0 // where the character being read starts in line

	// Read one byte at a time, so that we don't consume any input past what
	// we return, unless we can give it back or nothing else needs it.
	in := r.input()
	if in.empty() && in.mode != inputFile { // reading may block
		r.flushOutput()
		stopc := make(chan struct{})
		stop := context.AfterFunc(ctx, func() {
			r.stdin.SetReadDeadline(time.Now())
			close(stopc)
		})
		defer func() {
			if !stop() {
				// The AfterFunc was started.
				// Wait for it to complete, and reset the file's deadline.
				<-stopc
				r.stdin.SetReadDeadline(time.Time{})
			}
		}()
	}
	for {
		buf, err := in.peek()
		if len(buf) > 1 && nchars < 0 && !esc && delim >= 0 && (raw || delim != '\\') {
			// The common case of a line without any escapes.
			chunk := buf
			end := bytes.IndexByte(chunk, byte(delim))
			if end >= 0 {
				chunk = chunk[:end]
			}
			if raw || bytes.IndexByte(chunk, '\\') < 0 {
				line = append(line, chunk...)
				if len(line) > internal.MaxExpandSize {
					return nil, errReadTooLarge
				}
				if end >= 0 {
					return line, r.consume(in, end+1)
				}
				charStart = len(line)
				in.pos += len(buf)
				if err != nil {
					return line, err
				}
				continue
			}
		}
		for i, b := range buf {
			switch {
			case !raw && b == '\\' && !esc:
				line = append(line, b)
				charStart = len(line)
				esc = true
			case !raw && b == '\n' && esc:
				// line continuation; drop the trailing backslash
				line = line[:len(line)-1]
				charStart = len(line)
				esc = false
			case !esc && int(b) == delim:
				return line, r.consume(in, i+1)
			default:
				line = append(line, b)
				esc = false
				// Count characters rather than bytes, like Bash in a UTF-8 locale.
				if utf8.FullRune(line[charStart:]) {
					charStart = len(line)
					if nchars--; nchars == 0 {
						return line, r.consume(in, i+1)
					}
				}
			}
			if len(line) > internal.MaxExpandSize {
				return nil, errReadTooLarge
			}
		}
		in.pos += len(buf)
		if err != nil {
			return line, err
		}
	}
}

func (r *Runner) changeDir(ctx context.Context, cmd, path string) uint8 {
	apath, err := r.checkDir(ctx, path)
	if err != nil {
		r.errf("%s: %v\n", cmd, err)
		return 1
	}
	r.setDir(apath)
	return 0
}

// searchCDPath looks a relative directory up in CDPATH, like bash. It
// reports false if CDPATH doesn't apply or has no match outside ".".
func (r *Runner) searchCDPath(ctx context.Context, path string) (string, bool) {
	cdpath := r.envGet("CDPATH")
	if cdpath == "" || filepath.IsAbs(path) || path == "." || path == ".." ||
		strings.HasPrefix(path, "./") || strings.HasPrefix(path, "../") {
		return "", false
	}
	for _, base := range strings.Split(cdpath, ":") {
		if base == "" || base == "." {
			if _, err := r.checkDir(ctx, path); err == nil {
				return "", false // found in the current directory: no message
			}
			continue
		}
		cand := filepath.Join(base, path)
		if _, err := r.checkDir(ctx, cand); err == nil {
			return cand, true
		}
	}
	return "", false
}

// checkDir resolves path to an absolute directory which can be changed to.
func (r *Runner) checkDir(ctx context.Context, path string) (string, error) {
	if path == "" {
		return "", errors.New("empty directory path")
	}
	apath := r.absPath(path)
	// Worded like bash's errors, which name the path first.
	if info, err := r.stat(ctx, apath); err != nil {
		return "", fmt.Errorf("%s: No such file or directory", path)
	} else if !info.IsDir() {
		return "", fmt.Errorf("%s: Not a directory", path)
	}
	if r.access(ctx, apath, AccessExec) != nil {
		return "", fmt.Errorf("%s: Permission denied", path)
	}
	return apath, nil
}

func (r *Runner) setDir(path string) {
	r.Dir = path
	r.dirStack[len(r.dirStack)-1] = path // the top is the current directory
	r.setVarString("OLDPWD", r.envGet("PWD"))
	r.setVarString("PWD", path)
}

func absPath(dir, path string) string {
	if path == "" {
		return ""
	}
	ps := internal.PathsFor(dir)
	if !ps.IsAbs(path) {
		path = ps.Join(dir, path)
	}
	// Note that [filepath.Join] cleans its result, but an already absolute
	// path needs cleaning too, such as turning "/a/../b" into "/b".
	return ps.Clean(path)
}

func (r *Runner) absPath(path string) string {
	return absPath(r.Dir, path)
}

// flagParser is used to parse builtin flags.
//
// It's similar to the getopts implementation, but with some key differences.
// First, the API is designed for Go loops, making it easier to use directly.
// Second, it doesn't require the awkward ":ab" syntax that getopts uses.
// Third, it supports "+a" flags as well as "-a" when plus is set, which only
// set and declare need; every other bash builtin takes "+a" as an operand.
type flagParser struct {
	current   string
	remaining []string
	plus      bool
}

func (p *flagParser) more() bool {
	if p.current != "" {
		// We're still parsing part of "-ab".
		return true
	}
	if len(p.remaining) == 0 {
		// Nothing left.
		p.remaining = nil
		return false
	}
	arg := p.remaining[0]
	if arg == "--" {
		// We explicitly stop parsing flags.
		p.remaining = p.remaining[1:]
		return false
	}
	if len(arg) < 2 || (arg[0] != '-' && (arg[0] != '+' || !p.plus)) {
		// The next argument is not a flag.
		// Like in Bash, this includes a lone dash or plus.
		return false
	}
	// More flags to come.
	return true
}

func (p *flagParser) flag() string {
	arg := p.current
	if arg == "" {
		arg = p.remaining[0]
		p.remaining = p.remaining[1:]
	} else {
		p.current = ""
	}
	if len(arg) > 2 {
		// We have "-ab", so return "-a" and keep "-b".
		p.current = arg[:1] + arg[2:]
		arg = arg[:2]
	}
	return arg
}

func (p *flagParser) value() string {
	if len(p.remaining) == 0 {
		return ""
	}
	arg := p.remaining[0]
	p.remaining = p.remaining[1:]
	return arg
}

// optValue returns the argument to the last flag, attached or not.
func (p *flagParser) optValue() (string, bool) {
	if p.current != "" {
		value := p.current[1:]
		p.current = ""
		return value, true
	}
	if len(p.remaining) == 0 {
		return "", false
	}
	return p.value(), true
}

func (p *flagParser) args() []string { return p.remaining }

type getopts struct {
	argidx  int
	runeidx int
}

func (g *getopts) next(optstr string, args []string) (opt rune, optarg string, done bool) {
	if len(args) == 0 || g.argidx >= len(args) {
		return '?', "", true
	}
	arg := []rune(args[g.argidx])
	if len(arg) < 2 || arg[0] != '-' || arg[1] == '-' {
		return '?', "", true
	}

	opts := arg[1:]
	if g.runeidx >= len(opts) {
		// The arguments changed since the last call.
		g.runeidx = 0
	}
	opt = opts[g.runeidx]

	i := strings.IndexRune(optstr, opt)
	if i >= 0 && i+1 < len(optstr) && optstr[i+1] == ':' {
		// the option requires an argument
		if g.runeidx+1 < len(opts) {
			// attached to the option in the same word, like -bval
			optarg = string(opts[g.runeidx+1:])
		} else if g.argidx+1 < len(args) {
			// the word that follows
			optarg = args[g.argidx+1]
			g.argidx++
		} else {
			// missing argument
			g.argidx++
			g.runeidx = 0
			return ':', string(opt), false
		}
		g.argidx++
		g.runeidx = 0
		return opt, optarg, false
	}

	if g.runeidx+1 < len(opts) {
		g.runeidx++
	} else {
		g.argidx++
		g.runeidx = 0
	}
	if i < 0 {
		// invalid option
		return '?', string(opt), false
	}
	return opt, "", false
}

// optStatusText returns a shell option's status text display
func optStatusText(status bool) string {
	if status {
		return "on"
	}
	return "off"
}

// umaskClause matches one symbolic mode clause, like `u=rwx` or `g+w`.
var umaskClause = regexp.MustCompile(`^([ugoa]*)([-+=])([rwx]*)$`)

// parseUmask parses a umask operand, either octal or symbolic like
// `u=rwx,g+w,o-rx`. Symbolic clauses modify the permissions which the
// current mask leaves on, and an omitted who means `a`. Unlike bash, a
// clause may not chain operators, as in `u+r-w`.
func parseUmask(cur os.FileMode, s string) (os.FileMode, bool) {
	if n, err := strconv.ParseUint(s, 8, 32); err == nil && n <= 0o7777 {
		return os.FileMode(n) & 0o777, true
	}
	bits := ^cur & 0o777
	for clause := range strings.SplitSeq(s, ",") {
		m := umaskClause.FindStringSubmatch(clause)
		if m == nil {
			return 0, false
		}
		who := modeBits(cmp.Or(m[1], "a"), "ugoa", 0o700, 0o070, 0o007, 0o777)
		perm := modeBits(m[3], "rwx", 0o444, 0o222, 0o111)
		switch m[2] {
		case "+":
			bits |= perm & who
		case "-":
			bits &^= perm & who
		case "=":
			bits = bits&^who | perm&who
		}
	}
	return ^bits & 0o777, true
}

// modeBits ors the bits for each byte of s by its index in letters.
func modeBits(s, letters string, bits ...os.FileMode) (got os.FileMode) {
	for i := range len(s) {
		got |= bits[strings.IndexByte(letters, s[i])]
	}
	return got
}

var permNames = [8]string{"", "x", "w", "wx", "r", "rx", "rw", "rwx"}

// umaskString renders a mask as `umask -S` does: the permissions it leaves
// on, not the ones it masks off.
func umaskString(mask os.FileMode) string {
	p := ^mask & 0o777
	return fmt.Sprintf("u=%s,g=%s,o=%s", permNames[p>>6&7], permNames[p>>3&7], permNames[p&7])
}

// runEnable implements the enable builtin. Disabling a builtin makes the shell
// fall through to the exec handler for that name, like in bash.
func (r *Runner) runEnable(args []string) exitStatus {
	var disable, printAll, specialOnly bool
	rest := args
	for len(rest) > 0 && strings.HasPrefix(rest[0], "-") && len(rest[0]) > 1 {
		flag := rest[0]
		if flag == "--" {
			rest = rest[1:]
			break
		}
		for _, c := range flag[1:] {
			switch c {
			case 'n':
				disable = true
			case 'a':
				printAll = true
			case 'p':
				// Only picks the output format, which is the only one we have.
			case 's':
				specialOnly = true
			case 'd', 'f':
				r.errf("enable: loadable builtins are not supported\n")
				return exitStatus{code: 2}
			default:
				r.errf("enable: -%c: invalid option\n", c)
				r.errf("enable: usage: %s\n", helpTable["enable"].synopsis)
				return exitStatus{code: 2}
			}
		}
		rest = rest[1:]
	}

	if len(rest) == 0 {
		names := posixSpecialBuiltins
		if !specialOnly {
			names = slices.Sorted(maps.Keys(helpTable))
		}
		for _, name := range names {
			if !bashBuiltin(name) {
				continue // such as a keyword with its own help entry
			}
			off := r.disabledBuiltins[name]
			// Like bash, -a lists all builtins, -n the disabled ones,
			// and otherwise only the enabled ones are listed.
			if !printAll && off != disable {
				continue
			}
			if off {
				r.outf("enable -n %s\n", name)
			} else {
				r.outf("enable %s\n", name)
			}
		}
		return exitStatus{}
	}

	exit := exitStatus{}
	for _, name := range rest {
		if !bashBuiltin(name) {
			r.errf("enable: %s: not a shell builtin\n", name)
			exit.code = 1
			continue
		}
		if !disable {
			delete(r.disabledBuiltins, name)
			r.funcGen++
			continue
		}
		if slices.Contains(declBuiltins, name) {
			r.errf("enable: %s: disabling this builtin is not supported\n", name)
			exit.code = 1
			continue
		}
		if r.disabledBuiltins == nil {
			r.disabledBuiltins = make(map[string]bool)
		}
		r.disabledBuiltins[name] = true
		r.funcGen++
	}
	return exit
}
