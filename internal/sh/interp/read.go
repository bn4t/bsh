package interp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/internal"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// readLine reads from stdin until delim, or EOF if delim is -1,
// or until nchars characters if nchars is not negative.
// Unless raw, it drops line continuations and keeps other escapes.
// Like in Bash, NUL bytes are dropped, as no variable can have them.
func (r *Runner) readLine(ctx context.Context, raw bool, delim, nchars int) ([]byte, error) {
	if r.stdin == nil {
		return nil, io.EOF // like /dev/null
	}
	if nchars == 0 {
		if r.stdin == closedFile {
			return nil, io.EOF
		}
		return nil, nil
	}

	line := r.lineBuf[:0]
	defer func() { r.lineBuf = line[:0] }()
	esc := false
	charStart := 0 // where the character being read starts in line

	// Read one byte at a time, so that we don't consume any input past what
	// we return, unless we can give it back or nothing else needs it.
	in := r.input()
	if !r.inCode {
		in.ready = 0 // something else may have read since
	}
	for {
		if err := r.await(ctx, in, delim); err != nil {
			return line, err
		}
		buf, err := in.peek()
		if len(buf) > 1 && nchars < 0 && !esc && delim >= 0 && (raw || delim != '\\') {
			// The common case of a line without any escapes.
			chunk := buf
			end := bytes.IndexByte(chunk, byte(delim))
			if end >= 0 {
				chunk = chunk[:end]
			}
			if (raw || bytes.IndexByte(chunk, '\\') < 0) && bytes.IndexByte(chunk, 0) < 0 {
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
			case b == 0 && delim != 0:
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

// readErr reports an error reading from a descriptor for a builtin,
// other than reaching the end or having to stop.
func (r *Runner) readErr(builtin string, fd int, err error) bool {
	if err == nil || err == io.EOF || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	r.errf("%s: %d: read error: %s\n", builtin, fd, ErrText(err))
	return true
}

// readFrom makes a builtin read from the descriptor given with -u, until the
// function it returns is called.
func (r *Runner) readFrom(builtin string, fd int) (restore func(), ok bool) {
	if fd == 0 {
		return func() {}, true
	}
	src, ok := r.getFD(fd)
	if !ok || src.r == nil {
		r.errf("%s: %d: invalid file descriptor: %s\n", builtin, fd, ErrText(syscall.EBADF))
		return nil, false
	}
	old := r.stdin
	r.stdin = src.r
	return func() { r.stdin = old }, true
}

// parseTimeout parses a number of seconds like 1, .5 or 2.25, as read -t and
// TMOUT accept it.
func parseTimeout(s string) (time.Duration, bool) {
	s = strings.TrimPrefix(s, "+")
	secs, frac, _ := strings.Cut(s, ".")
	if strings.Trim(secs, "0123456789") != "" || strings.Trim(frac, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.ParseFloat("0"+secs+"."+frac+"0", 64)
	if err != nil {
		return 0, false
	}
	const longest = 1 << 30 // decades, but no overflow
	return time.Duration(min(n, longest) * float64(time.Second)), true
}

// arrayTarget returns the variable which a builtin replaces the elements of,
// reporting any error.
func (r *Runner) arrayTarget(builtin, name string) (string, expand.Variable, bool) {
	name, vr := r.resolveName(name)
	switch {
	case vr.ReadOnly:
		r.errf("%s: readonly variable\n", name)
		return "", vr, false
	case vr.Kind == expand.Associative:
		r.errf("%s: %s: not an indexed array\n", builtin, name)
		return "", vr, false
	}
	return name, expand.Variable{
		Set: true, Kind: expand.Indexed,
		Exported: vr.Exported, Integer: vr.Integer, Lower: vr.Lower, Upper: vr.Upper,
	}, true
}

// mapfileBuiltin implements mapfile, which reads lines into an array.
func (r *Runner) mapfileBuiltin(ctx context.Context, pos syntax.Pos, builtin string, args []string) (exit exitStatus) {
	failf := func(code uint8, format string, args ...any) exitStatus {
		r.errf(format, args...)
		exit.code = code
		return exit
	}
	dropDelim, delim := false, byte('\n')
	count, skip, fd := 0, 0, 0
	origin, quantum := -1, 5000 // the default of bash
	callback := ""
	fp := flagParser{remaining: args}
	for fp.more() {
		flag := fp.flag()
		switch flag {
		case "-t":
			dropDelim = true
			continue
		case "-d", "-n", "-s", "-O", "-u", "-C", "-c":
		default:
			return failf(2, "%s: %s: invalid option\n", builtin, flag)
		}
		value, ok := fp.optValue()
		if !ok {
			return failf(2, "%s: %s: option requires an argument\n", builtin, flag)
		}
		switch flag {
		case "-d":
			// Like Bash, only the first byte is used,
			// and an empty delimiter means NUL.
			delim = 0
			if value != "" {
				delim = value[0]
			}
			continue
		case "-C":
			callback = value
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || n < 0 || flag == "-c" && n == 0 {
			what := "line count"
			switch flag {
			case "-O":
				what = "array origin"
			case "-u":
				what = "file descriptor specification"
			case "-c":
				what = "callback quantum"
			}
			return failf(1, "%s: %s: invalid %s\n", builtin, value, what)
		}
		switch flag {
		case "-n":
			count = n
		case "-s":
			skip = n
		case "-O":
			origin = n
		case "-u":
			fd = n
		case "-c":
			quantum = n
		}
	}

	name := "MAPFILE"
	if args := fp.args(); len(args) > 0 { // others are ignored
		name = args[0]
	}
	if name == "" {
		return failf(2, "%s: empty array variable name\n", builtin)
	} else if !syntax.ValidName(name) {
		exit.code = r.invalidIdent(builtin, name)
		return exit
	}
	restore, ok := r.readFrom(builtin, fd)
	if !ok {
		exit.code = 1
		return exit
	}
	defer restore()
	name, vr, ok := r.arrayTarget(builtin, name)
	if !ok {
		exit.code = 1
		return exit
	}

	in := r.input()
	if callback == "" && count == 0 && in.mode == inputBytes {
		// It reads everything there is, so nothing else could get the rest.
		in = newSoleInput(r.stdin, false)
	}
	// Assign one line at a time if anything could notice, or if other
	// elements stay as they are.
	each := callback != "" || origin >= 0
	if origin < 0 || r.lookupVar(name).Kind == expand.Unknown {
		if err := r.setVar(name, vr); err != nil {
			exit.code = 1
			return exit
		}
	}
	index, size := max(origin, 0), 0
	var failed error
	err := r.readLines(ctx, in, delim, each, func(line string) bool {
		if skip > 0 {
			skip--
			return true
		}
		if dropDelim && line[len(line)-1] == delim {
			line = line[:len(line)-1]
		}
		if i := strings.IndexByte(line, 0); i >= 0 {
			line = line[:i] // like for any string in bash
		}
		if size += len(line); size > internal.MaxExpandSize {
			failed = errReadTooLarge
			return false
		}
		if !each {
			if len(vr.List) == cap(vr.List) {
				// Double it, as append grows a large one by less and
				// copies it more often.
				vr.List = slices.Grow(vr.List, len(vr.List)+4)
			}
			vr.List = append(vr.List, line)
			// Above the limit, setting the variable fails.
			return len(vr.List) != count && len(vr.List) <= internal.MaxExpandFields
		}
		n := index - max(origin, 0) + 1
		if callback != "" && n%quantum == 0 {
			r.syncIO() // the callback may read too
			src := callback + " " + strconv.Itoa(index) + " " + expand.ShellQuote(line)
			r.builtin(ctx, pos, "eval", []string{src})
			if r.stop(ctx) {
				return false
			}
		}
		if failed = r.setElemString(name, strconv.Itoa(index), line); failed != nil {
			return false
		}
		index++
		return n != count
	})
	if failed == errReadTooLarge || err == errReadTooLarge {
		r.expandErr(fmt.Errorf("%s: %w", builtin, errReadTooLarge))
		return exit
	}
	switch {
	case failed != nil || err != nil && ctx.Err() != nil:
		exit.code = 1 // being interrupted leaves the lines read so far
	case each && r.stop(ctx):
		return r.exit
	}
	if !each && r.setVar(name, vr) != nil {
		exit.code = 1
	}
	return exit
}

// readLines calls fn with each line up to and including delim, until it
// returns false or there are no more, which like in bash includes any error.
// Nothing after the lines used is read, unless they are read ahead. With
// single set, fn may use the input too.
func (r *Runner) readLines(ctx context.Context, in *inputBuffer, delim byte, single bool, fn func(line string) bool) error {
	const blockSize = 1 << 12
	var partial []byte // the start of a line
	in.ready = 0
	for {
		if err := r.await(ctx, in, int(delim)); err != nil {
			return err
		}
		buf, err := in.peek()
		if len(buf) == 0 && err != nil {
			if len(partial) > 0 {
				fn(string(partial))
			}
			return nil
		}
		n := bytes.IndexByte(buf, delim) + 1
		if n == 0 {
			partial = append(partial, buf...)
			in.pos += len(buf)
			if len(partial) > internal.MaxExpandSize {
				return errReadTooLarge
			}
			continue
		}
		if len(partial) > 0 || single {
			line := string(append(partial, buf[:n]...))
			partial = partial[:0]
			if err := r.consume(in, n); err != nil {
				return err
			}
			if !fn(line) {
				return nil
			}
			continue
		}
		// Lines share a string, but not a large one, as any line keeps
		// all of it in memory.
		n = max(n, bytes.LastIndexByte(buf[:min(len(buf), blockSize)], delim)+1)
		for block := string(buf[:n]); block != ""; {
			end := strings.IndexByte(block, delim) + 1
			in.pos += end
			if !fn(block[:end]) {
				return r.consume(in, 0)
			}
			block = block[end:]
		}
	}
}

// echoEscapes replaces the escape sequences which echo -e supports, which
// aren't quite those of printf. It reports whether there is a \c, which stops
// all output.
func echoEscapes(s string) (string, bool) {
	i := strings.IndexByte(s, '\\')
	if i < 0 {
		return s, false
	}
	buf := append(make([]byte, 0, len(s)+1), s[:i]...)
	// digits parses up to n digits after s[i].
	digits := func(n, base int) (val uint64, ok bool) {
		end := i + 1
		for end < len(s) && end <= i+n {
			if _, err := strconv.ParseUint(s[end:end+1], base, 8); err != nil {
				break
			}
			end++
		}
		val, err := strconv.ParseUint(s[i+1:end], base, 32)
		i = end - 1
		return val, err == nil
	}
	for ; i < len(s); i++ {
		if s[i] != '\\' || i+1 == len(s) {
			buf = append(buf, s[i])
			continue
		}
		i++
		c := s[i]
		if j := strings.IndexByte(`abeEfnrtv\`, c); j >= 0 {
			buf = append(buf, "\a\b\x1b\x1b\f\n\r\t\v\\"[j])
			continue
		}
		switch c {
		case 'c':
			return string(buf), true
		case '0':
			n, _ := digits(3, 8)
			buf = append(buf, byte(n))
			continue
		case 'x':
			if n, ok := digits(2, 16); ok {
				buf = append(buf, byte(n))
				continue
			}
		case 'u', 'U':
			max := 4
			if c == 'U' {
				max = 8
			}
			if n, ok := digits(max, 16); ok {
				buf = utf8.AppendRune(buf, rune(n))
				continue
			}
		}
		buf = append(buf, '\\', c)
	}
	return string(buf), false
}
