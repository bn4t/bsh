package shell

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// dirCache remembers what directories contain, so that completing or suggesting
// something while the user types doesn't read a large one for every key.
type dirCache struct {
	mu   sync.Mutex
	dirs map[string]*dirList
}

type dirList struct {
	entries []dirEntry // by name
	mod     time.Time  // when the directory was changed last
	read    time.Time
}

type dirEntry struct {
	name string
	typ  os.FileMode
	exec int8 // whether it is an executable file: 1 or -1, or 0 if not known
}

// list returns the entries of a directory. The caller must hold c.mu for as
// long as it uses them.
func (c *dirCache) list(dir string) []dirEntry {
	if dir == "" {
		dir = "."
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil
	}
	l := c.dirs[dir]
	// File systems with coarse timestamps may give two changes the same one.
	if l != nil && l.mod.Equal(info.ModTime()) && l.read.Sub(l.mod) > 20*time.Millisecond && time.Since(l.read) < time.Minute {
		return l.entries
	}
	l = &dirList{mod: info.ModTime(), read: time.Now()}
	entries, _ := os.ReadDir(dir)
	l.entries = make([]dirEntry, len(entries))
	for i, e := range entries {
		l.entries[i] = dirEntry{name: e.Name(), typ: e.Type()}
	}
	if c.dirs == nil {
		c.dirs = map[string]*dirList{}
	}
	c.dirs[dir] = l
	return l.entries
}

// clear forgets everything.
func (c *dirCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dirs = nil
}

// withPrefix returns the entries whose name starts with prefix.
func withPrefix(entries []dirEntry, prefix string) []dirEntry {
	byName := func(e dirEntry, name string) int { return strings.Compare(e.name, name) }
	first, _ := slices.BinarySearchFunc(entries, prefix, byName)
	entries = entries[first:]
	n := 0
	for n < len(entries) && strings.HasPrefix(entries[n].name, prefix) {
		n++
	}
	return entries[:n]
}

// commandCache finds programs in $PATH.
type commandCache struct {
	dirs dirCache

	mu    sync.Mutex
	path  string
	known map[string]commandSeen
}

type commandSeen struct {
	exists bool
	at     time.Time
}

// has reports whether there is a program with a name. The highlighter asks for
// every command on the line whenever a key is pressed, so it is remembered for
// a while. It doesn't need to know what else $PATH has, which takes long to
// find out.
func (c *commandCache) has(path, name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.known == nil || c.path != path || len(c.known) > 1000 {
		c.path, c.known = path, map[string]commandSeen{}
	}
	if s, ok := c.known[name]; ok && time.Since(s.at) < 5*time.Second {
		return s.exists
	}
	exists := slices.ContainsFunc(filepath.SplitList(path), func(dir string) bool { return isExecutable(dir, name) })
	c.known[name] = commandSeen{exists, time.Now()}
	return exists
}

func isExecutable(dir, name string) bool {
	fi, err := os.Stat(filepath.Join(dir, name))
	return err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0
}

// find calls fn for the programs whose names start with prefix, some of them
// several times. If want isn't nil, only those for which it returns true count,
// which it finds out before looking at the file.
func (c *commandCache) find(path, prefix string, want func(name string) bool, fn func(name string)) {
	c.dirs.mu.Lock()
	defer c.dirs.mu.Unlock()
	for _, dir := range filepath.SplitList(path) {
		entries := withPrefix(c.dirs.list(dir), prefix)
		for i := range entries {
			e := &entries[i]
			if e.typ.IsDir() || want != nil && !want(e.name) {
				continue
			}
			if e.exec == 0 {
				e.exec = -1
				if isExecutable(dir, e.name) {
					e.exec = 1
				}
			}
			if e.exec > 0 {
				fn(e.name)
			}
		}
	}
}
