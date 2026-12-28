// Copyright (c) 2017, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

package interp

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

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
		if len(args) > 0 && args[0] == "--" {
			args = args[1:]
		}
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
		return r.jobsBuiltin(ctx, pos, args)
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
		return r.umaskBuiltin(args)
	case "exit":
		return r.exitBuiltin(ctx, args)
	case "logout":
		if !r.shopt("login_shell") {
			return failf(1, "logout: not login shell: use `exit'\n")
		}
		return r.exitBuiltin(ctx, args)
	case "suspend":
		// TODO: stop the shell itself, which has to hand the terminal over.
		return failf(1, "suspend: cannot suspend: no job control\n")
	case "set":
		if len(args) == 0 {
			r.listVars()
			break
		}
		if err := Params(args...)(r); err != nil {
			r.errf("set: %v\n", err)
			if _, ok := err.(invalidOptionName); !ok {
				r.usage("set")
			}
			exit.code = 2
			return exit
		}
		r.updateExpandOpts()
		r.updateMonitor()
	case "shift":
		n, exit, ok := r.countArg("shift", args)
		if !ok {
			return exit
		}
		if n < 0 || n > len(r.Params) {
			// Like Bash, only a negative number is always reported.
			if n < 0 || r.shopt("shift_verbose") {
				r.errf("shift: %s: shift count out of range\n", args[len(args)-1])
			}
			return exitStatus{code: 1}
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
				return r.badOption("unset", flag)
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
					checkVar(r.unsetVar(arg))
				}
			} else if name, sub, ok := cutElemSubscript(arg); vars && ok {
				checkVar(r.unsetElem(name, sub))
				if r.stop(ctx) {
					break // an error in the subscript
				}
			} else if vars && r.lookupVar(arg).Declared() {
				checkVar(r.delVar(arg))
			} else if _, ok := r.Funcs[arg]; ok && funcs {
				checkVar(r.unsetFunc(arg))
			} else if vars && !funcs && !syntax.ValidName(arg) {
				exit.code = r.invalidIdent("unset", arg)
			}
		}
	case "echo":
		r.echo(args)
	case "printf":
		return r.printfBuiltin(args)
	case "break", "continue":
		if !r.inLoop {
			return failf(0, "%s: only meaningful in a `for', `while', or `until' loop\n", name)
		}
		enclosing := &r.breakEnclosing
		if name == "continue" {
			enclosing = &r.contnEnclosing
		}
		n, exit, ok := r.countArg(name, args)
		if !ok {
			return exit
		}
		if n <= 0 {
			r.errf("%s: %s: loop count out of range\n", name, args[len(args)-1])
			r.breakEnclosing = maxLoops
			return exitStatus{code: 1}
		}
		*enclosing = min(n, maxLoops)
	case "pwd":
		return r.pwdBuiltin(args)
	case "cd":
		return r.cdBuiltin(ctx, name, args)
	case "wait":
		return r.waitBuiltin(ctx, args)
	case "builtin":
		if len(args) > 0 && args[0] == "--" {
			args = args[1:]
		} else if len(args) > 0 && len(args[0]) > 1 && args[0][0] == '-' {
			return r.badOption("builtin", args[0][:2])
		}
		if len(args) == 0 {
			break
		}
		if !bashBuiltin(args[0]) && !r.isBuiltin(args[0]) || r.disabledBuiltins[args[0]] {
			return failf(1, "builtin: %s: not a shell builtin\n", args[0])
		}
		name, args = args[0], args[1:]
		goto dispatch
	case "type":
		return r.typeBuiltin(name, args, false)
	case "hash":
		return r.hashBuiltin(args)
	case "eval":
		if len(args) > 0 && args[0] == "--" {
			args = args[1:]
		} else if len(args) > 0 && len(args[0]) > 1 && args[0][0] == '-' {
			return r.badOption("eval", args[0][:2])
		}
		src := ""
		if len(args) == 1 {
			src = args[0]
		} else {
			src = strings.Join(args, " ")
		}
		var file *syntax.File
		if !r.usesAliases(src) {
			// Unless there is a syntax error, before which its other lines run.
			var err error
			if file, err = r.parseCode(src); err != nil {
				file = nil
			}
		}
		if !r.enterCall(name, &r.evalDepth) {
			return r.exit
		}
		oldOffset := r.lineOffset
		r.lineOffset = 0
		r.traceDepth++
		if file != nil {
			r.scriptStmts(ctx, file.Stmts)
		} else {
			// Like bash, its lines count from the line of eval.
			lines := r.newParser(syntax.StartLine(r.line)).Lines(strings.NewReader(src), "")
			r.scriptLines(ctx, lines, func(err error) { r.syntaxErr("eval", "", err) })
		}
		r.traceDepth--
		r.lineOffset = oldOffset
		r.evalDepth--
		exit = r.exit
	case "source", ".":
		if len(args) > 0 && args[0] == "--" {
			args = args[1:]
		} else if len(args) > 0 && len(args[0]) > 1 && args[0][0] == '-' {
			return r.badOption(name, args[0][:2])
		}
		if len(args) < 1 {
			r.errf("%s: filename argument required\n", name)
			r.usage(name)
			exit.code = 2
			return exit
		}
		src, path, code := r.readSource(ctx, name, args[0])
		if code != 0 {
			exit.code = code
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
		oldOffset := r.lineOffset
		r.lineOffset = 0
		r.traceDepth++
		lines := r.newParser().Lines(bytes.NewReader(src), path)
		r.scriptLines(ctx, lines, func(err error) { r.syntaxErr("source", args[0], err) })
		r.traceDepth--
		r.lineOffset = oldOffset
		if len(r.traps) > 0 {
			r.returnTrap(ctx)
		}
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
			return failf(2, "%s[: missing `]'\n", r.posPrefix(pos))
		}
		args = args[:len(args)-1]
		fallthrough
	case "test":
		t := classicTest{r: r, ctx: ctx, args: args}
		exit.oneIf(!t.eval())
		if t.err != "" {
			return failf(2, "%s%s: %s\n", r.posPrefix(pos), name, t.err)
		}
	case "exec":
		return r.execBuiltin(ctx, pos, args)
	case "command":
		show, stdPath := "", false
		fp := flagParser{remaining: args}
		for fp.more() {
			switch flag := fp.flag(); flag {
			case "-v", "-V":
				show = flag
			case "-p":
				stdPath = true
			default:
				return r.badOption("command", flag)
			}
		}
		args = fp.args()
		if len(args) == 0 {
			break
		}
		if show == "" {
			if r.isBuiltin(args[0]) || slices.Contains(declBuiltins, args[0]) {
				name, args = args[0], args[1:]
				goto dispatch
			}
			r.execOpts.stdPath = stdPath
			r.exec(ctx, pos, args)
			exit = r.exit
			return exit
		}
		return r.typeBuiltin(name, append([]string{show}, args...), stdPath)
	case "dirs":
		return r.dirsBuiltin(args)
	case "pushd":
		return r.pushdBuiltin(ctx, args)
	case "popd":
		return r.popdBuiltin(ctx, args)
	case "return":
		if !r.inFunc && !r.inSource {
			return failf(2, "return: can only `return' from a function or sourced script\n")
		}
		if exit = r.statusArg("return", args); !exit.exiting {
			exit.returning = true
		}
	case "read":
		var prompt string
		raw, silent, readArray, exact := false, false, false, false
		delim := int('\n')
		nchars := -1
		readFD := 0
		timeout := time.Duration(-1) // none
		fp := flagParser{remaining: args}
		for fp.more() {
			switch flag := fp.flag(); flag {
			case "-e", "-E":
				// Line editing; reading from a terminal works anyway.
			case "-s":
				silent = true
			case "-r":
				raw = true
			case "-a":
				readArray = true
			case "-p", "-d", "-n", "-N", "-i", "-t", "-u":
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
					n, err := strconv.Atoi(strings.TrimSpace(value))
					if err != nil || n < 0 {
						return failf(1, "read: %s: invalid number\n", value)
					}
					nchars = n
					exact = exact || flag == "-N"
				case "-t":
					if timeout, ok = parseTimeout(value); !ok {
						return failf(1, "read: %s: invalid timeout specification\n", value)
					}
				case "-u":
					n, err := strconv.Atoi(strings.TrimSpace(value))
					if err != nil || n < 0 {
						return failf(1, "read: %s: invalid file descriptor specification\n", value)
					}
					readFD = n
				}
			default:
				return failf(2, "read: %s: invalid option\n", flag)
			}
		}
		if exact {
			delim = -1
		}

		args := fp.args()
		validName := func(arg string) bool {
			_, _, elem := cutElemSubscript(arg)
			return elem || syntax.ValidName(arg)
		}
		if len(args) > 0 && !validName(args[0]) {
			exit.code = r.invalidIdent(name, args[0])
			return exit
		}
		restore, ok := r.readFrom(name, readFD)
		if !ok {
			exit.code = 1
			return exit
		}
		defer restore()

		if timeout == 0 {
			// Only check for input, without reading it.
			if r.stdin == nil {
				return exit // like /dev/null
			}
			in := r.input()
			exit.oneIf(in.empty() && in.mode != inputMemory && !inputReady(r.stdin, 0))
			return exit
		}
		if timeout < 0 {
			if tmout, ok := parseTimeout(r.envGet("TMOUT")); ok && tmout > 0 {
				timeout = tmout
			}
		}
		terminal, chars := false, nchars >= 0 || delim != '\n'
		if prompt != "" || silent || chars {
			_, terminal = stdinTerminal(r.stdin)
		}
		if terminal && prompt != "" {
			r.notef("%s", prompt) // like bash, only when reading a terminal
		}
		readCtx := ctx
		if timeout > 0 {
			var cancel context.CancelFunc
			readCtx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}

		restoreMode := func() {}
		if terminal && (silent || chars) {
			restoreMode = setReadMode(r.stdin, silent, chars)
		}
		line, err := r.readLine(readCtx, raw, delim, nchars)
		restoreMode()
		if err == errReadTooLarge {
			return fatal(err)
		}
		if err != nil && ctx.Err() != nil {
			exit.code = 1 // interrupted, so the variables stay as they are
			return exit
		}
		timedOut := timeout > 0 && err != nil && readCtx.Err() != nil
		if r.readErr(name, readFD, err) {
			exit.code = 1
			return exit
		}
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
			arrayName, vr, ok := r.arrayTarget(name, arrayName)
			if !ok {
				exit.code = 1
				return exit
			}
			vr.List = values
			checkVar(r.setVar(arrayName, vr))
		case len(args) == 0:
			checkVar(r.setVarString(shellReplyVar, values[0]))
		default:
			for i, arg := range args {
				if !validName(arg) {
					exit.code = r.invalidIdent(name, arg)
					return exit
				}
				val := ""
				if i < len(values) {
					val = values[i]
				}
				if r.setVarString(arg, val) != nil {
					// Like bash, don't go on, with a status which depends
					// on whether it is the last variable.
					exit.code = 1
					if i < len(args)-1 {
						exit.code = 2
					}
					return exit
				}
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
		return r.getoptsBuiltin(args)
	case "shopt":
		defer r.holdOutput()()
		mode := ""
		quiet, reusable, posixOpts := false, false, false
		fp := flagParser{remaining: args}
		for fp.more() {
			switch flag := fp.flag(); flag {
			case "-s", "-u":
				if mode != "" && mode != flag {
					return failf(1, "shopt: cannot set and unset shell options simultaneously\n")
				}
				mode = flag
			case "-o":
				posixOpts = true
			case "-q":
				quiet = true
			case "-p":
				reusable = true
			default:
				return r.badOption("shopt", flag)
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
				r.outf("%-20s\t%s\n", name, optStatusText(on))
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
				kind := "shell option"
				if posixOpts {
					kind = "option"
				}
				r.errf("shopt: %s: invalid %s name\n", arg, kind)
				allSet = false
				continue
			}

			switch mode {
			case "-s", "-u":
				// Options bsh doesn't implement are kept as set, so that
				// bash startup files setting them work; login_shell is
				// read-only, as in bash.
				if !supported && arg == "login_shell" {
					continue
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
		return r.aliasBuiltin(args)
	case "unalias":
		return r.unaliasBuiltin(args)

	case "trap":
		return r.trapBuiltin(args)

	case "readarray", "mapfile":
		return r.mapfileBuiltin(ctx, pos, name, args)

	case "caller":
		return r.callerBuiltin(args)
	case "ulimit":
		return r.ulimitBuiltin(args)
	case "declare", "typeset", "local", "export", "readonly":
		// Only via builtin or command, as these are keywords to the parser.
		return r.declBuiltin(ctx, name, args)
	default:
		return failf(2, "%s: unsupported builtin\n", name)
	}
	return exit
}

func (r *Runner) printOptLine(name string, enabled, supported bool) {
	r.outf("%-15s\t%s\n", name, optStatusText(enabled))
}

// errReadTooLarge is like the size limit of an expansion,
// for builtins which read input into variables.
var errReadTooLarge = internal.Fatalf("input would exceed %d bytes", internal.MaxExpandSize)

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

// optStatusText returns a shell option's status text display
func optStatusText(status bool) string {
	if status {
		return "on"
	}
	return "off"
}

// runEnable implements the enable builtin. Disabling a builtin makes the shell
// fall through to the exec handler for that name, like in bash.
func (r *Runner) runEnable(args []string) exitStatus {
	defer r.holdOutput()()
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
				return exitStatus{code: 1}
			default:
				r.errf("enable: -%c: invalid option\n", c)
				r.usage("enable")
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
			r.funcsChanged()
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
		r.funcsChanged()
	}
	return exit
}
