// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp

import (
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/bn4t/bsh/internal/sh/syntax"
)

// extraFD is a file descriptor numbered 3 or higher, opened by a
// redirection like `3>file`, `exec {fd}<file` or `4>&1`.
type extraFD struct {
	r stdinFile // nil if not open for reading
	w io.Writer // nil if not open for writing
}

// firstVarFD is the lowest descriptor allocated for {var}>file, like bash.
const firstVarFD = 10

// maxFD bounds descriptor numbers, which programs receive as a dense list.
const maxFD = 1023

// getFD returns the reader and writer behind a descriptor number.
func (r *Runner) getFD(n int) (stdinFile, io.Writer, bool) {
	switch n {
	case 0:
		return r.stdin, nil, true
	case 1:
		return nil, r.stdout, true
	case 2:
		return nil, r.stderr, true
	}
	fd, ok := r.fds[n]
	return fd.r, fd.w, ok
}

// setFD makes descriptor n refer to the given reader and writer; both nil
// closes it.
func (r *Runner) setFD(n int, rd stdinFile, w io.Writer) {
	switch n {
	case 0:
		r.stdin = rd
		return
	case 1, 2:
		if w == nil {
			w = io.Discard // a closed output
		}
		if n == 1 {
			r.stdout = w
		} else {
			r.stderr = w
		}
		return
	}
	r.fds = maps.Clone(r.fds) // shared with subshells and saved states
	if rd == nil && w == nil {
		delete(r.fds, n)
		return
	}
	if r.fds == nil {
		r.fds = make(map[int]extraFD)
	}
	r.fds[n] = extraFD{rd, w}
}

// redirFD resolves the descriptor a redirection applies to: its number,
// the default for its operator, or a new one for {var}, which is stored in
// the variable.
func (r *Runner) redirFD(rd *syntax.Redirect) (int, error) {
	if rd.N == nil {
		switch rd.Op {
		case syntax.RdrIn, syntax.DplIn, syntax.RdrInOut, syntax.WordHdoc, syntax.Hdoc, syntax.DashHdoc:
			return 0, nil
		}
		return 1, nil
	}
	val := rd.N.Value
	if name, ok := strings.CutPrefix(val, "{"); ok {
		name = strings.TrimSuffix(name, "}")
		if rd.Op == syntax.DplOut || rd.Op == syntax.DplIn {
			if arg := r.literal(rd.Word); arg == "-" {
				// {var}>&- closes the descriptor the variable holds.
				n, err := strconv.Atoi(r.envGet(name))
				if err != nil {
					return 0, fmt.Errorf("%s: ambiguous redirect", val)
				}
				return n, nil
			}
		}
		n := firstVarFD
		for ; n <= maxFD; n++ {
			if _, used := r.fds[n]; !used {
				break
			}
		}
		if err := r.setVarString(name, strconv.Itoa(n)); err != nil {
			return 0, err
		}
		return n, nil
	}
	n, err := strconv.Atoi(val)
	if err != nil || n < 0 || n > maxFD {
		return 0, fmt.Errorf("%s: bad file descriptor", val)
	}
	return n, nil
}

// dupFD implements N>&M and N<&M: N becomes a copy of M, or is closed if
// M is "-". Like bash, M may also be followed by "-" to move it.
func (r *Runner) dupFD(n int, arg string, input bool) error {
	if arg == "-" {
		r.setFD(n, nil, nil)
		return nil
	}
	move := strings.HasSuffix(arg, "-")
	m, err := strconv.Atoi(strings.TrimSuffix(arg, "-"))
	if err != nil {
		return fmt.Errorf("%s: ambiguous redirect", arg)
	}
	rd, w, ok := r.getFD(m)
	if !ok || (input && rd == nil && m != 0) || (!input && w == nil) {
		return fmt.Errorf("%d: bad file descriptor", m)
	}
	if input && rd == nil {
		if f, isFile := w.(*os.File); isFile {
			rd = f
		}
	}
	if !input && w == nil {
		w = rd
	}
	if n == 0 && rd == nil {
		if f, isFile := w.(*os.File); isFile {
			rd = f // like dup2, the descriptor keeps both directions
		}
	}
	r.setFD(n, rd, w)
	if move && m != n {
		r.setFD(m, nil, nil)
	}
	return nil
}

// extraFiles returns the files to give a program as descriptors 3 and up:
// files[i] becomes descriptor 3+i. Writers which aren't files are fed
// through pipes: started closes the program's ends once it started, and
// done waits for the copies once it exited.
func (r *Runner) extraFiles() (files []*os.File, started, done func(), err error) {
	var toClose []*os.File
	var copiers sync.WaitGroup
	started = func() {
		for _, f := range toClose {
			f.Close()
		}
		toClose = nil
	}
	done = copiers.Wait
	for _, n := range slices.Sorted(maps.Keys(r.fds)) {
		fd := r.fds[n]
		var f *os.File
		switch {
		case fd.r != nil:
			f = fd.r
		default:
			if wf, ok := fd.w.(*os.File); ok {
				f = wf
				break
			}
			pr, pw, err := os.Pipe()
			if err != nil {
				started()
				return nil, nil, nil, err
			}
			toClose = append(toClose, pw)
			w := fd.w
			copiers.Go(func() {
				io.Copy(w, pr)
				pr.Close()
			})
			f = pw
		}
		for len(files) < n-3 {
			files = append(files, nil)
		}
		files = append(files, f)
	}
	return files, started, done, nil
}
