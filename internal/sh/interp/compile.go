package interp

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/internal"
	"github.com/bn4t/bsh/internal/sh/pattern"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// Loops and functions which run often are compiled into Go closures, which
// know in advance what the interpreter works out each time it runs a command:
// which kind of command it is, how to expand each of its words, and which
// variables it uses.
//
// The interpreter remains what defines how the shell behaves. Compiled code
// only handles the common cases of common commands, and leaves anything else
// to [Runner.stmt], one command at a time: any syntax the compiler doesn't
// know, any value it doesn't expect, all errors, and tracing or traps. This
// works as long as a command decides so before it has any effects.
//
// While compiled code runs, which [Runner.inCode] records, some output may
// not be written yet, and input may be read ahead; see [Runner.syncIO].

const (
	// hotIterations and hotCalls are after how many iterations of a loop or
	// calls of a function it is worth compiling.
	hotIterations = 6
	hotCalls      = 4

	// pollInterval is the number of commands after which compiled code checks
	// for signals and whether it was cancelled.
	pollInterval = 64

	// maxUnits limits how much compiled code is kept.
	maxUnits = 512
)

// codeState is what a [Runner] needs to run compiled code.
type codeState struct {
	// inCode is set while compiled code is running, other than while it is
	// waiting for the interpreter to run a command.
	inCode bool
	// interpret is set when the interpreter must run all commands.
	interpret bool
	// poll counts down to when to call [Runner.pollCode].
	poll int

	units  map[syntax.Node]*codeUnit
	ifsSym *symbol
	// funcGen changes whenever functions or builtins may have changed, so
	// that a name refers to another command; see [Runner.funcsChanged].
	funcGen uint64

	freeScopes []*overlayEnviron // for [Runner.enterScope]
	freeVars   []*namedVariable  // for [Runner.newVar]

	pending pendingRedirs

	codeBuf []byte   // for expanding words
	argBuf  []string // likewise
	numBuf  []byte   // for [Runner.formatInt]
	chars   internal.CharIndex

	undos []undoEntry // see [undoable]

	// params holds the arguments of the running functions which compiled code
	// called, each of which removes its own once it returns.
	params []string
}

// shareCode lets a subshell use the compiled code of r, which doesn't run
// until the subshell is done. This is what makes compiling worth it for
// functions which are mostly called like x=$(f).
func (r *Runner) shareCode(r2 *Runner) {
	r.initCode()
	r2.units, r2.syms, r2.ifsSym = r.units, r.syms, r.ifsSym
	r2.writeEnv.syms = r.syms
	r2.syms.reset() // see [Runner.exitSubshell] too
	n := len(r.codeBuf)
	r2.codeBuf, r2.argBuf = r.codeBuf[n:n:cap(r.codeBuf)], r.argBuf[:0]
}

// lastFuncGen is the last value given to a [codeState.funcGen]. They are never
// reused, as subshells with other functions may share compiled code.
var lastFuncGen atomic.Uint64

func (r *Runner) funcsChanged() { r.funcGen = lastFuncGen.Add(1) }

// codeUnit is a function, loop, or subshell, which may have been compiled.
type codeUnit struct {
	count int // of calls
	code  *stmtCode
	body  []stmtCode // of a subshell
	loop  func(r *Runner, ctx context.Context, items []string)
	file  string // where a function was defined
}

// unit returns the unit for a function's body, a loop, or a subshell.
func (r *Runner) unit(node syntax.Node) *codeUnit {
	u := r.units[node]
	if u == nil {
		if r.units == nil {
			r.units = make(map[syntax.Node]*codeUnit)
		} else if len(r.units) >= maxUnits {
			clear(r.units)
		}
		u = &codeUnit{}
		if st, ok := node.(*syntax.Stmt); ok {
			defFile, _ := r.defFiles.Load(st)
			u.file, _ = defFile.(string)
		}
		r.units[node] = u
	}
	return u
}

func (r *Runner) initCode() {
	if r.syms == nil {
		r.useSyms()
		r.ifsSym = r.syms.symbol("IFS")
	}
	if r.units == nil {
		r.units = make(map[syntax.Node]*codeUnit)
	}
}

func (r *Runner) newCompiler() *compiler {
	r.initCode()
	return &compiler{r: r}
}

// subshellStmts runs the commands of a subshell which the parent shell waits
// for, compiling them after a few times. repeats is whether that is likely, as
// it is part of a loop or function.
func (r *Runner) subshellStmts(ctx context.Context, node syntax.Node, stmts []*syntax.Stmt, repeats bool) {
	if !repeats {
		r.stmts(ctx, stmts)
		return
	}
	u := r.unit(node)
	if u.body == nil {
		if u.count++; u.count <= hotCalls || r.mustInterpret() {
			r.stmts(ctx, stmts)
			return
		}
		u.body = r.newCompiler().stmts(stmts)
	}
	r.runCode(func() { execStmts(r, ctx, u.body) })
}

// mustInterpret reports whether anything is in effect which compiled code
// knows nothing about.
func (r *Runner) mustInterpret() bool {
	if r.opts[optXTrace] || r.opts[optNoExec] || r.callHandler != nil || r.brokenPipe {
		return true
	}
	for cw := r.cmdSubst; cw != nil; cw = cw.parent {
		if cw.failed.Load() {
			return true
		}
	}
	if len(r.traps) > 0 && !r.handlingTrap {
		_, ok := r.traps["DEBUG"]
		return ok
	}
	return false
}

// resumeCode continues with compiled code after the interpreter ran something.
func (r *Runner) resumeCode() {
	r.inCode = true
	r.interpret = r.mustInterpret()
	if r.sigs != nil && r.sigs.any.Load() {
		r.poll = 0
	}
}

// interpreted runs fn, which may have any effects, from compiled code.
func (r *Runner) interpreted(fn func()) {
	r.inCode = false
	r.syncIO()
	fn()
	r.resumeCode()
}

// runCode runs compiled code from the interpreter or from other compiled code.
func (r *Runner) runCode(fn func()) {
	if r.inCode {
		fn()
		return
	}
	r.resumeCode()
	fn()
	r.inCode = false
	r.syncIO()
}

// pollCode reports false if the interpreter must run the next command, such
// as to stop or to run a trap.
func (r *Runner) pollCode(ctx context.Context) bool {
	r.poll = pollInterval
	r.flushDue()
	if r.interpret || r.sigs != nil && r.sigs.any.Load() {
		return false
	}
	if r.stop(ctx) {
		r.interpret = true // to notice in stopCode
		return false
	}
	return true
}

// stopCode is [Runner.stop] for compiled code. Any reason to stop other than
// the exit status also makes the interpreter run all commands.
func (r *Runner) stopCode(ctx context.Context) bool {
	return r.exit.exiting || r.exit.returning || r.interpret && r.stop(ctx)
}

// stmtCode is a compiled statement, having one of leaf and run, or neither if
// the interpreter runs it.
type stmtCode struct {
	st  *syntax.Stmt
	cmd syntax.Command

	// leaf runs a command without any others in it, returning its status. If
	// it reports false, it had no effects and the interpreter must run it.
	leaf func(r *Runner) (uint8, bool)
	// run sets [Runner.exit].
	run func(r *Runner, ctx context.Context)

	line     uint
	negated  bool
	compound bool // see [compoundCmd]
	call     bool // a [syntax.CallExpr]
	redirs   bool // a call which does the redirections in [Runner.pending]
	simple   bool // see [simpleCmd]
}

func (s *stmtCode) exec(r *Runner, ctx context.Context) {
	if r.interpret || r.exit.returning || r.exit.exiting || r.breakEnclosing > 0 || r.contnEnclosing > 0 {
		r.stmt(ctx, s.st)
		return
	}
	if r.poll--; r.poll < 0 && !r.pollCode(ctx) {
		r.stmt(ctx, s.st)
		return
	}
	switch {
	case s.leaf != nil:
		prev := r.curCmd
		if s.simple && !r.handlingTrap {
			r.curCmd = s.cmd
		}
		code, ok := s.leaf(r)
		if !ok {
			r.curCmd = prev
			r.stmt(ctx, s.st)
			return
		}
		r.exit = exitStatus{code: code}
	case s.run != nil:
		if r.stmtDepth >= maxStmtDepth {
			r.stmt(ctx, s.st) // fails
			return
		}
		if s.simple && !r.handlingTrap {
			r.curCmd = s.cmd
		}
		r.stmtDepth++
		oldLine := r.line
		r.line = s.line + r.lineOffset
		r.exit = exitStatus{}
		if s.negated {
			oldNoErrExit := r.noErrExit
			r.noErrExit = true
			s.run(r, ctx)
			r.noErrExit = oldNoErrExit
		} else {
			s.run(r, ctx)
		}
		r.line = oldLine
		r.stmtDepth--
	default:
		r.stmt(ctx, s.st)
		return
	}
	// The same as at the end of [Runner.stmtSync].
	if s.simple {
		r.pipeStatus = append(r.pipeStatus[:0], int(r.exit.code))
	}
	if s.negated {
		if r.exit.ok() {
			r.exit.code = 1
		} else {
			r.exit.clear()
		}
	} else if r.exit.code != 0 && !s.compound && !r.noErrExit && !r.exit.exiting && !r.exit.returning {
		if len(r.traps) > 0 {
			if t, ok := r.trapApplies("ERR", optErrTrace); ok {
				oldLine := r.line
				r.line = s.line + r.lineOffset
				r.interpreted(func() { r.runTrap(ctx, t, "ERR") })
				r.line = oldLine
			}
		}
		if r.opts[optErrExit] {
			r.exit.exiting = true
		}
	}
	r.lastExit = r.exit
}

func execStmts(r *Runner, ctx context.Context, stmts []stmtCode) {
	for i := range stmts {
		stmts[i].exec(r, ctx)
	}
}

// loopBroken runs a loop's commands like [Runner.loopStmtsBroken], other than
// [Runner.inLoop], which [enterLoop] sets for the entire loop.
func loopBroken(r *Runner, ctx context.Context, stmts []stmtCode) bool {
	for i := range stmts {
		stmts[i].exec(r, ctx)
		if r.contnEnclosing > 0 {
			r.contnEnclosing--
			return r.contnEnclosing > 0
		}
		if r.breakEnclosing > 0 {
			r.breakEnclosing--
			return true
		}
	}
	return false
}

func (r *Runner) leaveLoop(oldInLoop bool) {
	r.inLoop = oldInLoop
	if !oldInLoop {
		r.breakEnclosing, r.contnEnclosing = 0, 0
	}
}

func (c *compiler) stmts(stmts []*syntax.Stmt) []stmtCode {
	codes := make([]stmtCode, len(stmts))
	for i, st := range stmts {
		codes[i] = c.stmt(st)
	}
	return codes
}

func (c *compiler) stmt(st *syntax.Stmt) stmtCode {
	s := stmtCode{
		st:       st,
		cmd:      st.Cmd,
		line:     st.Pos().Line(),
		negated:  st.Negated,
		compound: compoundCmd(st.Cmd),
	}
	if st.Background || st.Coprocess || st.Disown {
		return s
	}
	if len(st.Redirs) > 0 {
		return c.redirected(s)
	}
	switch cm := st.Cmd.(type) {
	case *syntax.Block:
		stmts := c.stmts(cm.Stmts)
		s.run = func(r *Runner, ctx context.Context) { execStmts(r, ctx, stmts) }
	case *syntax.BinaryCmd:
		if s.compound {
			s.run = c.andOr(cm)
		}
	case *syntax.IfClause:
		s.run = c.ifClause(cm)
	case *syntax.WhileClause:
		if !cm.Braces && !cm.Short {
			loop := c.while(cm)
			s.run = func(r *Runner, ctx context.Context) { loop(r, ctx, nil) }
		}
	case *syntax.ForClause:
		s.run = c.forClause(cm)
	case *syntax.CaseClause:
		s.run = c.caseClause(cm)
	case *syntax.ArithmCmd:
		s.simple = true
		if fn := c.arithmCmd(cm.X); fn != nil && !cm.Unsigned {
			s.leaf = func(r *Runner) (uint8, bool) {
				n, ok := fn(r)
				return uint8(boolInt(n == 0)), ok
			}
		}
	case *syntax.LetClause:
		s.simple = true
		if len(cm.Exprs) == 1 {
			s.leaf = c.let(cm.Exprs[0], func(l *lastArg) { l.setNode(cm.Exprs[0]) })
		}
	case *syntax.TestClause:
		s.simple = true
		s.leaf = c.testClause(cm)
	case *syntax.DeclClause:
		s.simple = true
		s.run = c.local(cm)
	case *syntax.CallExpr:
		s.simple, s.call = true, true
		if len(cm.Args) == 0 {
			c.assigns(&s, cm)
		} else {
			c.callExpr(&s, cm)
		}
	}
	return s
}

func (c *compiler) andOr(cm *syntax.BinaryCmd) func(*Runner, context.Context) {
	x, y, and := c.stmt(cm.X), c.stmt(cm.Y), cm.Op == syntax.AndStmt
	return func(r *Runner, ctx context.Context) {
		oldNoErrExit := r.noErrExit
		r.noErrExit = true
		x.exec(r, ctx)
		r.noErrExit = oldNoErrExit
		if r.exit.ok() == and {
			y.exec(r, ctx)
		}
	}
}

func (c *compiler) ifClause(cm *syntax.IfClause) func(*Runner, context.Context) {
	type branch struct{ cond, then []stmtCode }
	var branches []branch
	for ; cm != nil; cm = cm.Else {
		branches = append(branches, branch{c.stmts(cm.Cond), c.stmts(cm.Then)})
	}
	return func(r *Runner, ctx context.Context) {
		for i := range branches {
			b := &branches[i]
			oldNoErrExit := r.noErrExit
			r.noErrExit = true
			execStmts(r, ctx, b.cond)
			r.noErrExit = oldNoErrExit
			if r.exit.ok() {
				execStmts(r, ctx, b.then)
				return
			}
			r.exit.clear()
			if r.stopCode(ctx) {
				return
			}
		}
	}
}

func (c *compiler) while(cm *syntax.WhileClause) func(*Runner, context.Context, []string) {
	cond, do, until := c.stmts(cm.Cond), c.stmts(cm.Do), cm.Until
	return func(r *Runner, ctx context.Context, _ []string) {
		oldInLoop := r.inLoop
		r.inLoop = true
		last := r.exit // of the iterations which the interpreter ran, if any
		for !r.stopCode(ctx) {
			oldNoErrExit := r.noErrExit
			r.noErrExit = true
			broken := loopBroken(r, ctx, cond)
			r.noErrExit = oldNoErrExit
			if broken {
				break
			}
			stop := r.exit.ok() == until
			r.exit.clear()
			if stop {
				if r.exit.ok() && !r.stopCode(ctx) {
					r.exit = last
				}
				break
			}
			if loopBroken(r, ctx, do) {
				break
			}
			last = r.exit
		}
		r.leaveLoop(oldInLoop)
	}
}

func (c *compiler) forClause(cm *syntax.ForClause) func(*Runner, context.Context) {
	if cm.Foreach || cm.Short || cm.Select {
		return nil
	}
	switch y := cm.Loop.(type) {
	case *syntax.WordIter:
		loop := c.wordLoop(cm, y)
		if loop == nil {
			return nil
		}
		words, wordsOK := c.words(y.Items)
		return func(r *Runner, ctx context.Context) {
			items, ok := r.Params, true
			if y.InPos.IsValid() && !(len(words) == 1 && words[0].params && words[0].array == nil) {
				items, ok = nil, wordsOK
				if ok {
					items, ok = r.appendFields(nil, words)
				}
				if !ok {
					r.interpreted(func() { items = r.fields(y.Items...) })
				}
			}
			loop(r, ctx, items)
		}
	case *syntax.CStyleLoop:
		loop := c.cStyleLoop(cm, y)
		init := c.sideArithm(y.Init)
		return func(r *Runner, ctx context.Context) {
			if _, ok := init.get(r); ok {
				loop(r, ctx, nil)
			}
		}
	}
	return nil
}

// wordLoop compiles a loop over the given words.
func (c *compiler) wordLoop(cm *syntax.ForClause, y *syntax.WordIter) func(*Runner, context.Context, []string) {
	if y.Name == nil || y.Lparen.IsValid() {
		return nil
	}
	name := y.Name.Value
	s := c.varSymbol(name)
	if s == nil && name != "_" {
		return nil
	}
	do := c.stmts(cm.Do)
	return func(r *Runner, ctx context.Context, items []string) {
		oldInLoop := r.inLoop
		r.inLoop = true
		for _, item := range items {
			if s == nil && !r.interpret {
				r.lastArg.set(item)
			} else if vr := r.modifiableStr(s); vr != nil && !r.interpret && vr.Name == s.name {
				vr.setStr(item) // other than for a nameref, which refers to each item
			} else {
				ok := false
				r.interpreted(func() { ok = r.setLoopVar(y, item) })
				if !ok {
					break
				}
			}
			if loopBroken(r, ctx, do) || r.stopCode(ctx) {
				break
			}
		}
		r.leaveLoop(oldInLoop)
	}
}

// sideArithm compiles an expression of a C-style loop, which reports any
// error itself, returning false. A missing expression counts as true.
func (c *compiler) sideArithm(expr syntax.ArithmExpr) sideInt {
	if expr == nil {
		return sideInt{fast: func(*Runner) (int64, bool) { return 1, true }}
	}
	return sideInt{fast: c.arithmCmd(expr), slow: func(r *Runner) (int64, bool) {
		var n int
		var err error
		r.interpreted(func() { n, err = r.arithm("((", expr) })
		return int64(n), err == nil
	}}
}

// sideInt is an expression which slow evaluates if fast can't.
type sideInt struct{ fast, slow intFunc }

func (x *sideInt) get(r *Runner) (int64, bool) {
	if x.fast != nil {
		if n, ok := x.fast(r); ok {
			return n, true
		}
	}
	return x.slow(r)
}

// cStyleLoop compiles a loop other than its first expression.
func (c *compiler) cStyleLoop(cm *syntax.ForClause, y *syntax.CStyleLoop) func(*Runner, context.Context, []string) {
	cond, post := c.sideArithm(y.Cond), c.sideArithm(y.Post)
	do := c.stmts(cm.Do)
	return func(r *Runner, ctx context.Context, _ []string) {
		oldInLoop := r.inLoop
		r.inLoop = true
		for {
			if n, ok := cond.get(r); !ok || n == 0 {
				break
			}
			if loopBroken(r, ctx, do) || r.stopCode(ctx) {
				break
			}
			if _, ok := post.get(r); !ok {
				break
			}
		}
		r.leaveLoop(oldInLoop)
	}
}

func (c *compiler) caseClause(cm *syntax.CaseClause) func(*Runner, context.Context) {
	word := c.word(cm.Word, false)
	if word == nil {
		return nil
	}
	type item struct {
		patterns []*matcher
		stmts    []stmtCode
		op       syntax.CaseOperator
	}
	items := make([]item, len(cm.Items))
	for i, ci := range cm.Items {
		if ci.Op == syntax.ResumeKorn {
			return nil
		}
		items[i] = item{stmts: c.stmts(ci.Stmts), op: ci.Op}
		for _, pat := range ci.Patterns {
			m := c.matcher(pat)
			if m == nil {
				return nil
			}
			items[i].patterns = append(items[i].patterns, m)
		}
	}
	matches := func(r *Runner, it *item, str string) (res, ok bool) {
		for _, m := range it.patterns {
			if res, ok := m.match(r, str); res || !ok {
				return res, ok
			}
		}
		return false, true
	}
	// Commands may change what later patterns match, by which time it's too
	// late for the interpreter to run the entire command.
	dynamic := slices.ContainsFunc(items, func(it item) bool {
		return it.op == syntax.Resume && slices.ContainsFunc(it.patterns, func(m *matcher) bool { return m.fn == nil })
	})
	if dynamic {
		return nil
	}
	return func(r *Runner, ctx context.Context) {
		str, ok := word.str(r)
		if !ok || r.opts[optNoCaseMatch] {
			r.interpreted(func() { r.otherCmd(ctx, cm) })
			return
		}
		runNext, ran := false, false
		for i := range items {
			it := &items[i]
			if !runNext {
				res, ok := matches(r, it, str)
				if !ok && !ran {
					r.interpreted(func() { r.otherCmd(ctx, cm) })
					return
				}
				if !res {
					continue
				}
			}
			ran = true
			execStmts(r, ctx, it.stmts)
			switch it.op {
			case syntax.Fallthrough:
				runNext = true
			case syntax.Resume:
				runNext = false
			default:
				return
			}
		}
	}
}

// matcher is a compiled pattern as used by case and [[, which has expansions
// if fn is nil.
type matcher struct {
	fn  func(string) bool
	dyn *dynPattern
}

func (c *compiler) matcher(word *syntax.Word) *matcher {
	expansions := false
	syntax.Walk(word, func(node syntax.Node) bool {
		switch node.(type) {
		case *syntax.ParamExp, *syntax.CmdSubst, *syntax.ArithmExp, *syntax.ProcSubst:
			expansions = true
		}
		return true
	})
	if !expansions {
		pat, err := expand.Pattern(c.r.ecfg, word)
		if lit, ok := word.Parts[0].(*syntax.Lit); err != nil || ok && strings.HasPrefix(lit.Value, "~") {
			return nil
		}
		fn, err := internal.ExtendedPatternMatcher(pat, pattern.EntireString|pattern.ExtendedOperators)
		if err != nil {
			return nil
		}
		return &matcher{fn: fn}
	}
	if pat := c.dynPattern(word); pat != nil {
		return &matcher{dyn: pat}
	}
	return nil
}

func (m *matcher) match(r *Runner, str string) (res, ok bool) {
	if m.fn != nil {
		return m.fn(str), true
	}
	return m.dyn.match(r, str)
}

type boolFunc func(r *Runner) (res, ok bool)

// compareFunc compiles a comparison as used in both [[ and [.
func compareFunc(op syntax.BinTestOperator, x, y *wordCode) boolFunc {
	var ints func(m, n int64) bool
	switch op {
	case syntax.TsEql:
		ints = func(m, n int64) bool { return m == n }
	case syntax.TsNeq:
		ints = func(m, n int64) bool { return m != n }
	case syntax.TsLss:
		ints = func(m, n int64) bool { return m < n }
	case syntax.TsLeq:
		ints = func(m, n int64) bool { return m <= n }
	case syntax.TsGtr:
		ints = func(m, n int64) bool { return m > n }
	case syntax.TsGeq:
		ints = func(m, n int64) bool { return m >= n }
	case syntax.TsBefore, syntax.TsAfter:
		return func(r *Runner) (bool, bool) {
			a, ok := x.str(r)
			b, ok2 := y.str(r)
			if op == syntax.TsAfter {
				return a > b, ok && ok2
			}
			return a < b, ok && ok2
		}
	default:
		return nil
	}
	if str, ok := y.constStr(); ok && plainInt(str) {
		if n, ok := expand.ParseArithmNum(str); ok {
			return func(r *Runner) (bool, bool) {
				m, ok := x.testInt(r)
				return ok && ints(m, n), ok
			}
		}
	}
	return func(r *Runner) (bool, bool) {
		m, ok := x.testInt(r)
		if !ok {
			return false, false
		}
		n, ok := y.testInt(r)
		return ints(m, n), ok
	}
}

// testInt returns the value of a word which is a plain number. A variable
// must not be split if it is one, so this works for arguments too.
func (w *wordCode) testInt(r *Runner) (int64, bool) {
	if len(w.parts) == 1 {
		switch p := &w.parts[0]; p.kind {
		case partSym:
			vr := r.sym(p.sym)
			if n, ok := vr.int(); ok && vr.isNum {
				return n, r.defaultIFS() || p.quoted
			}
			return 0, false
		case partInt:
			n, ok := p.int.get(r)
			return n, ok && (p.quoted || r.defaultIFS())
		}
	}
	str, exists, ok := w.field(r)
	if !ok || !exists || !plainInt(str) {
		return 0, false
	}
	return expand.ParseArithmNum(str)
}

func (r *Runner) defaultIFS() bool {
	ifs, ok := r.ifs()
	return ok && ifs == expand.DefaultIFS
}

// setElemSym sets an array element, or appends to it.
func (r *Runner) setElemSym(s *symbol, sub *subscript, val string, add bool) bool {
	vr := r.modifiableSym(s)
	if vr == nil {
		return false
	}
	ref, ok := sub.resolve(r, vr)
	if !ok {
		return false
	}
	if add {
		old, _ := ref.get(vr)
		if val = old + val; len(val) > internal.MaxExpandSize {
			return false
		}
	}
	return r.setElemRef(s, vr, ref, val)
}

// assigns compiles a command with only assignments, like x=1 y=2.
func (c *compiler) assigns(s *stmtCode, cm *syntax.CallExpr) {
	fns := make([]func(r *Runner) bool, len(cm.Assigns))
	for i, as := range cm.Assigns {
		if fns[i] = c.assignOnce(as); fns[i] == nil {
			return
		}
	}
	if len(fns) == 1 {
		fn := fns[0]
		s.redirs = true
		s.leaf = func(r *Runner) (uint8, bool) {
			if !fn(r) {
				return 0, false
			}
			r.lastArg.set("")
			return 0, true
		}
		return
	}
	// What is left to do for the interpreter after each assignment.
	rest := make([]*syntax.CallExpr, len(fns))
	for i := range rest {
		rest[i] = &syntax.CallExpr{Assigns: cm.Assigns[i:]}
	}
	s.run = func(r *Runner, ctx context.Context) {
		for i, fn := range fns {
			if !fn(r) {
				r.interpreted(func() { r.callExpr(ctx, rest[i], nil) })
				return
			}
		}
		r.lastArg.set("")
	}
}

// assign compiles an assignment, which reports false if the interpreter must
// do it instead.
func (c *compiler) assign(as *syntax.Assign) func(r *Runner) bool {
	if as.Naked || as.Name == nil {
		return nil
	}
	s := c.varSymbol(as.Name.Value)
	if s == nil {
		return nil
	}
	if as.Array != nil {
		arr := c.array(as.Array)
		if arr == nil || as.Index != nil {
			return nil
		}
		add := as.Append
		return func(r *Runner) bool { return r.assignArraySym(s, arr, add) }
	}
	word := c.word(as.Value, false)
	if word == nil {
		return nil
	}
	if as.Index != nil {
		sub := c.subscript(as.Index)
		add := as.Append
		return func(r *Runner) bool {
			vr := r.sym(s)
			if vr.Kind != expand.Indexed && vr.Kind != expand.Associative {
				return false
			}
			str, ok := word.str(r)
			return ok && r.setElemSym(s, &sub, str, add)
		}
	}
	if as.Append {
		return func(r *Runner) bool { return r.appendSym(s, word) }
	}
	if len(word.parts) == 1 && word.parts[0].kind == partInt {
		x := word.parts[0].int
		return func(r *Runner) bool {
			n, ok := x.get(r)
			if !ok {
				return false
			}
			vr := r.modifiableNum(s)
			if vr == nil {
				return false
			}
			vr.setNum(n)
			return true
		}
	}
	return func(r *Runner) bool {
		str, ok := word.str(r)
		if !ok {
			return false
		}
		vr := r.modifiableStr(s)
		if vr == nil {
			if vr = r.modifiableNum(s); vr == nil || !plainInt(str) {
				return false
			}
		}
		vr.setStr(str)
		return true
	}
}

// arrayCode is a compiled array like (a b) or ([k]=v), of which either all
// elements have a subscript or none.
type arrayCode struct {
	words []wordCode
	keys  []wordCode // if they have subscripts
}

func (c *compiler) array(arr *syntax.ArrayExpr) *arrayCode {
	code := &arrayCode{}
	for i, elem := range arr.Elems {
		if elem.Value == nil && elem.Index == nil || i > 0 && (elem.Index == nil) != (arr.Elems[0].Index == nil) {
			return nil
		}
		if elem.Index != nil {
			key := c.subscript(elem.Index).key
			if key == nil {
				return nil
			}
			code.keys = append(code.keys, *key)
		}
		word := c.word(elem.Value, elem.Index == nil)
		if word == nil {
			return nil
		}
		code.words = append(code.words, *word)
	}
	return code
}

// addTo adds the elements to a map.
func (arr *arrayCode) addTo(r *Runner, m map[string]string) bool {
	for i := range arr.keys {
		key, ok := arr.keys[i].str(r)
		if !ok || key == "" {
			return false
		}
		if m[key], ok = arr.words[i].str(r); !ok {
			return false
		}
	}
	return true
}

// assignArraySym runs a=(words) or a+=(words) for an existing variable.
func (r *Runner) assignArraySym(s *symbol, arr *arrayCode, add bool) bool {
	kind := r.sym(s).Kind
	if arr.keys != nil {
		if kind != expand.Associative {
			return false
		}
		added := make(map[string]string, len(arr.keys))
		if !arr.addTo(r, added) {
			return false
		}
		vr := r.modifiableSym(s)
		if vr == nil {
			return false
		}
		if !add || vr.Map == nil {
			vr.Map = added
			s.scope.adopt(vr)
		} else {
			if vr.epoch != s.scope.epoch || vr.epoch == 0 {
				s.scope.own(vr)
			}
			maps.Copy(vr.Map, added)
		}
		vr.Set = true
		return len(vr.Map) <= internal.MaxExpandFields
	}
	if kind != expand.Indexed && (add || kind != expand.String) {
		return false
	}
	vals, ok := r.appendFields(r.argBuf[:0], arr.words)
	r.argBuf = vals[:0]
	if !ok || len(vals) > internal.MaxExpandFields {
		return false
	}
	vr := r.modifiableSym(s)
	if vr == nil {
		return false
	}
	if !add {
		vr.setStr("") // a string becomes an array
		vr.Kind, vr.List, vr.Indexes = expand.Indexed, make([]string, len(vals)), nil
		copy(vr.List, vals)
		s.scope.adopt(vr)
		clear(vals)
		return true
	}
	if vr.Indexes != nil || vr.List == nil || len(vr.List)+len(vals) > internal.MaxExpandFields {
		return false
	}
	if vr.epoch != s.scope.epoch || vr.epoch == 0 {
		s.scope.own(vr)
	}
	vr.List = append(vr.List, vals...)
	clear(vals)
	return true
}

// appendSym runs x+=word for a string variable.
func (r *Runner) appendSym(s *symbol, word *wordCode) bool {
	vr := r.modifiableStr(s)
	if vr == nil {
		if vr = r.modifiableNum(s); vr == nil {
			return false
		}
		n, ok := word.testInt(r)
		old, ok2 := vr.int() // which the word may have changed
		if !ok || !ok2 {
			return false
		}
		vr.setNum(old + n)
		return true
	}
	if !vr.Set {
		return false
	}
	base := len(r.codeBuf)
	defer func() { r.cutCodeBuf(base) }()
	if !word.add(r) {
		return false
	}
	added := r.codeBuf[base:]
	old, ok := r.varStr(vr)
	size := len(old) + len(added)
	if !ok || size > internal.MaxExpandSize {
		return false
	}
	if size < minStrBuf {
		vr.setStr(old + string(added))
		return true
	}
	vr.settle()
	vr.appendStr(added)
	return true
}

// local compiles a declaration like local x=$1 y, or local -a a=(1 2).
func (c *compiler) local(cm *syntax.DeclClause) func(*Runner, context.Context) {
	switch cm.Variant.Value {
	case "local", "declare", "typeset":
	default:
		return nil
	}
	if len(cm.Assigns) > 0 {
		return nil
	}
	args := cm.Args
	flags := ""
	for ; len(args) > 0 && args[0].Name == nil; args = args[1:] {
		flag, ok := strings.CutPrefix(args[0].Value.Lit(), "-")
		if !ok || flag == "" || strings.Trim(flag, "aAnirx") != "" {
			return nil
		}
		flags += flag
	}
	if len(args) == 0 {
		return nil
	}
	attrs := localDecl{
		integer:  strings.Contains(flags, "i"),
		readOnly: strings.Contains(flags, "r"),
		exported: strings.Contains(flags, "x"),
		kind:     expand.String,
	}
	kinds := 0
	for flag, kind := range map[string]expand.ValueKind{"a": expand.Indexed, "A": expand.Associative, "n": expand.NameRef} {
		if strings.Contains(flags, flag) {
			attrs.kind = kind
			kinds++
		}
	}
	if kinds > 1 || kinds == 1 && attrs.integer {
		return nil
	}
	decls := make([]localDecl, len(args))
	for i, as := range args {
		if as.Name == nil || as.Append || as.Index != nil {
			return nil
		}
		d := attrs
		d.sym = c.varSymbol(as.Name.Value)
		if d.sym == nil || slices.ContainsFunc(decls[:i], func(prev localDecl) bool { return prev.sym == d.sym }) {
			return nil // or when declared twice
		}
		switch {
		case as.Array != nil:
			if d.array = c.array(as.Array); d.array == nil || d.integer {
				return nil
			}
			if d.kind == expand.String && d.array.keys == nil {
				d.kind = expand.Indexed
			}
			if (d.kind == expand.Associative) != (d.array.keys != nil) && (d.kind != expand.Associative || len(as.Array.Elems) > 0) {
				return nil
			}
		case as.Naked:
		case d.kind == expand.Indexed || d.kind == expand.Associative:
			return nil // such as local -a a=x
		default:
			if d.word = c.word(as.Value, false); d.word == nil {
				return nil
			}
		}
		decls[i] = d
	}
	if expandsAfterArray(args) {
		return nil // each array is assigned before the next is expanded
	}
	return func(r *Runner, ctx context.Context) {
		if !r.declareLocals(decls) {
			r.interpreted(func() { r.cmd(ctx, cm) })
			return
		}
		r.lastArg.setDecl(cm)
	}
}

// expandsAfterArray reports whether an argument of a declaration has an
// expansion, which might be of an array that an earlier one assigns.
func expandsAfterArray(args []*syntax.Assign) bool {
	assigned := false
	for _, as := range args {
		if assigned && (as.Value != nil && !noExpansions(as.Value) ||
			as.Array != nil && slices.ContainsFunc(as.Array.Elems, func(elem *syntax.ArrayElem) bool {
				return elem.Index != nil || elem.Value != nil && !noExpansions(elem.Value)
			})) {
			return true
		}
		assigned = assigned || as.Array != nil
	}
	return false
}

// localDecl is a variable which local declares.
type localDecl struct {
	sym   *symbol
	kind  expand.ValueKind
	word  *wordCode  // the value, if any
	array *arrayCode // likewise

	integer, readOnly, exported bool
}

func (r *Runner) declareLocals(decls []localDecl) bool {
	scope := r.writeEnv
	if !r.inFunc || scope.kind != scopeFunc || scope.shared || r.opts[optAllExport] {
		return false
	}
	// Like in Bash, all values are expanded before any is assigned.
	var buf [4]*namedVariable
	vars := buf[:0]
	for i := range decls {
		d := &decls[i]
		outer := r.sym(d.sym)
		if outer.ReadOnly || outer.Name != d.sym.name && outer.Name != "" || scope.values.get(d.sym.name) != nil {
			return false
		}
		if d.word == nil && d.array == nil && outer.Declared() && scope.fromPrefix(d.sym.name) {
			return false // it starts with the value given before the call
		}
		exported := outer.Exported
		vr := r.newVar()
		vr.Name, vr.Kind, vr.Local, vr.Exported = d.sym.name, d.kind, true, exported || d.exported
		vr.Integer, vr.ReadOnly = d.integer, d.readOnly
		if !d.value(r, vr) {
			return false
		}
		vars = append(vars, vr)
	}
	for i, vr := range vars {
		s := decls[i].sym
		if decls[i].array != nil {
			scope.adopt(vr)
		}
		scope.values.put(s.name, vr)
		vr.sym = s
		if vr.Kind == expand.NameRef {
			s.gen = 0
			continue
		}
		s.vr, s.scope, s.gen = vr, scope, r.syms.gen
		if s.name == "OPTIND" {
			s.gen = 0 // see [overlayEnviron.settable]
			r.resetGetopts()
		}
	}
	if r.syms.refs {
		r.syms.reset() // a nameref may now refer to one of them
	}
	return true
}

// value sets a new variable to the declared value.
func (d *localDecl) value(r *Runner, vr *namedVariable) bool {
	switch {
	case d.array != nil:
		vr.Set = true
		if d.kind == expand.Associative {
			vr.Map = make(map[string]string, len(d.array.keys))
			return d.array.addTo(r, vr.Map)
		}
		vals, ok := r.appendFields(r.argBuf[:0], d.array.words)
		r.argBuf = vals[:0]
		if !ok || len(vals) > internal.MaxExpandFields {
			return false
		}
		vr.List = make([]string, len(vals))
		copy(vr.List, vals)
		clear(vals)
	case d.word == nil:
	case len(d.word.parts) == 1 && d.word.parts[0].kind == partInt && d.kind == expand.String:
		n, ok := d.word.parts[0].int.get(r)
		if !ok {
			return false
		}
		vr.setNum(n)
	default:
		str, ok := d.word.str(r)
		if !ok || d.integer && !plainInt(str) {
			return false
		}
		if d.kind == expand.NameRef && (!syntax.ValidName(str) || str == vr.Name) {
			return false
		}
		vr.setStr(str)
	}
	return true
}

// callSite is where a command is called by name.
type callSite struct {
	name    string
	gen     uint64 // the [codeState.funcGen] which the rest is for
	body    *syntax.Stmt
	unit    *codeUnit
	builtin bool // whether it is a builtin of ours
}

func (cs *callSite) update(r *Runner) {
	if cs.gen == r.funcGen+1 {
		return
	}
	cs.gen = r.funcGen + 1 // never zero
	cs.body, cs.unit = r.Funcs[cs.name], nil
	if cs.body != nil {
		cs.unit = r.unit(cs.body)
	}
	cs.builtin = cs.body == nil && r.customBuiltins[cs.name] == nil && r.isBuiltin(cs.name)
}

func (c *compiler) callExpr(s *stmtCode, cm *syntax.CallExpr) {
	name := cm.Args[0].Lit()
	if name != "[" { // which would otherwise be a pattern
		var ok bool
		if name, ok = c.word(cm.Args[0], true).constStr(); !ok || name == "" {
			return
		}
	}
	cs := &callSite{name: name}
	if len(cm.Assigns) > 0 {
		if name == "read" {
			c.read(s, cs, cm)
		}
		return
	}
	var words []wordCode
	ok := false
	effects := c.withEffects(func() { words, ok = c.words(cm.Args[1:]) })
	if !ok || effects && (name == "printf" || name == "return" || name == "getopts") {
		return // these may evaluate a word more than once, or can't take it back
	}
	var leaf func(r *Runner) (uint8, bool)
	switch name {
	case ":", "true", "false":
		code := uint8(boolInt(name == "false"))
		leaf = func(r *Runner) (uint8, bool) {
			fields, ok := r.appendFields(r.argBuf[:0], words)
			r.argBuf = fields[:0]
			if ok {
				r.lastArg.setOf(name, fields)
			}
			return code, ok
		}
	case "[", "test":
		leaf = c.classicTest(name, words)
	case "let":
		if len(words) == 1 {
			if arg, ok := words[0].constStr(); ok {
				leaf = c.let(c.arithmString(arg), func(l *lastArg) { l.set(arg) })
			}
		}
	case "echo":
		leaf = func(r *Runner) (uint8, bool) {
			if !r.opts[optXpgEcho] && r.echoWords(words) {
				return 0, true
			}
			r.undo() // as it evaluates the arguments again
			fields, ok := r.appendFields(r.argBuf[:0], words)
			r.argBuf = fields[:0]
			if !ok {
				return 0, false
			}
			base := len(r.codeBuf)
			r.codeBuf = r.appendEcho(r.codeBuf, fields)
			if ok = len(r.codeBuf)-base <= internal.MaxExpandSize; ok {
				r.lastArg.setOf(name, fields)
				r.writeOutput(r.codeBuf[base:])
			}
			r.cutCodeBuf(base)
			return 0, ok
		}
	case "printf":
		leaf = c.printf(words)
	case "break", "continue":
		n := 1
		if len(words) > 0 {
			arg, _ := words[0].constStr()
			var err error
			if n, err = strconv.Atoi(arg); err != nil || n < 1 || len(words) > 1 {
				return
			}
		}
		isBreak, last := name == "break", name
		if len(words) > 0 {
			last = strconv.Itoa(n)
		}
		leaf = func(r *Runner) (uint8, bool) {
			if !r.inLoop {
				return 0, false
			}
			r.lastArg.set(last)
			if isBreak {
				r.breakEnclosing = n
			} else {
				r.contnEnclosing = n
			}
			return 0, true
		}
	case "return":
		c.returnCmd(s, cs, words)
		if s.run != nil {
			return
		}
	case "shift":
		if len(words) <= 1 {
			leaf = func(r *Runner) (uint8, bool) {
				n, last := int64(1), name
				if len(words) == 1 {
					var ok bool
					if n, ok = words[0].testInt(r); !ok {
						return 0, false
					}
					last = r.formatInt(n)
				}
				if n < 0 || n > int64(len(r.Params)) {
					return 0, false
				}
				r.Params = r.Params[n:]
				r.lastArg.set(last)
				return 0, true
			}
		}
	case "getopts":
		if len(words) != 2 {
			break
		}
		varName, ok := words[1].constStr()
		if !ok || !syntax.ValidName(varName) {
			break
		}
		s.run = func(r *Runner, ctx context.Context) {
			cs.update(r)
			optstr, exists, ok := words[0].field(r)
			if !ok || !exists || !cs.builtin {
				r.interpreted(func() { r.callExpr(ctx, cm, nil) })
				return
			}
			r.exit.clear()
			r.exit.code = r.getopts(optstr, varName, r.Params)
			r.lastArg.set(varName)
		}
		return
	case "set":
		if len(words) == 0 {
			break
		}
		if first, ok := words[0].constStr(); !ok || first != "--" {
			break
		}
		leaf = func(r *Runner) (uint8, bool) {
			params, ok := r.appendFields(make([]string, 0, len(words)-1), words[1:])
			if !ok {
				return 0, false
			}
			r.Params = params
			if r.inSource {
				r.sourceSetParams = true
			}
			r.lastArg.setOf("--", params)
			return 0, true
		}
	case "read":
		c.read(s, cs, cm)
		if s.run != nil {
			return
		}
	}
	// Leaves run before the redirections, so they must not do anything else
	// than to write output, in case a redirection fails.
	s.redirs = leaf == nil
	switch name {
	case ":", "true", "false", "[", "test", "echo":
		s.redirs = true
	case "printf":
		if len(words) > 0 {
			flag, _ := words[0].constStr()
			s.redirs = flag != "-v"
		}
	}
	if leaf != nil {
		if effects {
			leaf = undoable(leaf)
		}
		line := cm.Pos().Line()
		s.leaf = func(r *Runner) (uint8, bool) {
			if cs.update(r); !cs.builtin {
				return 0, false
			}
			code, ok := leaf(r)
			if r.writeErr != nil {
				r.line = line + r.lineOffset
				code = r.checkOutput(name, code)
			}
			return code, ok
		}
		return
	}
	pos := cm.Args[0].Pos()
	// expandArgs adds the arguments of a function to r.params, or else returns
	// all fields of the command.
	expandArgs := func(r *Runner) ([]string, bool) {
		if cs.body != nil {
			return r.appendFields(r.params, words)
		}
		fields := make([]string, 1, 1+len(words))
		fields[0] = name
		return r.appendFields(fields, words)
	}
	if effects {
		expandArgs = undoable(expandArgs)
	}
	s.run = func(r *Runner, ctx context.Context) {
		cs.update(r)
		args, ok := expandArgs(r)
		if !ok {
			if st := r.pending.st; r.pending.redirs != nil {
				r.pending.redirs = nil
				r.interpreted(func() { r.redirectedCmd(ctx, st) })
				return
			}
			r.interpreted(func() { r.callExpr(ctx, cm, nil) })
			return
		}
		if r.pending.redirs != nil && !r.applyPending() {
			return
		}
		switch {
		case cs.body != nil:
			r.execHolds = nil
			base := len(r.params)
			r.params = args
			params := args[base:len(args):len(args)]
			r.callFunc(ctx, pos.Line()+r.lineOffset, name, cs.body, cs.unit, params)
			r.lastArg.setOf(name, params)
			clear(params)
			r.params = r.params[:base]
		default:
			r.lastExpandExit = exitStatus{}
			r.inCode = false // like [Runner.interpreted]
			r.syncIO()
			r.call(ctx, pos, args)
			r.resumeCode()
			r.lastArg.set(args[len(args)-1])
		}
	}
}

// echoWords runs echo, unless there may be any flags.
func (r *Runner) echoWords(words []wordCode) bool {
	if r.opts[optXpgEcho] {
		return false
	}
	base := len(r.codeBuf)
	first := true
	last := -1 // where the last argument starts
	for i := range words {
		start := len(r.codeBuf)
		if !first {
			r.codeBuf = append(r.codeBuf, ' ')
		}
		if words[i].params {
			params := r.Params
			if s := words[i].array; s != nil {
				vr := r.sym(s)
				if vr.Kind != expand.Indexed {
					r.cutCodeBuf(base)
					return false
				}
				params = vr.List
			}
			for j, param := range params {
				if j > 0 {
					r.codeBuf = append(r.codeBuf, ' ')
				}
				last = len(r.codeBuf)
				r.codeBuf = append(r.codeBuf, param...)
			}
			if len(params) == 0 {
				r.codeBuf = r.codeBuf[:start]
				continue
			}
		} else {
			exists, ok := words[i].addField(r)
			if !ok {
				r.cutCodeBuf(base)
				return false
			}
			if !exists {
				r.codeBuf = r.codeBuf[:start]
				continue
			}
			last = start
			if !first {
				last++
			}
		}
		if first && len(r.codeBuf) > base && r.codeBuf[base] == '-' {
			r.cutCodeBuf(base)
			return false
		}
		first = false
	}
	if len(r.codeBuf)-base > internal.MaxExpandSize {
		r.cutCodeBuf(base)
		return false // the interpreter reports it
	}
	if last >= 0 {
		r.lastArg.setBuf(r.codeBuf[last:])
	} else {
		r.lastArg.set("echo")
	}
	r.codeBuf = append(r.codeBuf, '\n')
	r.writeOutput(r.codeBuf[base:])
	r.cutCodeBuf(base)
	return true
}

// printf compiles printf with a fixed format of which each verb is used once.
func (c *compiler) printf(words []wordCode) func(r *Runner) (uint8, bool) {
	var target *symbol
	if len(words) > 2 {
		if flag, _ := words[0].constStr(); flag == "-v" {
			name, _ := words[1].constStr()
			if target = c.varSymbol(name); target == nil {
				return nil
			}
			words = words[2:]
		}
	}
	if len(words) == 0 {
		return nil
	}
	format, ok := words[0].constStr()
	if !ok || strings.HasPrefix(format, "-") {
		return nil
	}
	args := words[1:]
	pf := expand.ParsePrintf(format)
	output := func(r *Runner, base int) bool {
		if target != nil {
			vr := r.modifiableStr(target)
			if vr == nil {
				return false
			}
			vr.setStr(string(r.codeBuf[base:]))
		} else if len(r.codeBuf) > base {
			r.writeOutput(r.codeBuf[base:])
		}
		return true
	}
	// Any errors are left to the interpreter to report.
	general := func(r *Runner) (uint8, bool) {
		fields, ok := r.appendFields(r.argBuf[:0], args)
		r.argBuf = fields[:0]
		if !ok {
			return 0, false
		}
		base := len(r.codeBuf)
		p := expand.Printf{Env: r.writeEnv, Args: fields, Start: r.startTime}
		var err error
		for more := true; more && ok; {
			r.codeBuf, more, err = pf.Append(r.codeBuf, &p)
			ok = err == nil && !p.Failed && len(r.codeBuf)-base < maxPrintfBuf
		}
		if ok = ok && output(r, base); ok {
			r.lastArg.setOf(format, fields)
		}
		r.cutCodeBuf(base)
		return 0, ok
	}
	type verb struct {
		before string
		conv   byte
	}
	verbs := make([]verb, len(args)+1)
	if pf.NumArgs() != len(args) {
		return general
	}
	for i := range verbs {
		v := &verbs[i]
		if v.before, v.conv, ok = pf.Simple(i); !ok {
			return general
		}
	}
	return func(r *Runner) (uint8, bool) {
		base := len(r.codeBuf)
		last, end := -1, 0 // where the last argument is
		for i := range verbs {
			v := &verbs[i]
			r.codeBuf = append(r.codeBuf, v.before...)
			if v.conv == 0 {
				break
			}
			arg := &args[i]
			last = len(r.codeBuf)
			if v.conv == 'd' {
				if n, ok := arg.testInt(r); ok {
					r.codeBuf = strconv.AppendInt(r.codeBuf, n, 10)
					end = len(r.codeBuf)
					continue
				}
			} else if exists, ok := arg.addField(r); exists && ok {
				end = len(r.codeBuf)
				continue
			}
			r.cutCodeBuf(base)
			return general(r)
		}
		ok := len(r.codeBuf)-base <= internal.MaxExpandSize && output(r, base)
		if ok && last >= 0 {
			r.lastArg.setBuf(r.codeBuf[last:end])
		} else if ok {
			r.lastArg.set(format)
		}
		r.cutCodeBuf(base)
		return 0, ok
	}
}

func (c *compiler) returnCmd(s *stmtCode, cs *callSite, words []wordCode) {
	if len(words) > 1 {
		return
	}
	cm := s.st.Cmd.(*syntax.CallExpr)
	s.run = func(r *Runner, ctx context.Context) {
		cs.update(r)
		n, ok := int64(r.lastExit.code), true
		if len(words) == 1 {
			n, ok = words[0].testInt(r)
		}
		if !ok || !cs.builtin || !r.inFunc {
			r.interpreted(func() { r.callExpr(ctx, cm, nil) })
			return
		}
		r.exit.code = uint8(n)
		r.exit.returning = true
	}
}

// read compiles commands like IFS=: read -r x y.
func (c *compiler) read(s *stmtCode, cs *callSite, cm *syntax.CallExpr) {
	var ifs *string
	for _, as := range cm.Assigns {
		if as.Name == nil || as.Name.Value != "IFS" || as.Append || as.Index != nil || as.Array != nil || ifs != nil {
			return
		}
		val, ok := c.word(as.Value, false).constStr()
		if !ok {
			return
		}
		ifs = &val
	}
	raw := false
	name := ""
	var syms []*symbol
	for _, word := range cm.Args[1:] {
		arg := word.Lit()
		if arg == "-r" && len(syms) == 0 {
			raw = true
			continue
		}
		sym := c.varSymbol(arg)
		if arg == "_" {
			sym = c.r.syms.symbol("") // not needed, as $_ becomes the last name
		}
		if sym == nil {
			return
		}
		syms = append(syms, sym)
		name = arg
	}
	if len(syms) == 0 {
		return
	}
	timeout := c.varSymbol("TMOUT")
	s.redirs = true
	s.run = func(r *Runner, ctx context.Context) {
		if r.pending.redirs != nil && !r.applyPending() {
			return
		}
		interpret := func() { r.interpreted(func() { r.callExpr(ctx, cm, nil) }) }
		if cs.update(r); !cs.builtin || r.stdin == nil || r.sym(timeout).Set {
			interpret()
			return
		}
		sep := ""
		if ifs != nil {
			sep = *ifs
		} else {
			var ok bool
			if sep, ok = r.ifs(); !ok {
				interpret()
				return
			}
		}
		for _, sym := range syms {
			if sym.name != "" && r.sym(sym).ReadOnly {
				interpret() // which fails
				return
			}
		}
		buf, err := r.readLine(ctx, raw, '\n', -1)
		if err == errReadTooLarge {
			r.interpreted(func() { r.expandErr(fmt.Errorf("read: %w", err)) })
			return
		}
		if err != nil && ctx.Err() != nil {
			r.exit.code = 1 // like the builtin
			return
		}
		if err != nil && err != io.EOF {
			failed := false
			r.interpreted(func() { failed = r.readErr("read", 0, err) })
			if failed {
				r.exit.code = 1
				return
			}
		}
		line := string(buf)
		var values []string
		if len(syms) == 1 && sep == "" && (raw || !strings.Contains(line, `\`)) {
			values = append(r.argBuf[:0], line)
		} else {
			ok := false
			if raw || !strings.Contains(line, `\`) {
				values, ok = expand.ReadFieldsIFS(r.argBuf[:0], line, sep, len(syms))
			}
			if !ok {
				cfg := *r.ecfg
				if ifs != nil {
					cfg.Env = ifsEnv{cfg.Env, sep}
				}
				values = expand.ReadFields(&cfg, line, len(syms), raw)
			}
		}
		for i, sym := range syms {
			if sym.name == "" {
				continue
			}
			val := ""
			if i < len(values) {
				val = values[i]
			}
			if vr := r.modifiableStr(sym); vr != nil {
				vr.setStr(val)
				continue
			}
			r.interpreted(func() {
				if r.setVarString(sym.name, val) != nil {
					r.exit.code = 1
				}
			})
		}
		r.lastArg.set(name)
		if cap(values) > cap(r.argBuf) {
			r.argBuf = values[:0]
		}
		if err != nil {
			r.exit.code = 1
		}
	}
}

// ifsEnv is an environment with another value for IFS.
type ifsEnv struct {
	expand.Environ
	ifs string
}

func (e ifsEnv) Get(name string) expand.Variable {
	if name == "IFS" {
		return expand.Variable{Set: true, Kind: expand.String, Str: e.ifs}
	}
	return e.Environ.Get(name)
}

// callFunc calls a function. u is its [Runner.unit].
func (r *Runner) callFunc(ctx context.Context, line uint, name string, body *syntax.Stmt, u *codeUnit, params []string) {
	if r.funcNest > 0 && r.callDepth >= r.funcNest {
		r.errf("%s: maximum function nesting level exceeded (%d)\n", name, r.funcNest)
		r.exit.discard()
		return
	}
	if !r.enterCall(name, &r.callDepth) {
		return
	}
	// stack them to support nested func calls
	oldParams := r.Params
	r.Params = params
	oldInFunc := r.inFunc
	r.inFunc = true
	oldInLoop := r.inLoop
	r.inLoop = false // like bash, break doesn't end the caller's loops
	r.funcStack = append(r.funcStack, name)
	r.funcLines = append(r.funcLines, line)
	r.funcFiles = append(r.funcFiles, u.file)

	// Functions run in a nested scope.
	origEnv := r.writeEnv
	r.enterScope()

	oldLine, oldOffset := r.line, r.lineOffset
	r.lineOffset = 0

	oldOpts := r.optState
	oldFrame := r.frame
	r.nextFrame++
	r.frame = r.nextFrame
	if len(r.traps) > 0 {
		if t, ok := r.trapApplies("DEBUG", optFuncTrace); ok && r.opts[optFuncTrace] {
			// set -T: also on entering the function
			r.line = body.Pos().Line()
			r.runTrap(ctx, t, "DEBUG")
		}
	}

	if u.code == nil {
		if u.count++; u.count > hotCalls {
			code := r.newCompiler().stmt(body)
			u.code = &code
		}
	}
	switch {
	case u.code == nil:
		r.stmt(ctx, body)
	case r.inCode:
		u.code.exec(r, ctx)
	default:
		r.resumeCode()
		u.code.exec(r, ctx)
		r.inCode = false
		r.syncIO()
	}

	if len(r.traps) > 0 {
		r.returnTrap(ctx)
	}
	if o := r.localOpts; o != nil && o.frame == r.frame {
		copy(r.opts[:len(posixOptsTable)], o.opts[:])
		r.localOpts = o.outer
		r.updateExpandOpts()
	}
	r.frame = oldFrame
	r.line, r.lineOffset = oldLine, oldOffset
	if r.optState != oldOpts && r.writeEnv.value("OPTIND") != nil {
		r.optState = oldOpts
	}

	r.leaveScope(origEnv)

	r.Params = oldParams
	r.inFunc = oldInFunc
	r.inLoop = oldInLoop
	r.funcStack = r.funcStack[:len(r.funcStack)-1]
	r.funcLines = r.funcLines[:len(r.funcLines)-1]
	r.funcFiles = r.funcFiles[:len(r.funcFiles)-1]
	r.callDepth--
	r.exit.returning = false
}

// hotLoop runs the rest of a loop as compiled code, once it had enough
// iterations, reporting false if the interpreter must go on. items are the
// remaining words of a loop over words.
func (r *Runner) hotLoop(ctx context.Context, cm syntax.Command, iterations int, items []string) bool {
	if iterations != hotIterations || r.mustInterpret() {
		return false
	}
	u := r.unit(cm)
	if u.loop == nil {
		c := r.newCompiler()
		switch cm := cm.(type) {
		case *syntax.WhileClause:
			u.loop = c.while(cm)
		case *syntax.ForClause:
			switch y := cm.Loop.(type) {
			case *syntax.WordIter:
				u.loop = c.wordLoop(cm, y)
			case *syntax.CStyleLoop:
				u.loop = c.cStyleLoop(cm, y)
			}
		}
		if u.loop == nil {
			return false
		}
	}
	r.runCode(func() { u.loop(r, ctx, items) })
	return true
}
