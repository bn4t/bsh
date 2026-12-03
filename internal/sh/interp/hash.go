// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp

import (
	"slices"
	"strings"
	"sync"
)

// hashTable remembers the programs the shell ran, like bash's. Paths are
// looked up when listed rather than when a program runs, which already
// looked it up.
type hashTable struct {
	mu      sync.Mutex
	entries map[string]*hashEntry
}

type hashEntry struct {
	path string // set by hash -p or when listed
	hits int
}

func (h *hashTable) ran(name string) {
	if strings.ContainsRune(name, '/') {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.entries == nil {
		h.entries = map[string]*hashEntry{}
	}
	e := h.entries[name]
	if e == nil {
		e = &hashEntry{}
		h.entries[name] = e
	}
	e.hits++
}

// hashBuiltin implements hash [-lrt] [-d] [-p path] [name ...].
func (r *Runner) hashBuiltin(args []string) exitStatus {
	var exit exitStatus
	h := r.hash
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
				exit.code = 2
				return exit
			}
		default:
			r.errf("hash: %s: invalid option\n", flag)
			r.errf("hash: usage: hash [-lr] [-p pathname] [-dt] [name ...]\n")
			exit.code = 2
			return exit
		}
	}
	names := fp.args()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.entries == nil {
		h.entries = map[string]*hashEntry{}
	}
	if reset {
		clear(h.entries)
	}
	resolve := func(name string) (string, bool) {
		e := h.entries[name]
		if e == nil {
			return "", false
		}
		if e.path == "" {
			path, err := LookPathDir(r.Dir, r.writeEnv, name)
			if err != nil {
				return "", false
			}
			e.path = path
		}
		return e.path, true
	}
	if len(names) == 0 {
		if reset {
			return exit
		}
		if len(h.entries) == 0 {
			r.out("hash: hash table empty\n")
			return exit
		}
		if !reusable {
			r.out("hits\tcommand\n")
		}
		for _, name := range slices.Sorted(func(yield func(string) bool) {
			for n := range h.entries {
				if !yield(n) {
					return
				}
			}
		}) {
			path, ok := resolve(name)
			if !ok {
				continue
			}
			if reusable {
				r.outf("builtin hash -p %s %s\n", path, name)
			} else {
				r.outf("%4d\t%s\n", h.entries[name].hits, path)
			}
		}
		return exit
	}
	for _, name := range names {
		switch {
		case setPath != "":
			h.entries[name] = &hashEntry{path: setPath}
		case del:
			if h.entries[name] == nil {
				r.errf("hash: %s: not found\n", name)
				exit.code = 1
			}
			delete(h.entries, name)
		case show:
			path, ok := resolve(name)
			if !ok {
				r.errf("hash: %s: not found\n", name)
				exit.code = 1
				continue
			}
			if len(names) > 1 {
				r.outf("%s\t%s\n", name, path)
			} else {
				r.outf("%s\n", path)
			}
		default:
			if r.isBuiltin(name) || r.Funcs[name] != nil {
				continue
			}
			path, err := LookPathDir(r.Dir, r.writeEnv, name)
			if err != nil {
				r.errf("hash: %s: not found\n", name)
				exit.code = 1
				continue
			}
			h.entries[name] = &hashEntry{path: path}
		}
	}
	return exit
}
