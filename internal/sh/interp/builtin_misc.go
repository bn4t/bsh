// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// maxLoops is more than how many loops can be nested, for break and continue.
const maxLoops = 1 << 30

// tooManyArgs reports more than one argument to a builtin which takes a
// number. Like in Bash, this abandons the current commands.
func (r *Runner) tooManyArgs(name string) exitStatus {
	r.errf("%s: too many arguments\n", name)
	return exitStatus{code: 2, exiting: true, discarding: true}
}

// numArg parses the number given to a builtin, which may be left out.
func (r *Runner) numArg(name string, args []string) (n int, given bool, exit exitStatus, ok bool) {
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) == 0 {
		return 0, false, exit, true
	}
	n, err := strconv.Atoi(strings.TrimSpace(args[0]))
	if err != nil {
		r.errf("%s: %s: numeric argument required\n", name, args[0])
		return 0, true, exitStatus{code: 2}, false
	}
	if len(args) > 1 {
		return 0, true, r.tooManyArgs(name), false
	}
	return n, true, exit, true
}

// countArg parses the argument of shift, break and continue, 1 by default.
// If it isn't valid, ok is false and the builtin returns exit.
func (r *Runner) countArg(name string, args []string) (n int, exit exitStatus, ok bool) {
	n, given, exit, ok := r.numArg(name, args)
	if !given {
		n = 1
	}
	if !ok && name != "shift" && !exit.exiting {
		// Like in Bash, a script can't go on without knowing which loop to end.
		exit.exiting = true
		exit.discarding = r.interactive
	}
	return n, exit, ok
}

// statusArg parses the argument of exit and return, which is the status of
// the last command by default. It fails with too many arguments, which it
// reports by an exit status which is set to exit.
func (r *Runner) statusArg(name string, args []string) (exit exitStatus) {
	n, given, exit, ok := r.numArg(name, args)
	switch {
	case !ok:
	case !given:
		exit.code = r.lastExit.code
	default:
		exit.code = uint8(n)
	}
	return exit
}

// exitBuiltin implements exit and logout.
func (r *Runner) exitBuiltin(ctx context.Context, args []string) exitStatus {
	n, given, exit, ok := r.numArg("exit", args)
	switch {
	case !ok:
		return exit // like in Bash, the shell goes on
	case given:
		exit.code = uint8(n)
	default:
		exit = r.lastExit
		exit.discarding = false // a Ctrl-Z'd or interrupted command doesn't stop exit
	}
	exit.exiting = true
	if r.inFunc {
		// Like Bash, the EXIT trap still sees the function's variables.
		r.exit = exit
		r.runExitTrap(ctx)
		exit = r.exit
	}
	return exit
}

// readSource finds and reads the file given to source. If that fails, it
// reports the error and returns a status. The path is what BASH_SOURCE shows.
//
// Like in bash, the file's commands neither compete for the rest of it, if it
// is their input too, nor change what follows by writing to it.
func (r *Runner) readSource(ctx context.Context, name, arg string) (src []byte, shown string, status uint8) {
	path := arg
	if !strings.ContainsRune(arg, '/') && r.shopt("sourcepath") {
		if found, err := scriptFromPathDir(r.Dir, r.writeEnv, arg); err == nil {
			path = found
		}
	}
	shown = path // as written, unless found in PATH
	if path == filepath.Join(r.Dir, arg) {
		shown = arg
	}
	// If it isn't in PATH, the open handler still gets a chance to find it,
	// such as in the current directory.
	f, err := r.open(ctx, path, os.O_RDONLY, 0, false)
	if err != nil {
		if pe, ok := errors.AsType[*os.PathError](err); ok {
			r.errf("%s: %s\n", arg, ErrText(pe.Err))
		} else {
			r.errf("source: %v\n", err)
		}
		return nil, "", 1
	}
	defer f.Close()
	if src, err = io.ReadAll(f); err != nil {
		if errors.Is(err, syscall.EISDIR) {
			err = fmt.Errorf("%s: is a directory", arg)
		} else if pe, ok := errors.AsType[*os.PathError](err); ok {
			err = fmt.Errorf("%s: %s", arg, ErrText(pe.Err))
		}
		r.errf("%s: %v\n", name, err)
		return nil, "", 1
	}
	return src, shown, 0
}

// aliasBuiltin implements alias [-p] [name[=value] ...].
func (r *Runner) aliasBuiltin(args []string) (exit exitStatus) {
	defer r.holdOutput()()
	all := len(args) == 0
	fp := flagParser{remaining: args}
	for fp.more() {
		if flag := fp.flag(); flag != "-p" {
			return r.badOption("alias", flag)
		}
		all = true
	}
	show := func(name, text string) {
		dash := ""
		if strings.HasPrefix(name, "-") {
			dash = "-- "
		}
		r.outf("alias %s%s=%s\n", dash, name, singleQuoted(text))
	}
	if all {
		for _, name := range sortedKeys(r.alias) {
			show(name, r.alias[name])
		}
	}
	for _, arg := range fp.args() {
		name, text, ok := strings.Cut(arg, "=")
		if !ok || name == "" {
			if text, ok := r.alias[arg]; ok {
				show(arg, text)
			} else {
				r.errf("alias: %s: not found\n", arg)
				exit.code = 1
			}
			continue
		}
		if strings.ContainsAny(name, "/$`'\"\\|&;()<> \t\n") {
			r.errf("alias: `%s': invalid alias name\n", name)
			exit.code = 1
			continue
		}
		r.unshareAlias()
		if r.alias == nil {
			r.alias = make(map[string]string)
		}
		r.alias[name] = text
	}
	return exit
}

// unaliasBuiltin implements unalias [-a] name [name ...].
func (r *Runner) unaliasBuiltin(args []string) (exit exitStatus) {
	fp := flagParser{remaining: args}
	for fp.more() {
		if flag := fp.flag(); flag != "-a" {
			return r.badOption("unalias", flag)
		}
		r.alias, r.sharedAlias = nil, false
		return exit
	}
	names := fp.args()
	if len(names) == 0 {
		r.usage("unalias")
		exit.code = 2
		return exit
	}
	r.unshareAlias()
	for _, name := range names {
		if _, ok := r.alias[name]; !ok {
			r.errf("unalias: %s: not found\n", name)
			exit.code = 1
			continue
		}
		delete(r.alias, name)
	}
	return exit
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// umaskBuiltin implements umask [-p] [-S] [mode].
func (r *Runner) umaskBuiltin(args []string) (exit exitStatus) {
	asCommand, symbolic := false, false
	fp := flagParser{remaining: args}
	for fp.more() {
		switch flag := fp.flag(); flag {
		case "-p":
			asCommand = true
		case "-S":
			symbolic = true
		default:
			return r.badOption("umask", flag)
		}
	}
	if rest := fp.args(); len(rest) > 0 {
		mask, err := parseUmask(r.umask, rest[0])
		if err != nil {
			r.errf("umask: %v\n", err)
			exit.code = 1
			return exit
		}
		r.umask = mask
		umaskSet.Store(true)
		if symbolic {
			r.out(umaskString(mask) + "\n")
		}
		return exit
	}
	mode, prefix := fmt.Sprintf("%04o", r.umask), "umask "
	if symbolic {
		mode, prefix = umaskString(r.umask), "umask -S "
	}
	if !asCommand {
		prefix = ""
	}
	r.out(prefix + mode + "\n")
	return exit
}

// parseUmask parses a umask operand, either octal or symbolic like
// u=rwx,g+w,o-rx. Symbolic clauses modify the permissions which the
// current mask leaves on, and an omitted who means all.
func parseUmask(cur os.FileMode, s string) (os.FileMode, error) {
	if s != "" && s[0] >= '0' && s[0] <= '9' {
		n, err := strconv.ParseUint(s, 8, 32)
		if err != nil || n > 0o7777 {
			return 0, fmt.Errorf("%s: octal number out of range", s)
		}
		return os.FileMode(n) & 0o777, nil
	}
	old := ^cur & 0o777 // which u, g, o and X refer to
	bits := old
	for i := 0; ; i++ { // skipping the comma
		var who os.FileMode
		for ; i < len(s); i++ {
			if s[i] == 'a' {
				who = 0o777
			} else if j := strings.IndexByte("ogu", s[i]); j >= 0 {
				who |= 7 << (3 * j)
			} else {
				break
			}
		}
		if who == 0 {
			who = 0o777
		}
		if i == len(s) || strings.IndexByte("+-=", s[i]) < 0 {
			return 0, fmt.Errorf("`%s': invalid symbolic mode operator", s[i:min(i+1, len(s))])
		}
		for i < len(s) && strings.IndexByte("+-=", s[i]) >= 0 {
			op := s[i]
			var perm os.FileMode
			for i++; i < len(s); i++ {
				if j := strings.IndexByte("xwr", s[i]); j >= 0 {
					perm |= 0o111 << j
				} else if j := strings.IndexByte("ogu", s[i]); j >= 0 {
					perm |= (old >> (3 * j) & 7) * 0o111
				} else if s[i] == 'X' {
					if old&0o111 != 0 {
						perm |= 0o111
					}
				} else if s[i] != 's' && s[i] != 't' {
					break
				}
			}
			switch op {
			case '+':
				bits |= perm & who
			case '-':
				bits &^= perm & who
			case '=':
				bits = bits&^who | perm&who
			}
		}
		if i == len(s) {
			return ^bits & 0o777, nil
		}
		if s[i] != ',' {
			return 0, fmt.Errorf("`%c': invalid symbolic mode character", s[i])
		}
	}
}

var permNames = [8]string{"", "x", "w", "wx", "r", "rx", "rw", "rwx"}

// umaskString renders a mask as umask -S does: the permissions it leaves
// on, not the ones it masks off.
func umaskString(mask os.FileMode) string {
	p := ^mask & 0o777
	return fmt.Sprintf("u=%s,g=%s,o=%s", permNames[p>>6&7], permNames[p>>3&7], permNames[p&7])
}
