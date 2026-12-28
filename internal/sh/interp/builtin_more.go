// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/bn4t/bsh/internal/sh/syntax"
)

// callerBuiltin implements caller, which reports where the current function
// was called from: "line file", or "line function file" for caller N.
func (r *Runner) callerBuiltin(args []string) exitStatus {
	n, withFunc := 0, false
	if len(args) > 0 {
		var err error
		if n, err = strconv.Atoi(args[0]); err != nil || n < 0 {
			r.errf("caller: %s: invalid number\n", args[0])
			r.usage("caller")
			return exitStatus{code: 2}
		}
		withFunc = true
	}
	depth := len(r.funcStack)
	if n >= depth {
		return exitStatus{code: 1}
	}
	line := r.funcLines[depth-1-n]
	caller := "main"
	if i := depth - 2 - n; i >= 0 {
		caller = r.funcStack[i]
	}
	file := r.mainFile
	if i := depth - 2 - n; i >= 0 {
		file = r.funcFiles[i]
	}
	if file == "" {
		file = "main"
	}
	if withFunc {
		r.outf("%d %s %s\n", line, caller, file)
	} else {
		r.outf("%d %s\n", line, file)
	}
	return exitStatus{}
}

// typeBuiltin implements type [-afptP] name..., and command -v and -V, which
// describe names as type -t and type do but print aliases and keywords their
// own way. It reports the alias, keyword, function, builtin and file a name
// is, in the order the shell looks for them: all of them with -a, else the
// first. -f skips functions, -p prints only paths, and -P searches $PATH even
// for names that are something else. With stdPath, for command -p, it searches
// the standard directories instead.
func (r *Runner) typeBuiltin(name string, args []string, stdPath bool) exitStatus {
	defer r.holdOutput()()
	var all, noFuncs bool
	mode := "" // "-t", "-p", "-P", or "-v" and "-V" for command
	if name == "command" {
		mode, args = args[0], args[1:]
	} else {
		fp := flagParser{remaining: args}
		for fp.more() {
			switch flag := fp.flag(); flag {
			case "-a":
				all = true
			case "-f":
				noFuncs = true
			case "-p", "-P", "-t":
				mode = flag
			default:
				r.errf("type: %s: invalid option\n", flag)
				r.usage("type")
				return exitStatus{code: 2}
			}
		}
		args = fp.args()
	}
	var exit exitStatus
	anyFound := false
	for _, arg := range args {
		// matches are kind and description pairs, as type -t and type print them.
		var matches [][2]string
		if mode != "-P" {
			if als, ok := r.alias[arg]; ok && r.opts[optExpandAliases] {
				desc := fmt.Sprintf("%s is aliased to `%s'", arg, als)
				if mode == "-v" {
					desc = fmt.Sprintf("alias %s=%s", arg, singleQuoted(als))
				}
				matches = append(matches, [2]string{"alias", desc})
			}
			if syntax.IsKeyword(arg) {
				matches = append(matches, [2]string{"keyword", arg + " is a shell keyword"})
			}
			if body := r.Funcs[arg]; body != nil && !noFuncs {
				desc := r.appendFunc([]byte(arg+" is a function\n"), arg, body)
				matches = append(matches, [2]string{"function", string(desc[:len(desc)-1])})
			}
			if r.isBuiltin(arg) {
				matches = append(matches, [2]string{"builtin", arg + " is a shell builtin"})
			}
		}
		if mode == "-p" && len(matches) > 0 && !all {
			continue // not a file: nothing to print, but found
		}
		if mode == "-p" || mode == "-P" {
			matches = nil
		}
		var paths []string
		hashed := false
		switch {
		case all:
			paths = lookPathAll(r.Dir, r.writeEnv, arg)
		case len(matches) > 0:
		case stdPath:
			if path, exec := lookupProgram(r.Dir, r.writeEnv, standardPath, arg); exec {
				paths = []string{path}
			}
		default:
			var path string
			if path, hashed = r.typePath(arg); path != "" {
				paths = []string{path}
			}
		}
		for _, path := range paths {
			desc := arg + " is " + path
			if hashed && (mode == "" || mode == "-V") {
				desc = arg + " is hashed (" + path + ")"
			}
			matches = append(matches, [2]string{"file", desc})
		}
		if len(matches) == 0 {
			exit.code = 1
			if mode == "" || mode == "-V" {
				r.errf("%s: %s: not found\n", name, arg)
			}
			continue
		}
		anyFound = true
		if !all {
			matches = matches[:1]
		}
		for _, m := range matches {
			switch {
			case mode == "-t":
				r.outf("%s\n", m[0])
			case m[0] == "file" && mode != "" && mode != "-V":
				r.outf("%s\n", strings.TrimPrefix(m[1], arg+" is "))
			case mode == "-v" && m[0] != "alias":
				r.outf("%s\n", arg)
			default:
				r.outf("%s\n", m[1])
			}
		}
	}
	if name == "command" {
		// command -v and -V succeed if they found any of the names.
		exit = exitStatus{}
		exit.oneIf(!anyFound)
	}
	return exit
}
