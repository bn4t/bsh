package interp

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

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
	// that a name refers to another command.
	funcGen uint64

	freeScopes []*overlayEnviron // for [Runner.enterScope]
	freeVars   []*namedVariable  // for [Runner.newVar]

	codeBuf  []byte   // for expanding words
	argBuf   []string // likewise
	numBuf   []byte   // for [Runner.formatInt]
	asciiStr string   // for [Runner.ascii]
}

// codeUnit is a function or loop, which may have been compiled.
type codeUnit struct {
	count int // of calls
	code  *stmtCode
	loop  func(r *Runner, ctx context.Context, items []string)
	file  string // where a function was defined
}

// unit returns the unit for a function's body or a loop.
func (r *Runner) unit(node syntax.Node) *codeUnit {
	u := r.units[node]
	if u == nil {
		if r.units == nil || len(r.units) >= maxUnits {
			r.units = make(map[syntax.Node]*codeUnit)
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

func (r *Runner) newCompiler() *compiler {
	if r.syms == nil {
		r.useSyms()
		r.ifsSym = r.syms.symbol("IFS")
	}
	return &compiler{r}
}

// mustInterpret reports whether anything is in effect which compiled code
// knows nothing about.
func (r *Runner) mustInterpret() bool {
	if r.opts[optXTrace] || r.opts[optNoExec] || r.handlingTrap || r.callHandler != nil || r.brokenPipe {
		return true
	}
	for cw := r.cmdSubst; cw != nil; cw = cw.parent {
		if cw.failed.Load() {
			return true
		}
	}
	if len(r.traps) > 0 {
		for _, name := range [...]string{"DEBUG", "ERR", "RETURN"} {
			if _, ok := r.traps[name]; ok {
				return true
			}
		}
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
	simple   bool // sets [Runner.curCmd]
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
		if s.simple {
			r.curCmd = s.cmd
		}
		r.stmtDepth++
		oldLine := r.line
		r.line = s.line
		r.exit = exitStatus{}
		s.run(r, ctx)
		r.line = oldLine
		r.stmtDepth--
	default:
		r.stmt(ctx, s.st)
		return
	}
	// The same as at the end of [Runner.stmtSync].
	if s.call {
		r.pipeStatus = append(r.pipeStatus[:0], int(r.exit.code))
	}
	if s.negated {
		if r.exit.ok() {
			r.exit.code = 1
		} else {
			r.exit.clear()
		}
	} else if r.exit.code != 0 && !s.compound && !r.exit.discarding && !r.noErrExit && r.opts[optErrExit] {
		r.exit.exiting = true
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
	if st.Background || st.Coprocess || st.Disown || len(st.Redirs) > 0 {
		return s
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
	case *syntax.TestClause:
		s.simple = true
		if fn := c.test(cm.X); fn != nil {
			s.leaf = func(r *Runner) (uint8, bool) {
				res, ok := fn(r)
				return uint8(boolInt(!res)), ok
			}
		}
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
		return func(r *Runner, ctx context.Context) {
			items := r.Params
			if y.InPos.IsValid() {
				r.interpreted(func() { items = r.fields(y.Items...) })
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
	if s == nil {
		return nil
	}
	do := c.stmts(cm.Do)
	return func(r *Runner, ctx context.Context, items []string) {
		oldInLoop := r.inLoop
		r.inLoop = true
		for _, item := range items {
			if vr := r.modifiableStr(s); vr != nil && !r.interpret {
				vr.setStr(item)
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

// matcher is a compiled pattern as used by case and [[, or a word which must
// turn out not to be a pattern if fn is nil.
type matcher struct {
	fn     func(string) bool
	word   *wordCode
	quoted bool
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
		if err != nil || strings.Contains(word.Lit(), "~") {
			return nil
		}
		fn, err := internal.ExtendedPatternMatcher(pat, pattern.EntireString|pattern.ExtendedOperators)
		if err != nil {
			return nil
		}
		return &matcher{fn: fn}
	}
	if len(word.Parts) != 1 {
		return nil
	}
	_, quoted := word.Parts[0].(*syntax.DblQuoted)
	if code := c.word(word, false); code != nil {
		return &matcher{word: code, quoted: quoted}
	}
	return nil
}

func (m *matcher) match(r *Runner, str string) (res, ok bool) {
	if m.fn != nil {
		return m.fn(str), true
	}
	pat, ok := m.word.str(r)
	if !ok || !m.quoted && strings.ContainsAny(pat, patternChars) {
		return false, false
	}
	return pat == str, true
}

type boolFunc func(r *Runner) (res, ok bool)

// test compiles the expression in [[ expr ]].
func (c *compiler) test(expr syntax.TestExpr) boolFunc {
	switch x := expr.(type) {
	case *syntax.Word:
		return nonEmpty(c.word(x, false))
	case *syntax.ParenTest:
		return c.test(x.X)
	case *syntax.UnaryTest:
		switch x.Op {
		case syntax.TsNot, syntax.TsEmpStr:
			if fn := c.test(x.X); fn != nil {
				return func(r *Runner) (bool, bool) { res, ok := fn(r); return !res, ok }
			}
		case syntax.TsNempStr:
			return c.test(x.X)
		}
	case *syntax.BinaryTest:
		if x.Op == syntax.AndTest || x.Op == syntax.OrTest {
			left, right, and := c.test(x.X), c.test(x.Y), x.Op == syntax.AndTest
			if left == nil || right == nil {
				return nil
			}
			return func(r *Runner) (bool, bool) {
				res, ok := left(r)
				res2, ok2 := right(r)
				if and {
					return res && res2, ok && ok2
				}
				return res || res2, ok && ok2
			}
		}
		xw, ok := x.X.(*syntax.Word)
		yw, ok2 := x.Y.(*syntax.Word)
		if !ok || !ok2 {
			return nil
		}
		left := c.word(xw, false)
		if left == nil {
			return nil
		}
		switch x.Op {
		case syntax.TsMatchShort, syntax.TsMatch, syntax.TsNoMatch:
			m, want := c.matcher(yw), x.Op != syntax.TsNoMatch
			if m == nil {
				return nil
			}
			return func(r *Runner) (bool, bool) {
				str, ok := left.str(r)
				if !ok || r.opts[optNoCaseMatch] {
					return false, false
				}
				res, ok := m.match(r, str)
				return res == want, ok
			}
		case syntax.TsReMatch:
			return c.regexpTest(left, yw)
		}
		right := c.word(yw, false)
		if right == nil {
			return nil
		}
		return compareFunc(x.Op, left, right)
	}
	return nil
}

func nonEmpty(word *wordCode) boolFunc {
	if word == nil {
		return nil
	}
	return func(r *Runner) (bool, bool) { str, ok := word.str(r); return str != "", ok }
}

func (c *compiler) regexpTest(left *wordCode, word *syntax.Word) boolFunc {
	code := c.word(word, false)
	if code == nil {
		return nil
	}
	for _, part := range code.parts {
		if part.kind != partLit {
			return nil
		}
	}
	re, err := internal.CompileRegexp(c.r.regexpWord(word))
	if err != nil {
		return nil
	}
	rematch := c.varSymbol("BASH_REMATCH")
	return func(r *Runner) (bool, bool) {
		str, ok := left.str(r)
		if !ok || r.opts[optNoCaseMatch] {
			return false, false
		}
		m := re.FindStringSubmatch(str)
		if m == nil {
			return false, true
		}
		if vr := r.modifiableSym(rematch); vr != nil && vr.Kind == expand.Indexed {
			vr.List, vr.Indexes, vr.Set, vr.epoch = m, nil, true, 0
		} else {
			r.setVar("BASH_REMATCH", expand.Variable{Set: true, Kind: expand.Indexed, List: m})
		}
		return true, true
	}
}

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
			return n, ok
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

// arithmCmd compiles an arithmetic expression of which only the outermost
// operator may assign, so that it is still without any effects if it fails.
func (c *compiler) arithmCmd(expr syntax.ArithmExpr) intFunc {
	target := expr
	op := syntax.BinAritOperator(0)
	val := &intExpr{n: 1}
	post, assign := false, false
	switch x := expr.(type) {
	case *syntax.ParenArithm:
		return c.arithmCmd(x.X)
	case *syntax.UnaryArithm:
		switch x.Op {
		case syntax.Inc:
			target, op, post, assign = x.X, syntax.Add, x.Post, true
		case syntax.Dec:
			target, op, post, assign = x.X, syntax.Sub, x.Post, true
		}
	case *syntax.BinaryArithm:
		assign = true
		switch x.Op {
		case syntax.Assgn:
		case syntax.AddAssgn:
			op = syntax.Add
		case syntax.SubAssgn:
			op = syntax.Sub
		case syntax.MulAssgn:
			op = syntax.Mul
		case syntax.QuoAssgn:
			op = syntax.Quo
		case syntax.RemAssgn:
			op = syntax.Rem
		case syntax.AndAssgn:
			op = syntax.And
		case syntax.OrAssgn:
			op = syntax.Or
		case syntax.XorAssgn:
			op = syntax.Xor
		case syntax.ShlAssgn:
			op = syntax.Shl
		case syntax.ShrAssgn:
			op = syntax.Shr
		default:
			assign = false
		}
		if assign {
			target = x.X
			if val = c.arithm(x.Y); val == nil {
				return nil
			}
		}
	}
	if !assign {
		x := c.arithm(expr)
		if x == nil {
			return nil
		}
		if x.fn != nil {
			return x.fn
		}
		return x.get
	}
	word, ok := target.(*syntax.Word)
	if !ok || len(word.Parts) != 1 {
		return nil
	}
	switch part := word.Parts[0].(type) {
	case *syntax.Lit:
		s := c.varSymbol(part.Value)
		if s == nil {
			return nil
		}
		return assignInt(s, op, val, post)
	case *syntax.ParamExp:
		if !part.Short || part.Index == nil || part.Dollar.IsValid() || expand.UnsupportedParam(part) {
			return nil
		}
		return c.assignElemInt(part, op, val, post)
	}
	return nil
}

func assignInt(s *symbol, op syntax.BinAritOperator, val *intExpr, post bool) intFunc {
	if op == 0 {
		return func(r *Runner) (int64, bool) {
			n, ok := val.get(r)
			if !ok {
				return 0, false
			}
			vr := r.modifiableStr(s)
			if vr == nil {
				return 0, false
			}
			vr.setNum(n)
			return n, true
		}
	}
	// The old value, as an operand.
	old := &intExpr{sym: s}
	if val.fn == nil && val.sym == nil && (op == syntax.Add || op == syntax.Sub) {
		delta := val.n
		if op == syntax.Sub {
			delta = -delta
		}
		return func(r *Runner) (int64, bool) {
			vr := s.vr
			if s.gen != r.syms.gen || s.scope == nil || !vr.isNum || vr.ReadOnly || vr.Integer || vr.Lower || vr.Upper || r.opts[optAllExport] {
				n, ok := old.get(r)
				if vr = r.modifiableStr(s); !ok || vr == nil {
					return 0, false
				}
				vr.setNum(n)
			}
			n := vr.num
			vr.setNum(n + delta)
			if post {
				return n, true
			}
			return n + delta, true
		}
	}
	fn := binaryInt(op, old, val)
	return func(r *Runner) (int64, bool) {
		n, ok := fn(r)
		if !ok {
			return 0, false
		}
		vr := r.modifiableStr(s)
		if vr == nil {
			return 0, false
		}
		vr.setNum(n)
		return n, true
	}
}

// assignElemInt is like [assignInt] for an array element.
func (c *compiler) assignElemInt(pe *syntax.ParamExp, op syntax.BinAritOperator, val *intExpr, post bool) intFunc {
	s := c.varSymbol(pe.Param.Value)
	elem, ok := c.elem(pe.Param.Value, pe.Index)
	if s == nil || !ok {
		return nil
	}
	old := &intExpr{fn: func(r *Runner) (int64, bool) {
		str, ok := elem.str(r)
		if !ok {
			return 0, false
		}
		return strInt(str)
	}}
	sub := c.subscript(pe.Index)
	fn := val.get
	if op != 0 {
		fn = binaryInt(op, old, val)
	}
	return func(r *Runner) (int64, bool) {
		prev := int64(0)
		if post {
			if prev, ok = old.get(r); !ok {
				return 0, false
			}
		}
		n, ok := fn(r)
		if !ok || !r.setElemSym(s, &sub, r.formatInt(n), false) {
			return 0, false
		}
		if post {
			return prev, true
		}
		return n, true
	}
}

// setElemSym sets an array element, or appends to it.
func (r *Runner) setElemSym(s *symbol, sub *subscript, val string, add bool) bool {
	vr := r.modifiableSym(s)
	if vr == nil || len(vr.List) >= internal.MaxExpandFields || len(vr.Map) >= internal.MaxExpandFields {
		return false
	}
	switch vr.Kind {
	case expand.Indexed:
		i, ok := sub.indexIn(r, vr)
		if !ok {
			return false
		}
		if add {
			old, _ := internal.IndexedElem(vr.List, vr.Indexes, i)
			if val = old + val; len(val) > internal.MaxExpandSize {
				return false
			}
		}
		if vr.epoch != s.scope.epoch || vr.epoch == 0 {
			s.scope.own(vr)
		}
		vr.List, vr.Indexes = internal.SetIndexedElem(vr.List, vr.Indexes, i, val)
	case expand.Associative:
		if sub.key == nil {
			return false
		}
		key, ok := sub.key.str(r)
		if !ok || key == "" {
			return false
		}
		if add {
			if val = vr.Map[key] + val; len(val) > internal.MaxExpandSize {
				return false
			}
		}
		if vr.epoch != s.scope.epoch || vr.epoch == 0 {
			s.scope.own(vr)
		}
		if vr.Map == nil {
			vr.Map = make(map[string]string)
		}
		vr.Map[key] = val
	default:
		return false
	}
	vr.Set = true
	return true
}

// assigns compiles a command with only assignments, like x=1 y=2.
func (c *compiler) assigns(s *stmtCode, cm *syntax.CallExpr) {
	fns := make([]func(r *Runner) bool, len(cm.Assigns))
	for i, as := range cm.Assigns {
		if fns[i] = c.assign(as); fns[i] == nil {
			return
		}
	}
	if len(fns) == 1 {
		fn := fns[0]
		s.leaf = func(r *Runner) (uint8, bool) { return 0, fn(r) }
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
				r.interpreted(func() { r.callExpr(ctx, rest[i]) })
				return
			}
		}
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
		if !as.Append || as.Index != nil {
			return nil
		}
		words := make([]*syntax.Word, len(as.Array.Elems))
		for i, elem := range as.Array.Elems {
			if elem.Index != nil || elem.Value == nil {
				return nil
			}
			words[i] = elem.Value
		}
		codes, ok := c.words(words)
		if !ok {
			return nil
		}
		return func(r *Runner) bool { return r.appendArray(s, codes) }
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
			vr := r.modifiableStr(s)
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
			return false
		}
		vr.setStr(str)
		return true
	}
}

// appendArray runs a+=(words).
func (r *Runner) appendArray(s *symbol, words []wordCode) bool {
	if r.sym(s).Kind != expand.Indexed {
		return false
	}
	vals, ok := r.appendFields(r.argBuf[:0], words)
	r.argBuf = vals[:0]
	if !ok {
		return false
	}
	vr := r.modifiableSym(s)
	if vr == nil || vr.Indexes != nil || vr.List == nil || len(vr.List)+len(vals) > internal.MaxExpandFields {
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
	if vr == nil || !vr.Set {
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

// local compiles a declaration like local x=$1 y; see [Runner.quickLocal].
func (c *compiler) local(cm *syntax.DeclClause) func(*Runner, context.Context) {
	if cm.Variant.Value != "local" || len(cm.Assigns) > 0 || len(cm.Args) == 0 {
		return nil
	}
	type decl struct {
		sym  *symbol
		word *wordCode // nil without a value
		rest *syntax.DeclClause
	}
	decls := make([]decl, len(cm.Args))
	for i, as := range cm.Args {
		if as.Name == nil || as.Append || as.Index != nil || as.Array != nil {
			return nil
		}
		d := decl{sym: c.varSymbol(as.Name.Value)}
		if d.sym == nil {
			return nil // such as a flag
		}
		if !as.Naked {
			if d.word = c.word(as.Value, false); d.word == nil {
				return nil
			}
		}
		d.rest = &syntax.DeclClause{Variant: cm.Variant, Args: cm.Args[i:]}
		decls[i] = d
	}
	return func(r *Runner, ctx context.Context) {
		for i := range decls {
			if d := &decls[i]; !r.declareLocal(d.sym, d.word) {
				r.interpreted(func() { r.otherCmd(ctx, d.rest) })
				return
			}
		}
	}
}

func (r *Runner) declareLocal(s *symbol, word *wordCode) bool {
	scope := r.writeEnv
	if !r.inFunc || scope.kind != scopeFunc || scope.shared || r.opts[optAllExport] {
		return false
	}
	outer := r.sym(s)
	if outer.ReadOnly || scope.values.get(s.name) != nil {
		return false
	}
	exported := outer.Exported
	vr := r.newVar()
	vr.Name, vr.Kind, vr.Local, vr.Exported = s.name, expand.String, true, exported
	if word != nil {
		if len(word.parts) == 1 && word.parts[0].kind == partInt {
			n, ok := word.parts[0].int.get(r)
			if !ok {
				return false
			}
			vr.setNum(n)
		} else {
			str, ok := word.str(r)
			if !ok {
				return false
			}
			vr.setStr(str)
		}
	}
	scope.values.put(s.name, vr)
	vr.sym = s
	s.vr, s.scope, s.gen = vr, scope, r.syms.gen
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

// aliased reports whether a command may be an alias for something else.
func (r *Runner) aliased(name string) bool {
	if !r.opts[optExpandAliases] || len(r.alias) == 0 {
		return false
	}
	_, ok := r.alias[name]
	return ok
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
	words, ok := c.words(cm.Args[1:])
	if !ok {
		return
	}
	var leaf func(r *Runner) (uint8, bool)
	switch name {
	case ":", "true", "false":
		code := uint8(boolInt(name == "false"))
		leaf = func(r *Runner) (uint8, bool) {
			fields, ok := r.appendFields(r.argBuf[:0], words)
			r.argBuf = fields[:0]
			return code, ok
		}
	case "[", "test":
		leaf = compileTest(name, words)
	case "echo":
		leaf = func(r *Runner) (uint8, bool) { return 0, r.echoWords(words) }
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
		isBreak := name == "break"
		leaf = func(r *Runner) (uint8, bool) {
			if !r.inLoop {
				return 0, false
			}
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
		if len(words) == 0 {
			leaf = func(r *Runner) (uint8, bool) {
				if len(r.Params) == 0 {
					return 0, false
				}
				r.Params = r.Params[1:]
				return 0, true
			}
		}
	case "read":
		c.read(s, cs, cm)
		if s.run != nil {
			return
		}
	}
	if leaf != nil {
		s.leaf = func(r *Runner) (uint8, bool) {
			if cs.update(r); !cs.builtin || r.aliased(name) {
				return 0, false
			}
			return leaf(r)
		}
		return
	}
	pos := cm.Args[0].Pos()

	s.run = func(r *Runner, ctx context.Context) {
		cs.update(r)
		args, ok := r.appendFields(make([]string, 0, len(words)), words)
		if !ok || r.aliased(name) {
			r.interpreted(func() { r.callExpr(ctx, cm) })
			return
		}
		if cs.body != nil {
			r.callFunc(ctx, pos.Line(), name, cs.body, cs.unit, args)
			return
		}

		r.lastExpandExit = exitStatus{}
		r.interpreted(func() { r.call(ctx, pos, append([]string{name}, args...)) })
	}
}

// compileTest compiles the most common uses of [ and test.
func compileTest(name string, words []wordCode) func(r *Runner) (uint8, bool) {
	if name == "[" {
		if len(words) == 0 {
			return nil
		}
		if last, _ := words[len(words)-1].constStr(); last != "]" {
			return nil
		}
		words = words[:len(words)-1]
	}
	negate := false
	if len(words) == 3 || len(words) == 4 {
		// Only if what follows can't be taken for a binary operator.
		if op, _ := words[0].constStr(); op == "!" && len(words) == 4 {
			negate, words = true, words[1:]
		}
	}
	var fn boolFunc
	switch len(words) {
	case 2:
		op, _ := words[0].constStr()
		if op != "-n" && op != "-z" {
			return nil
		}
		word := &words[1]
		fn = func(r *Runner) (bool, bool) {
			str, exists, ok := word.field(r)
			return (str == "") == (op == "-z"), exists && ok
		}
	case 3:
		x, y := &words[0], &words[2]
		op, ok := words[1].constStr()
		if !ok {
			return nil
		}
		switch testBinaryOp(op) {
		case syntax.TsMatchShort, syntax.TsMatch, syntax.TsNoMatch:
			want := testBinaryOp(op) != syntax.TsNoMatch
			fn = func(r *Runner) (bool, bool) {
				a, exists, ok := x.field(r)
				b, exists2, ok2 := y.field(r)
				return (a == b) == want, ok && ok2 && exists && exists2
			}
		case syntax.TsEql, syntax.TsNeq, syntax.TsLss, syntax.TsLeq, syntax.TsGtr, syntax.TsGeq:
			fn = compareFunc(testBinaryOp(op), x, y)
		}
	}
	if fn == nil {
		return nil
	}
	return func(r *Runner) (uint8, bool) {
		res, ok := fn(r)
		return uint8(boolInt(res == negate)), ok
	}
}

// echoWords runs echo, unless there may be any flags.
func (r *Runner) echoWords(words []wordCode) bool {
	base := len(r.codeBuf)
	first := true
	for i := range words {
		start := len(r.codeBuf)
		if !first {
			r.codeBuf = append(r.codeBuf, ' ')
		}
		if words[i].params {
			for j, param := range r.Params {
				if j > 0 {
					r.codeBuf = append(r.codeBuf, ' ')
				}
				r.codeBuf = append(r.codeBuf, param...)
			}
			if len(r.Params) == 0 {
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
	type verb struct {
		before string // literal text
		format string // empty for only literal text
		plain  byte   // 's' or 'd' if there is nothing else to the verb
	}
	var verbs []verb
	literal := func(s string) (string, bool) {
		// Without arguments, a percent sign has no meaning to Format.
		out, _, err := expand.Format(c.r.ecfg, strings.ReplaceAll(s, "%%", "%"), nil)
		return out, err == nil && !strings.Contains(s, `\c`) && !strings.Contains(s, `\%`)
	}
	n := 0
	for start := 0; ; {
		i := start
		for i < len(format) && (format[i] != '%' || i+1 < len(format) && format[i+1] == '%') {
			if format[i] == '\\' || format[i] == '%' {
				i++
			}
			i++
		}
		i = min(i, len(format))
		before, ok := literal(format[start:i])
		if !ok {
			return nil
		}
		if i == len(format) {
			verbs = append(verbs, verb{before: before})
			break
		}
		end := i + 1
		for end < len(format) && strings.IndexByte("-0123456789.", format[end]) >= 0 {
			end++
		}
		if end == len(format) || strings.IndexByte("sdxXoc", format[end]) < 0 {
			return nil
		}
		v := verb{before: before, format: format[i : end+1]}
		if end == i+1 && (format[end] == 's' || format[end] == 'd') {
			v.plain = format[end]
		}
		verbs = append(verbs, v)
		start = end + 1
		n++
	}
	if n != len(args) {
		return nil
	}
	return func(r *Runner) (uint8, bool) {
		base := len(r.codeBuf)
		fail := func() (uint8, bool) {
			r.cutCodeBuf(base)
			return 0, false
		}
		for i := range verbs {
			v := &verbs[i]
			r.codeBuf = append(r.codeBuf, v.before...)
			if v.format == "" {
				break
			}
			arg := &args[i]
			if v.plain == 'd' {
				if n, ok := arg.testInt(r); ok {
					r.codeBuf = strconv.AppendInt(r.codeBuf, n, 10)
					continue
				}
			}
			if v.plain == 's' {
				if exists, ok := arg.addField(r); !exists || !ok {
					return fail()
				}
				continue
			}
			str, exists, ok := arg.field(r)
			if !exists || !ok {
				return fail()
			}
			out, _, err := expand.Format(r.ecfg, v.format, []string{str})
			if err != nil {
				return fail()
			}
			r.codeBuf = append(r.codeBuf, out...)
		}
		if len(r.codeBuf)-base > internal.MaxExpandSize {
			return fail()
		}
		if target != nil {
			vr := r.modifiableStr(target)
			if vr == nil {
				return fail()
			}
			vr.setStr(string(r.codeBuf[base:]))
		} else if len(r.codeBuf) > base {
			r.writeOutput(r.codeBuf[base:])
		}
		r.cutCodeBuf(base)
		return 0, true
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
		if !ok || !cs.builtin || r.aliased(cs.name) || !r.inFunc {
			r.interpreted(func() { r.callExpr(ctx, cm) })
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
	var syms []*symbol
	for _, word := range cm.Args[1:] {
		arg := word.Lit()
		if arg == "-r" && len(syms) == 0 {
			raw = true
			continue
		}
		sym := c.varSymbol(arg)
		if sym == nil {
			return
		}
		syms = append(syms, sym)
	}
	if len(syms) == 0 {
		return
	}
	s.run = func(r *Runner, ctx context.Context) {
		interpret := func() { r.interpreted(func() { r.callExpr(ctx, cm) }) }
		if cs.update(r); !cs.builtin || r.aliased(cs.name) || r.stdin == nil {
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
		buf, err := r.readLine(ctx, raw, '\n', -1)
		if err == errReadTooLarge {
			r.interpreted(func() { r.expandErr(fmt.Errorf("read: %w", err)) })
			return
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

	oldFrame := r.frame
	r.nextFrame++
	r.frame = r.nextFrame
	if len(r.traps) > 0 {
		if cmd, ok := r.trapApplies("DEBUG", optFuncTrace); ok && r.opts[optFuncTrace] {
			r.runTrap(ctx, cmd, "DEBUG") // set -T: also on entering the function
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
		if t, ok := r.traps["RETURN"]; ok && t.cmd != "" && (t.frame == r.frame || r.opts[optFuncTrace]) {
			r.runTrap(ctx, t.cmd, "RETURN")
		}
	}
	r.frame = oldFrame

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
