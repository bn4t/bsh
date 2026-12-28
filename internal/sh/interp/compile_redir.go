package interp

import (
	"context"
	"strconv"

	"github.com/bn4t/bsh/internal/sh/syntax"
)

// Commands with the most common redirections are compiled too. As compiled
// words have no side effects, they are all expanded before the first
// redirection, so that until then the interpreter can still run the command.

// redirCode is a compiled redirection.
type redirCode struct {
	rd   *syntax.Redirect
	fd   int
	word *wordCode // what it refers to, or the here-document
	doc  bool      // whether word is a document rather than a single field
}

// pendingRedirs are the redirections of the simple command being run, which
// happen once it expanded its arguments.
type pendingRedirs struct {
	st     *syntax.Stmt
	redirs []redirCode // nil if there are none left to do
	args   []string    // what each of them refers to
	failed bool
	ctx    context.Context
}

// redirs compiles redirections, or returns nil if it can't compile them all.
func (c *compiler) redirs(redirs []*syntax.Redirect) []redirCode {
	codes := make([]redirCode, len(redirs))
	for i, rd := range redirs {
		code := redirCode{rd: rd, fd: defaultFD(rd.Op)}
		if rd.N != nil {
			var err error
			if code.fd, err = strconv.Atoi(rd.N.Value); err != nil || code.fd > maxFD {
				return nil
			}
		}
		switch rd.Op {
		case syntax.Hdoc, syntax.DashHdoc:
			code.word, code.doc = c.document(rd), true
		case syntax.WordHdoc:
			if code.word, code.doc = c.word(rd.Word, false), true; code.word != nil {
				code.word.lit("\n")
			}
		case syntax.RdrIn, syntax.RdrOut, syntax.RdrClob, syntax.AppOut, syntax.RdrInOut,
			syntax.RdrAll, syntax.AppAll, syntax.DplIn, syntax.DplOut:
			code.word = c.word(rd.Word, true)
		}
		if code.word == nil {
			return nil
		}
		codes[i] = code
	}
	return codes
}

// document compiles the body of a here-document.
func (c *compiler) document(rd *syntax.Redirect) *wordCode {
	code := &wordCode{quoted: true}
	if rd.Hdoc == nil {
		return code
	}
	word := hdocWord(rd)
	if hdocQuotedDelim(rd.Word) {
		code.lit(word.Lit())
	} else {
		for _, part := range word.Parts {
			if lit, ok := part.(*syntax.Lit); ok {
				code.lit(c.r.document(&syntax.Word{Parts: []syntax.WordPart{lit}}))
			} else if !c.expansion(code, part, true) {
				return nil
			}
		}
	}
	if hdocNeedsNewline(rd) {
		code.lit("\n")
	}
	return code
}

// redirected compiles a statement with redirections.
func (c *compiler) redirected(s stmtCode) stmtCode {
	switch s.cmd.(type) {
	case nil, *syntax.DeclClause:
		return s
	}
	redirs := c.redirs(s.st.Redirs)
	if redirs == nil {
		return s
	}
	oldUsed := c.usedEffects
	c.usedEffects = false
	cmd := c.stmt(&syntax.Stmt{Position: s.st.Position, Cmd: s.cmd})
	effects := c.usedEffects
	c.usedEffects = c.usedEffects || oldUsed
	if cmd.call && !cmd.redirs {
		return s
	}
	if cm, ok := s.cmd.(*syntax.CallExpr); ok && (effects || len(cm.Args) == 0) {
		// These may change what the redirections refer to, which are expanded
		// before the command here.
		for i := range redirs {
			if _, ok := redirs[i].word.constStr(); !ok {
				return s
			}
		}
	}
	s.simple, s.call = cmd.simple, cmd.call
	s.run = func(r *Runner, ctx context.Context) {
		args, ok := r.expandRedirs(redirs)
		if !ok {
			r.interpreted(func() { r.redirectedCmd(ctx, s.st) })
			return
		}
		m := r.markRedirs()
		old := r.pending
		r.pending = pendingRedirs{st: s.st, redirs: redirs, args: args, ctx: ctx}
		if cmd.call {
			if cmd.leaf != nil {
				code, ok := cmd.leaf(r)
				if !ok {
					// It didn't get to the redirections either.
					r.pending = old
					r.interpreted(func() { r.redirectedCmd(ctx, s.st) })
					return
				}
				r.exit.code = code
			} else {
				cmd.run(r, ctx)
			}
			if r.pending.redirs != nil {
				r.applyPending()
			}
		} else if r.applyPending() {
			ok := false
			if cmd.leaf != nil {
				r.exit.code, ok = cmd.leaf(r)
			} else if cmd.run != nil {
				cmd.run(r, ctx)
				ok = true
			}
			if !ok {
				r.exit.code = 0
				r.interpreted(func() { r.command(ctx, s.cmd) })
				if _, ok := s.cmd.(*syntax.Subshell); ok {
					r.pipeStatus = append(r.pipeStatus[:0], int(r.exit.code))
				}
			}
		}
		failed := r.pending.failed
		r.pending = old
		r.execHolds = nil
		r.undoRedirs(m)
		r.endHolds(m.holds)
		if len(r.keptFiles) > 0 {
			r.dropKeptFiles()
		}
		if failed {
			r.exit.code = 1
			if !s.simple {
				r.pipeStatus = append(r.pipeStatus[:0], 1)
			}
			if s.compound && !s.negated && !r.noErrExit && r.opts[optErrExit] {
				r.exit.exiting = true // unlike when a command within it failed
			}
		}
	}
	return s
}

// expandRedirs expands what redirections refer to.
func (r *Runner) expandRedirs(redirs []redirCode) ([]string, bool) {
	args := make([]string, len(redirs))
	for i := range redirs {
		code := &redirs[i]
		if code.doc {
			str, ok := code.word.str(r)
			if !ok {
				return nil, false
			}
			args[i] = str
			continue
		}
		str, exists, ok := code.word.field(r)
		if !ok || !exists {
			return nil, false
		}
		args[i] = str
	}
	return args, true
}

// applyPending applies the current command's redirections like
// [Runner.redirect], reporting false if one of them failed.
func (r *Runner) applyPending() bool {
	p := &r.pending
	redirs, st := p.redirs, p.st
	p.redirs = nil
	sole := soleRedir(st.Redirs)
	if sole >= 0 && !r.onlyReads(st.Cmd) {
		sole = -1
	}
	n := len(r.holds)
	for i := range redirs {
		if err := r.redir(p.ctx, redirs[i].rd, redirs[i].fd, p.args[i], i == sole); err != nil {
			r.redirErr(p.args[i], err)
			p.failed = true
			return false
		}
	}
	if _, ok := st.Cmd.(*syntax.CallExpr); ok {
		r.holdForExec(n)
	}
	return true
}
