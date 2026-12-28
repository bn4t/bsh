package expand

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/bn4t/bsh/internal/sh/internal"
	"github.com/bn4t/bsh/internal/sh/pattern"
)

// globber finds the paths which match a pattern.
type globber struct {
	*expander
	sep  string // between the parts of a path
	base string // which relative paths start from
	ps   internal.Paths
	mode pattern.Mode
}

// globPath is a path which matches the parts of a pattern up to some point.
// It ends with a separator unless those are all of the parts.
type globPath struct {
	path string
	dir  bool // whether it is known to be a directory
}

// glob returns the paths which match a pattern, sorted.
func (e *expander) glob(base, pat string) ([]string, error) {
	g := globber{expander: e, base: base, ps: internal.PathsFor(base), mode: pattern.Filenames | extGlobMode(e.ExtGlob)}
	g.sep = g.ps.Separator()
	if e.NoCaseGlob {
		g.mode |= pattern.NoGlobCase
	}
	ignore := globIgnore(e.envGet("GLOBIGNORE"), g.mode)
	if e.DotGlob || ignore != nil {
		g.mode |= pattern.GlobLeadingDot
	}
	if g.sep != "/" {
		// So that splitting Unix paths on Windows works as well.
		pat = filepath.FromSlash(pat)
	}
	parts := strings.Split(pat, g.sep)
	first := slices.IndexFunc(parts, func(part string) bool { return pattern.HasMeta(part, g.mode) })
	if first < 0 {
		return nil, nil
	}
	parts = append(parts[:first], g.squeeze(parts[first:])...)
	paths := []globPath{{dir: true}}
	for i := 0; i < len(parts); i++ {
		last := i == len(parts)-1
		var err error
		if !pattern.HasMeta(parts[i], g.mode) {
			// Go over all parts up to the next pattern at once. Reading the
			// directory for that one will tell whether they exist.
			var names strings.Builder
			for ; i < len(parts) && !pattern.HasMeta(parts[i], g.mode); i++ {
				names.WriteString(unescapeMeta(parts[i]))
				if i < len(parts)-1 {
					names.WriteString(g.sep)
				}
			}
			for j := range paths {
				paths[j].path += names.String()
				paths[j].dir = paths[j].dir && names.Len() == 0 // as for */
			}
			if i == len(parts) {
				paths = slices.DeleteFunc(paths, func(p globPath) bool { return !p.dir && !g.exists(p.path) })
			}
			i--
		} else if len(parts[i]) > internal.MaxPatternSize {
			return nil, nil // no file name is nearly as long
		} else if parts[i] == "**" && e.GlobStar {
			w := globWalk{prefix: i == first, files: last, links: !last && parts[i+1] == ""}
			if !last && pattern.HasMeta(parts[i+1], g.mode) && len(parts[i+1]) <= internal.MaxPatternSize {
				// Look for the next part while at it, rather than reading
				// each directory again.
				i++
				w.next, w.last = internal.CompilePattern(parts[i], g.mode), i == len(parts)-1
			}
			paths, err = g.walk(paths, w)
		} else {
			paths, err = g.match(paths, internal.CompilePattern(parts[i], g.mode), last)
		}
		if err != nil || len(paths) == 0 {
			return nil, err
		}
	}
	matches := make([]string, 0, len(paths))
	for _, p := range paths {
		// "**" also matches nothing at all, resulting in an empty path.
		if p.path != "" && !slices.ContainsFunc(ignore, func(ig []*pattern.Pattern) bool { return matchPath(ig, p.path, g.sep) }) {
			matches = append(matches, p.path)
		}
	}
	slices.Sort(matches)
	return matches, nil
}

// match returns the paths of the entries within any of the directories which
// a pattern matches. Unless last is set, they are directories, or symbolic
// links which may refer to one.
func (g *globber) match(dirs []globPath, pat *pattern.Pattern, last bool) (paths []globPath, _ error) {
	for _, dir := range dirs {
		entries, err := g.readDir(dir.path)
		if err != nil {
			return nil, err
		}
		if last && len(dirs) == 1 {
			paths = make([]globPath, 0, len(entries))
		}
		for _, entry := range entries {
			paths = g.add(paths, dir.path, entry, pat, last)
		}
	}
	return paths, nil
}

func (g *globber) add(paths []globPath, dir string, entry fs.DirEntry, pat *pattern.Pattern, last bool) []globPath {
	name, typ := entry.Name(), entry.Type()
	if !last && typ&(os.ModeDir|os.ModeSymlink) == 0 || !pat.Match(name) {
		return paths
	}
	path := dir + name
	if !last {
		path += g.sep
	}
	return append(paths, globPath{path, typ.IsDir()})
}

// globWalk is what to look for when a pattern has "**".
type globWalk struct {
	prefix bool             // whether the paths to start from match no pattern yet
	files  bool             // include all files, as it is the last part
	links  bool             // include symbolic links, which may refer to a directory
	next   *pattern.Pattern // the next part, to match in all directories
	last   bool             // whether that one is the last part
}

// walk returns the given directories and all directories within them, at any
// depth. With a next part, it instead returns what [globber.match] would for
// all of them. Like in Bash, it doesn't follow symbolic links, which may form
// loops.
func (g *globber) walk(dirs []globPath, w globWalk) (paths []globPath, _ error) {
	all := internal.CompilePattern("*", g.mode)
	var stack []globPath
	for _, dir := range slices.Backward(dirs) {
		if !dir.dir && !g.exists(dir.path) {
			continue
		}
		dir.dir = true
		stack = append(stack, dir)
		if w.next == nil {
			if w.files && !w.prefix {
				dir.path = strings.TrimSuffix(dir.path, g.sep)
			}
			paths = append(paths, dir)
		}
	}
	for len(stack) > 0 {
		dir := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		entries, err := g.readDir(dir.path)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if w.next != nil {
				paths = g.add(paths, dir.path, entry, w.next, w.last)
			}
			name, isDir := entry.Name(), entry.IsDir()
			link := w.links && entry.Type()&os.ModeSymlink != 0
			if !isDir && !link && !w.files || !all.Match(name) {
				continue
			}
			path := dir.path + name
			if isDir {
				stack = append(stack, globPath{path + g.sep, true})
			}
			switch {
			case w.next != nil:
			case w.files:
				paths = append(paths, globPath{path, isDir})
			default:
				paths = append(paths, globPath{path + g.sep, isDir})
			}
		}
	}
	return paths, nil
}

// squeeze removes any parts of a pattern which are empty because of repeated
// slashes, other than a last one, and repeated "**", each of which would walk
// the entire tree and repeat matches.
func (g *globber) squeeze(parts []string) []string {
	squeezed := parts[:0:0]
	for i, part := range parts {
		if part == "" && i < len(parts)-1 ||
			part == "**" && g.GlobStar && len(squeezed) > 0 && squeezed[len(squeezed)-1] == "**" {
			continue
		}
		squeezed = append(squeezed, part)
	}
	return squeezed
}

// readDir returns the entries of a directory, or none if it can't be read.
func (g *globber) readDir(path string) ([]fs.DirEntry, error) {
	entries, err := g.readDir2(g.full(path))
	if _, ok := errors.AsType[*fs.PathError](err); ok {
		return nil, nil // such as when it is a file, or isn't accessible
	}
	return entries, err
}

// full returns the path to use for one that may be relative.
func (g *globber) full(path string) string {
	if !g.ps.IsAbs(path) {
		if path == "" {
			return g.base
		}
		path = pathJoin2(g.sep, g.base, path)
	}
	if trimmed := strings.TrimRight(path, g.sep); trimmed != "" && g.ps.IsAbs(trimmed) {
		return trimmed
	}
	return path
}

func (g *globber) exists(path string) bool {
	full := g.full(path)
	wantDir := strings.HasSuffix(path, g.sep)
	if g.Stat != nil {
		info, err := g.Stat(full, wantDir)
		return err == nil && (!wantDir || info.IsDir())
	}
	// We can't use [Config.ReadDir2] on the parent and match the directory
	// entry by name, because short paths on Windows break that.
	_, err := g.readDir2(full)
	if err == nil {
		return true
	}
	// Note that on Windows an ENOTDIR error also satisfies
	// [fs.ErrNotExist], so it must be checked first;
	// see https://github.com/golang/go/issues/46734.
	return !wantDir && (errors.Is(err, syscall.ENOTDIR) || !errors.Is(err, fs.ErrNotExist))
}

// globIgnore compiles the patterns in GLOBIGNORE, which are separated by
// colons, into one for each part of a path. The result is nil if there are none.
func globIgnore(val string, mode pattern.Mode) (pats [][]*pattern.Pattern) {
	mode &^= pattern.Filenames
	start := 0
	for i := 0; i <= len(val); i++ {
		if strings.HasPrefix(val[i:], "[:") {
			// The colons of a class like [:alpha:] don't separate patterns.
			if n := strings.Index(val[i+2:], ":]"); n >= 0 {
				i += n + 3
				continue
			}
		}
		if i < len(val) && val[i] != ':' {
			continue
		}
		if i > start {
			var pat []*pattern.Pattern
			for _, part := range strings.Split(val[start:i], "/") {
				pat = append(pat, internal.CompilePattern(part, mode))
			}
			pats = append(pats, pat)
		}
		start = i + 1
	}
	return pats
}

// matchPath reports whether a pattern for each part matches a path.
func matchPath(pats []*pattern.Pattern, path, sep string) bool {
	for i, pat := range pats {
		part, rest, more := strings.Cut(path, sep)
		if more != (i < len(pats)-1) || !pat.Match(part) {
			return false
		}
		path = rest
	}
	return true
}

// pathJoin2 is a simpler version of [filepath.Join] without cleaning the result,
// since that's needed for globbing.
func pathJoin2(sep, elem1, elem2 string) string {
	if elem1 == "" {
		return elem2
	}
	if strings.HasSuffix(elem1, sep) {
		return elem1 + elem2
	}
	return elem1 + sep + elem2
}

// unescapeMeta returns the single name which a pattern without metacharacters
// matches, removing each backslash which escapes the next character.
// Like in Bash, a trailing backslash is removed as well.
func unescapeMeta(pat string) string {
	if !strings.Contains(pat, `\`) {
		return pat
	}
	var sb strings.Builder
	sb.Grow(len(pat))
	for i := 0; i < len(pat); i++ {
		if pat[i] == '\\' {
			if i++; i == len(pat) {
				break
			}
		}
		sb.WriteByte(pat[i])
	}
	return sb.String()
}
