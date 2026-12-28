// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp

import (
	"context"
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/bn4t/bsh/internal/sh/expand"
)

// hashTable remembers where the programs that the shell ran are, like bash's,
// so that it doesn't have to search $PATH for them again. As in bash, only
// changing $PATH or hash -r make the shell notice that another program of the
// same name was added since.
type hashTable struct {
	mu      sync.Mutex
	path    string // the value of $PATH which the entries are for
	entries map[string]*hashEntry
}

type hashEntry struct {
	path string
	hits int
}

// find returns the path of a program, or "" if it isn't known. It counts as
// a use of the entry if ran is set.
func (h *hashTable) find(name, path string, ran bool) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.entries[name]
	if e == nil || h.path != path {
		return ""
	}
	if ran {
		e.hits++
	}
	return e.path
}

// ownHash returns the shell's table for a value of $PATH, to be modified.
func (r *Runner) ownHash(path string) *hashTable {
	h := r.hash
	h.mu.Lock()
	defer h.mu.Unlock()
	if r.sharedHash {
		r.hash = &hashTable{path: h.path, entries: make(map[string]*hashEntry, len(h.entries))}
		for name, e := range h.entries {
			clone := *e
			r.hash.entries[name] = &clone
		}
		r.sharedHash = false
		h = r.hash
	}
	if h.path != path || h.entries == nil {
		h.path, h.entries = path, make(map[string]*hashEntry)
	}
	return h
}

// remember adds a program to the shell's table.
func (r *Runner) remember(name, file, path string, hits int) {
	h := r.ownHash(path)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.entries[name] = &hashEntry{path: file, hits: hits}
}

// forget removes a program from the shell's table, reporting whether it was
// in there.
func (r *Runner) forget(name, path string) bool {
	h := r.ownHash(path)
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.entries[name]
	delete(h.entries, name)
	return ok
}

// standardPath is where command -p looks for programs: what getconf PATH
// prints.
const standardPath = "/usr/bin:/bin:/usr/sbin:/sbin"

// findProgram returns the path of the program to run for a command, relative
// to the current directory, or "" if there is none. hashed is set if it comes
// from the hash table.
func (r *Runner) findProgram(hc HandlerContext, name string, stdPath bool) (file string, hashed bool) {
	if strings.ContainsRune(name, '/') || runtime.GOOS == "windows" && strings.ContainsAny(name, `:\`) {
		return name, false
	}
	if stdPath {
		file, _ = lookupProgram(hc.Dir, hc.Env, standardPath, name)
		return file, false
	}
	path := hc.Env.Get("PATH").String()
	// Like bash, PATH=x cmd neither uses nor changes the table.
	temp := r.writeEnv.kind == scopeTemp && r.writeEnv.values.get(r.writeEnv.normalize("PATH")) != nil
	useHash := r.opts[optHashAll] && !temp
	if useHash {
		if file := r.hash.find(name, path, true); file != "" {
			return file, true
		}
	}
	file, exec := lookupProgram(hc.Dir, hc.Env, path, name)
	if useHash && exec && filepath.IsAbs(file) { // others depend on the current directory
		r.remember(name, file, path, 1)
	}
	return file, false
}

// typePath returns the program which the type builtin reports for a name, or
// "" if there is none.
func (r *Runner) typePath(name string) (file string, hashed bool) {
	path := r.envGet("PATH")
	if file := r.hash.find(name, path, false); file != "" {
		return file, true
	}
	if file, exec := lookupProgram(r.Dir, r.writeEnv, path, name); exec {
		return file, false
	}
	return "", false
}

// lookupProgram looks for a program in the directories of path. If there are
// only files which can't be executed, it returns the first one, like bash,
// for the error message which results from running it.
func lookupProgram(dir string, env expand.Environ, path, name string) (file string, exec bool) {
	if name == "" {
		return "", false
	}
	if strings.ContainsRune(name, '/') {
		exec, _ = isExecutable(absPath(dir, name))
		return name, exec
	}
	exts := pathExts(env)
	for elem := range programPaths(env, path, name) {
		full := elem
		if !filepath.IsAbs(elem) {
			full = filepath.Join(dir, elem)
		}
		if exts != nil {
			if found, err := findExecutable("", full, exts); err == nil {
				return found, true
			}
			continue
		}
		exec, exists := isExecutable(full)
		if exec {
			return elem, true
		}
		if exists && file == "" {
			file = elem
		}
	}
	return file, false
}

// programPaths yields the paths which a program may have.
func programPaths(env expand.Environ, path, name string) func(yield func(string) bool) {
	return func(yield func(string) bool) {
		for elem := range strings.SplitSeq(path, string(filepath.ListSeparator)) {
			if rest, ok := strings.CutPrefix(elem, "~"); ok && (rest == "" || rest[0] == '/') {
				// Like bash, also expand a quoted tilde.
				elem = env.Get("HOME").String() + rest
			}
			switch elem {
			case "", ".":
				elem = "./" + name // or else "foo" won't be "./foo"
			default:
				elem = filepath.Join(elem, name)
			}
			if !yield(elem) {
				return
			}
		}
	}
}

// lookPathAll returns every executable with a name in $PATH, in order, for
// type -a.
func lookPathAll(dir string, env expand.Environ, name string) []string {
	if strings.ContainsRune(name, '/') {
		if exec, _ := isExecutable(absPath(dir, name)); exec {
			return []string{name}
		}
		return nil
	}
	var files []string
	for elem := range programPaths(env, env.Get("PATH").String(), name) {
		if exec, _ := isExecutable(absPath(dir, elem)); exec {
			files = append(files, elem)
		}
	}
	return files
}

// hashBuiltin implements hash [-lr] [-p path] [-dt] [name ...].
func (r *Runner) hashBuiltin(args []string) exitStatus {
	defer r.holdOutput()()
	var exit exitStatus
	if !r.opts[optHashAll] {
		r.errf("hash: hashing disabled\n")
		exit.code = 1
		return exit
	}
	fp := flagParser{remaining: args}
	var reset, del, show, reusable bool
	setPath := ""
	for fp.more() {
		switch flag := fp.flag(); flag {
		case "-r":
			reset = true
		case "-d":
			del = true
		case "-t":
			show = true
		case "-l":
			reusable = true
		case "-p":
			if setPath = fp.value(); setPath == "" {
				r.errf("hash: -p: option requires an argument\n")
				r.usage("hash")
				exit.code = 2
				return exit
			}
		default:
			return r.badOption("hash", flag)
		}
	}
	names := fp.args()
	path := r.envGet("PATH")
	if reset {
		h := r.ownHash(path)
		h.mu.Lock()
		clear(h.entries)
		h.mu.Unlock()
	}
	switch {
	case len(names) > 0:
	case setPath != "":
		r.usage("hash")
		exit.code = 2
		return exit
	case show || del:
		r.errf("hash: %s: option requires an argument\n", map[bool]string{true: "-t", false: "-d"}[show])
		exit.code = 1
		return exit
	case reset:
		return exit
	default:
		r.listHash(path, reusable)
		return exit
	}
	for _, name := range names {
		switch {
		case show:
			file := r.hash.find(name, path, false)
			switch {
			case file == "":
				r.errf("hash: %s: not found\n", name)
				exit.code = 1
			case reusable:
				r.outf("builtin hash -p %s %s\n", file, name)
			case len(names) > 1:
				r.outf("%s\t%s\n", name, file)
			default:
				r.outf("%s\n", file)
			}
		case setPath != "":
			if info, err := r.stat(context.Background(), setPath); err == nil && info.IsDir() {
				r.errf("hash: %s: Is a directory\n", setPath)
				exit.code = 1
				continue
			}
			r.remember(name, setPath, path, 0)
		case del:
			if !r.forget(name, path) {
				r.errf("hash: %s: not found\n", name)
				exit.code = 1
			}
		case strings.ContainsRune(name, '/') || r.isBuiltin(name) || r.Funcs[name] != nil:
			// not something to look for
		default:
			file, exec := lookupProgram(r.Dir, r.writeEnv, path, name)
			if !exec {
				r.errf("hash: %s: not found\n", name)
				exit.code = 1
				continue
			}
			r.remember(name, file, path, 0)
		}
	}
	return exit
}

func (r *Runner) listHash(path string, reusable bool) {
	h := r.hash
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.entries) == 0 || h.path != path {
		if !reusable {
			r.out("hash: hash table empty\n")
		}
		return
	}
	if !reusable {
		r.out("hits\tcommand\n")
	}
	for _, name := range slices.Sorted(maps.Keys(h.entries)) {
		if e := h.entries[name]; reusable {
			r.outf("builtin hash -p %s %s\n", e.path, name)
		} else {
			r.outf("%4d\t%s\n", e.hits, e.path)
		}
	}
}
