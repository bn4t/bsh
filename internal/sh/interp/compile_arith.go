// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp

import (
	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/internal"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// Compiled commands must not have any effects by the time they find that the
// interpreter has to run them. Those with several effects, like ((i++, j--)) or
// [[ $((i++)) -gt x ]], record the values that variables had before, so that
// they can take back what they did.

// undoEntry has the previous value of a variable, or that of an array element.
type undoEntry struct {
	vr  *namedVariable
	old namedVariable

	elem  bool // whether to set the array element below, instead of all of vr
	index int
	key   string
	val   string
	unset bool // whether the element of an associative array didn't exist
}

// saveVar records the value of a variable which is about to change.
func (r *Runner) saveVar(vr *namedVariable) {
	r.undos = append(r.undos, undoEntry{vr: vr, old: *vr})
}

// undo takes back all changes since the current command started.
func (r *Runner) undo() {
	for i := len(r.undos) - 1; i >= 0; i-- {
		switch u := &r.undos[i]; {
		case !u.elem:
			sym := u.vr.sym
			*u.vr = u.old
			u.vr.sym = sym
		case u.vr.Kind == expand.Indexed:
			u.vr.List[u.index] = u.val
		case u.unset:
			delete(u.vr.Map, u.key)
		default:
			u.vr.Map[u.key] = u.val
		}
	}
}

// undoable makes a compiled command take back its effects when it fails.
func undoable[T any](fn func(r *Runner) (T, bool)) func(r *Runner) (T, bool) {
	return func(r *Runner) (T, bool) {
		res, ok := fn(r)
		if len(r.undos) > 0 {
			if !ok {
				r.undo()
			}
			clear(r.undos)
			r.undos = r.undos[:0]
		}
		return res, ok
	}
}

// withEffects calls compile, allowing arithmetic expressions with effects other
// than that of the outermost operator. It reports whether there were any, in
// which case the result must be made [undoable]. All of its expressions must be
// evaluated at most once.
func (c *compiler) withEffects(compile func()) bool {
	oldAllowed, oldUsed := c.effects, c.usedEffects
	c.effects, c.usedEffects = true, false
	compile()
	used := c.usedEffects
	c.effects, c.usedEffects = oldAllowed, oldUsed || used
	return used
}

// arithmEffects is what an arithmetic expression assigns to.
type arithmEffects struct {
	assigned []string        // names which are assigned to
	expanded map[string]bool // names within expansions like $x
	nested   bool            // whether an expansion has effects of its own
}

// assigns reports whether an arithmetic expression may have effects.
func assigns(expr syntax.ArithmExpr) bool {
	var e arithmEffects
	e.add(expr)
	return e.nested || len(e.assigned) > 0
}

// effectsInOrder reports whether evaluating an expression from left to right
// gives the same result as performing all expansions first, like Bash. If that
// takes that no nameref makes two names refer to the same variable, aliased
// reports whether one does.
func (c *compiler) effectsInOrder(expr syntax.ArithmExpr) (aliased func(*Runner) bool, ok bool) {
	if word, ok := expr.(*syntax.Word); ok && len(word.Parts) == 1 {
		if part, ok := word.Parts[0].(*syntax.ArithmExp); ok {
			return c.effectsInOrder(part.X)
		}
	}
	var e arithmEffects
	e.add(expr)
	if e.nested {
		return nil, false
	}
	switch x := expr.(type) {
	case *syntax.UnaryArithm:
		if len(e.assigned) == 1 && (x.Op == syntax.Inc || x.Op == syntax.Dec) {
			return nil, true
		}
	case *syntax.BinaryArithm:
		if _, ok := assignOp(x.Op); ok && len(e.assigned) == 1 {
			return nil, true // it only assigns once everything was evaluated
		}
	}
	var assigned, expanded []*symbol
	for _, name := range e.assigned {
		if e.expanded[name] {
			return nil, false
		}
		if s := c.varSymbol(name); s != nil {
			assigned = append(assigned, s)
		}
	}
	for name := range e.expanded {
		if s := c.varSymbol(name); s != nil {
			expanded = append(expanded, s)
		}
	}
	if len(assigned) == 0 || len(expanded) == 0 {
		return nil, true
	}
	return func(r *Runner) bool {
		for _, s := range assigned {
			vr := r.sym(s)
			for _, s := range expanded {
				if r.sym(s) == vr {
					return true
				}
			}
		}
		return false
	}, true
}

// unless returns a function which only calls fn if cond is false, and otherwise
// leaves it to the interpreter.
func unless(cond func(*Runner) bool, fn intFunc) intFunc {
	return func(r *Runner) (int64, bool) {
		if cond(r) {
			return 0, false
		}
		return fn(r)
	}
}

func (e *arithmEffects) add(expr syntax.ArithmExpr) {
	switch expr := expr.(type) {
	case *syntax.Word:
		for _, part := range expr.Parts {
			switch part := part.(type) {
			case *syntax.Lit, *syntax.SglQuoted:
			case *syntax.ParamExp:
				if arithmElem(part) {
					e.add(part.Index)
				} else {
					e.expansion(part)
				}
			default:
				e.expansion(part)
			}
		}
	case *syntax.ParenArithm:
		e.add(expr.X)
	case *syntax.UnaryArithm:
		if expr.Op == syntax.Inc || expr.Op == syntax.Dec {
			e.assign(expr.X)
		}
		e.add(expr.X)
	case *syntax.BinaryArithm:
		if _, ok := assignOp(expr.Op); ok {
			e.assign(expr.X)
		}
		e.add(expr.X)
		e.add(expr.Y)
	}
}

func (e *arithmEffects) assign(target syntax.ArithmExpr) {
	name := ""
	if word, ok := target.(*syntax.Word); ok && len(word.Parts) == 1 {
		switch part := word.Parts[0].(type) {
		case *syntax.Lit:
			name = part.Value
		case *syntax.ParamExp:
			name = part.Param.Value
		}
	}
	e.assigned = append(e.assigned, name)
}

func (e *arithmEffects) expansion(part syntax.WordPart) {
	if e.expanded == nil {
		e.expanded = make(map[string]bool)
	}
	syntax.Walk(part, func(node syntax.Node) bool {
		switch node := node.(type) {
		case *syntax.Lit:
			e.expanded[node.Value] = true
		case *syntax.UnaryArithm:
			e.nested = e.nested || node.Op == syntax.Inc || node.Op == syntax.Dec
		case *syntax.BinaryArithm:
			_, ok := assignOp(node.Op)
			e.nested = e.nested || ok
		}
		return true
	})
}

// arithmElem reports whether pe is an array element without a dollar, as in
// $((a[i])).
func arithmElem(pe *syntax.ParamExp) bool {
	return pe.Short && pe.Index != nil && !pe.Dollar.IsValid()
}

// assignOp returns the operator which an assignment like += applies, or zero
// for a plain one.
func assignOp(op syntax.BinAritOperator) (syntax.BinAritOperator, bool) {
	switch op {
	case syntax.Assgn:
		return 0, true
	case syntax.AddAssgn:
		return syntax.Add, true
	case syntax.SubAssgn:
		return syntax.Sub, true
	case syntax.MulAssgn:
		return syntax.Mul, true
	case syntax.QuoAssgn:
		return syntax.Quo, true
	case syntax.RemAssgn:
		return syntax.Rem, true
	case syntax.AndAssgn:
		return syntax.And, true
	case syntax.OrAssgn:
		return syntax.Or, true
	case syntax.XorAssgn:
		return syntax.Xor, true
	case syntax.ShlAssgn:
		return syntax.Shl, true
	case syntax.ShrAssgn:
		return syntax.Shr, true
	}
	return 0, false
}

// arithmCmd compiles the expression of a command, which takes back any effects
// it had if it fails. It returns nil if it can't.
func (c *compiler) arithmCmd(expr syntax.ArithmExpr) intFunc {
	var fn intFunc
	if c.withEffects(func() { fn = c.arithmCmdExpr(expr) }) && fn != nil {
		return undoable(fn)
	}
	return fn
}

func (c *compiler) arithmCmdExpr(expr syntax.ArithmExpr) intFunc {
	for {
		paren, ok := expr.(*syntax.ParenArithm)
		if !ok {
			break
		}
		expr = paren.X
	}
	if c.inArithm == 0 {
		aliased, ok := c.effectsInOrder(expr)
		if !ok {
			return nil
		}
		if aliased != nil {
			c.inArithm++
			fn := c.arithmCmdExpr(expr)
			c.inArithm--
			if fn == nil {
				return nil
			}
			return unless(aliased, fn)
		}
	}
	c.inArithm++
	defer func() { c.inArithm-- }()
	if x, ok := expr.(*syntax.BinaryArithm); ok && x.Op == syntax.Comma {
		first, last := c.arithm(x.X), c.arithmCmdExpr(x.Y)
		if first == nil || last == nil {
			return nil
		}
		return func(r *Runner) (int64, bool) {
			if _, ok := first.get(r); !ok {
				return 0, false
			}
			return last(r)
		}
	}
	// The effect of the outermost operator comes last, once nothing can fail.
	if fn, ok := c.assignExpr(expr, false); ok {
		return fn
	}
	x := c.arithm(expr)
	if x == nil {
		return nil
	}
	if x.fn != nil {
		return x.fn
	}
	return x.get
}

// assignExpr compiles an expression which assigns to a variable, reporting
// whether it is one. It returns nil if it can't. The previous value is only
// recorded if save is set.
func (c *compiler) assignExpr(expr syntax.ArithmExpr, save bool) (fn intFunc, ok bool) {
	var target syntax.ArithmExpr
	op := syntax.BinAritOperator(0)
	val := &intExpr{n: 1}
	post := false
	switch x := expr.(type) {
	case *syntax.UnaryArithm:
		switch x.Op {
		case syntax.Inc:
			op = syntax.Add
		case syntax.Dec:
			op = syntax.Sub
		default:
			return nil, false
		}
		target, post = x.X, x.Post
	case *syntax.BinaryArithm:
		if op, ok = assignOp(x.Op); !ok {
			return nil, false
		}
		target = x.X
		if val = c.arithm(x.Y); val == nil {
			return nil, true
		}
	default:
		return nil, false
	}
	word, ok := target.(*syntax.Word)
	if !ok || len(word.Parts) != 1 {
		return nil, true
	}
	switch part := word.Parts[0].(type) {
	case *syntax.Lit:
		s := c.varSymbol(part.Value)
		if s == nil {
			return nil, true
		}
		fn := assignInt(s, op, val, post)
		if !save {
			return fn, true
		}
		return func(r *Runner) (int64, bool) {
			vr := r.modifiableNum(s)
			if vr == nil {
				return 0, false
			}
			r.saveVar(vr)
			return fn(r)
		}, true
	case *syntax.ParamExp:
		if !arithmElem(part) || expand.UnsupportedParam(part) {
			return nil, true
		}
		return c.assignElemInt(part, op, val, post, save), true
	}
	return nil, true
}

func assignInt(s *symbol, op syntax.BinAritOperator, val *intExpr, post bool) intFunc {
	if op == 0 {
		return func(r *Runner) (int64, bool) {
			n, ok := val.get(r)
			if !ok {
				return 0, false
			}
			vr := r.modifiableNum(s)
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
				if vr = r.modifiableNum(s); !ok || vr == nil {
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
		vr := r.modifiableNum(s)
		if vr == nil {
			return 0, false
		}
		vr.setNum(n)
		return n, true
	}
}

// assignElemInt is like [assignInt] for an array element.
func (c *compiler) assignElemInt(pe *syntax.ParamExp, op syntax.BinAritOperator, val *intExpr, post, save bool) intFunc {
	s, sub := c.varSymbol(pe.Param.Value), c.subscript(pe.Index)
	if s == nil || sub.index == nil && sub.key == nil {
		return nil
	}
	return func(r *Runner) (int64, bool) {
		// Like in Bash, the subscript is evaluated after the value,
		// unless the operator needs the previous one.
		n, ok := int64(0), false
		if op == 0 {
			if n, ok = val.get(r); !ok {
				return 0, false
			}
		}
		vr := r.modifiableSym(s)
		if vr == nil {
			return 0, false
		}
		ref, ok := sub.resolve(r, vr)
		if !ok {
			return 0, false
		}
		prev := int64(0)
		if op != 0 {
			str, found := ref.get(vr)
			if !found && r.opts[optNoUnset] && !vr.Set {
				return 0, false
			}
			if prev, ok = strInt(str); !ok {
				return 0, false
			}
			if n, ok = val.get(r); !ok {
				return 0, false
			}
			if n, ok = expand.BinArit(op, prev, n); !ok {
				return 0, false
			}
		}
		if save && !r.saveElem(s, vr, ref) || !r.setElemRef(s, vr, ref, r.formatInt(n)) {
			return 0, false
		}
		if post {
			return prev, true
		}
		return n, true
	}
}

// elemRef is an element of an array, whose subscript was evaluated.
type elemRef struct {
	index int
	key   string
}

// resolve evaluates a subscript for the given array.
func (sub *subscript) resolve(r *Runner, vr *namedVariable) (ref elemRef, ok bool) {
	switch vr.Kind {
	case expand.Indexed:
		ref.index, ok = sub.indexIn(r, vr)
	case expand.Associative:
		if sub.key != nil {
			ref.key, ok = sub.key.str(r)
			ok = ok && ref.key != ""
		}
	}
	return ref, ok
}

func (ref elemRef) get(vr *namedVariable) (string, bool) {
	if vr.Kind == expand.Associative {
		str, ok := vr.Map[ref.key]
		return str, ok
	}
	return internal.IndexedElem(vr.List, vr.Indexes, ref.index)
}

// setElemRef sets an array element.
func (r *Runner) setElemRef(s *symbol, vr *namedVariable, ref elemRef, val string) bool {
	if len(vr.List) >= internal.MaxExpandFields || len(vr.Map) >= internal.MaxExpandFields {
		return false
	}
	if vr.epoch != s.scope.epoch || vr.epoch == 0 {
		s.scope.own(vr)
	}
	if vr.Kind == expand.Associative {
		if vr.Map == nil {
			vr.Map = make(map[string]string)
		}
		vr.Map[ref.key] = val
	} else {
		vr.List, vr.Indexes = internal.SetIndexedElem(vr.List, vr.Indexes, ref.index, val)
	}
	vr.Set = true
	return true
}

// saveElem records the value of an array element which is about to change. It
// reports false for an element which would have to be added to a list.
func (r *Runner) saveElem(s *symbol, vr *namedVariable, ref elemRef) bool {
	if !vr.Set || vr.Kind == expand.Indexed && (vr.Indexes != nil || ref.index >= len(vr.List)) {
		return false
	}
	if vr.epoch != s.scope.epoch || vr.epoch == 0 {
		s.scope.own(vr)
	}
	val, ok := ref.get(vr)
	r.undos = append(r.undos, undoEntry{vr: vr, elem: true, index: ref.index, key: ref.key, val: val, unset: !ok})
	return true
}
