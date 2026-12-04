// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// extraFD is a file descriptor numbered 3 or higher, opened by a
// redirection like `3>file`, `exec {fd}<file` or `4>&1`.
type extraFD struct {
	r stdinFile // nil if not open for reading
	w io.Writer // nil if not open for writing

	// cloexec keeps programs from inheriting it, like a coprocess's pipe.
	cloexec bool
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
	r.fds[n] = extraFD{r: rd, w: w}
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
				val := r.envGet(name)
				if base, sub, ok := cutElemSubscript(name); ok {
					val, _ = r.lookupElem(base, sub)
				}
				n, err := strconv.Atoi(val)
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
		if fd.cloexec {
			continue
		}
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

// coproc starts a coprocess like bash: the command runs in the background
// with its stdin and stdout connected to pipes, whose other ends the shell
// gets as descriptors NAME[1] and NAME[0]; NAME_PID is its process ID.
// NAME defaults to COPROC.
func (r *Runner) coproc(ctx context.Context, cc *syntax.CoprocClause) {
	name := "COPROC"
	if cc.Name != nil {
		name = r.literal(cc.Name)
	}
	if !syntax.ValidName(name) {
		r.errf("coproc: `%s': not a valid identifier\n", name)
		r.exit.code = 1
		return
	}
	inR, inW, err := os.Pipe()
	if err != nil {
		r.errf("coproc: %v\n", err)
		r.exit.code = 1
		return
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		r.errf("coproc: %v\n", err)
		r.exit.code = 1
		return
	}
	// The job holds its ends until it is done, so that the shell reads
	// EOF from it then.
	oldIn, oldOut, n := r.stdin, r.stdout, len(r.holds)
	r.stdin, r.stdout = inR, outW
	r.hold(inR, inR)
	r.hold(outW, outW)
	st := *cc.Stmt
	st.Background = true
	r.stmt(ctx, &st)
	r.releaseHolds(n)
	r.stdin, r.stdout = oldIn, oldOut

	// Like bash, the descriptors are taken from 63 down.
	var fds []int
	for fd := 63; fd >= firstVarFD && len(fds) < 2; fd-- {
		if _, used := r.fds[fd]; !used {
			fds = append(fds, fd)
		}
	}
	if len(fds) < 2 {
		outR.Close()
		inW.Close()
		r.errf("coproc: no free file descriptors\n")
		r.exit.code = 1
		return
	}
	r.setFD(fds[0], outR, nil) // copies the shared map
	r.fds[fds[0]] = extraFD{r: outR, cloexec: true}
	r.fds[fds[1]] = extraFD{w: inW, cloexec: true}
	if r.coprocFiles == nil {
		r.coprocFiles = make(map[int]*os.File)
	}
	r.coprocFiles[fds[0]], r.coprocFiles[fds[1]] = outR, inW
	r.setVar(name, expand.Variable{Set: true, Kind: expand.Indexed,
		List: []string{strconv.Itoa(fds[0]), strconv.Itoa(fds[1])}})
	r.setVarString(name+"_PID", r.lookupVar("!").String())
}

// closeCoprocFDs closes the coprocess pipe ends which exec closed or
// replaced, so that e.g. the coprocess reads EOF.
func (r *Runner) closeCoprocFDs() {
	for fd, f := range r.coprocFiles {
		if cur, ok := r.fds[fd]; !ok || (cur.r != f && cur.w != io.Writer(f)) {
			f.Close()
			delete(r.coprocFiles, fd)
		}
	}
}
