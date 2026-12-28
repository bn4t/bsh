package interp

import (
	"runtime"
	"strconv"
	"sync"

	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// varMap maps names to variables. Most scopes are those of functions with
// just a few local variables, for which a list is faster than a map.
type varMap struct {
	list []varEntry
	m    map[string]*namedVariable // replaces list once there are more
}

type varEntry struct {
	name string
	vr   *namedVariable
}

// maxVarList is the size from which on a varMap uses a map.
const maxVarList = 8

func (m *varMap) len() int { return len(m.list) + len(m.m) }

func (m *varMap) get(name string) *namedVariable {
	if m.m != nil {
		return m.m[name]
	}
	for i := range m.list {
		if m.list[i].name == name {
			return m.list[i].vr
		}
	}
	return nil
}

func (m *varMap) put(name string, vr *namedVariable) {
	if m.m != nil {
		m.m[name] = vr
		return
	}
	for i := range m.list {
		if m.list[i].name == name {
			m.list[i].vr = vr
			return
		}
	}
	if len(m.list) < maxVarList {
		m.list = append(m.list, varEntry{name, vr})
		return
	}
	m.m = make(map[string]*namedVariable, 2*maxVarList)
	for _, e := range m.list {
		m.m[e.name] = e.vr
	}
	m.m[name] = vr
	m.list = nil
}

func (m *varMap) remove(name string) {
	delete(m.m, name)
	for i := range m.list {
		if m.list[i].name == name {
			// Not in place, as another scope may share the list.
			m.list = append(m.list[:i:i], m.list[i+1:]...)
			return
		}
	}
}

func (m *varMap) all(yield func(string, *namedVariable) bool) {
	for _, e := range m.list {
		if !yield(e.name, e.vr) {
			return
		}
	}
	for name, vr := range m.m {
		if !yield(name, vr) {
			return
		}
	}
}

// symTable lets compiled code find the variables which names currently refer
// to without searching the scopes each time.
//
// Whatever changes which variable a name refers to must call
// [symTable.changed], or [symTable.reset] for any number of names: adding a
// variable to a scope, removing one, and entering or leaving a scope which
// has any. All of this happens within [overlayEnviron], other than setting
// [Runner.writeEnv]. The methods do nothing for a nil table.
type symTable struct {
	syms map[string]*symbol
	gen  uint64 // symbols with another gen are outdated
	// refs is set once a symbol refers to a variable via a nameref, whose
	// name isn't that of the symbol, so that any change affects all symbols.
	refs bool
}

// symbol caches which variable a name refers to.
type symbol struct {
	name  string
	table *symTable
	gen   uint64 // of the table when vr was looked up

	// vr is never nil, but may not be in any scope: either [Runner.Env] has
	// the variable, or none does, in which case it is not set.
	vr *namedVariable

	// scope is the one to modify vr in. It is nil if it wasn't determined
	// yet that vr can be modified; see [Runner.modifiableSym].
	scope *overlayEnviron

	// env is the variable within [Runner.Env], once looked up.
	env *namedVariable
}

func newSymTable() *symTable {
	return &symTable{syms: make(map[string]*symbol), gen: 1}
}

func (t *symTable) symbol(name string) *symbol {
	s := t.syms[name]
	if s == nil {
		s = &symbol{name: name, table: t}
		t.syms[name] = s
	}
	return s
}

func (t *symTable) reset() {
	if t != nil {
		t.gen++
		t.refs = false
	}
}

func (t *symTable) changed(name string) {
	if t == nil {
		return
	}
	if t.refs || runtime.GOOS == "windows" { // several names may be the same variable
		t.reset()
		return
	}
	if s := t.syms[name]; s != nil {
		s.gen = 0
	}
}

// maxFree limits how many scopes and variables are kept to be used again.
const maxFree = 64

// enterScope adds the scope of a function call.
func (r *Runner) enterScope() {
	var scope *overlayEnviron
	if n := len(r.freeScopes); n > 0 {
		scope, r.freeScopes = r.freeScopes[n-1], r.freeScopes[:n-1]
	} else {
		scope = &overlayEnviron{}
	}
	scope.parent, scope.kind, scope.syms = r.writeEnv, scopeFunc, r.syms
	r.writeEnv = scope
}

// leaveScope discards the current scope, returning to the given one.
func (r *Runner) leaveScope(outer *overlayEnviron) {
	scope := r.writeEnv
	r.writeEnv = outer
	for name, vr := range scope.values.all {
		if vr.sym == nil {
			continue
		}
		if vr.sym.table == r.syms {
			vr.sym.gen = 0
		} else {
			r.syms.changed(name) // a subshell used the variable as well
		}
	}
	if r.syms != nil && r.syms.refs {
		r.syms.reset()
	}
	if scope.shares || scope.shared || scope.kind != scopeFunc || len(r.freeScopes) >= maxFree {
		return
	}
	list := scope.values.list
	for _, e := range list {
		if len(r.freeVars) < maxFree {
			r.freeVars = append(r.freeVars, e.vr)
		}
	}
	clear(list)
	*scope = overlayEnviron{values: varMap{list: list[:0]}}
	r.freeScopes = append(r.freeScopes, scope)
}

// newVar returns an empty variable for a function's scope.
func (r *Runner) newVar() *namedVariable {
	if n := len(r.freeVars); n > 0 {
		vr := r.freeVars[n-1]
		r.freeVars = r.freeVars[:n-1]
		*vr = namedVariable{}
		return vr
	}
	return &namedVariable{}
}

// useSyms starts using a symTable for the runner's variables.
func (r *Runner) useSyms() {
	r.syms = newSymTable()
	// The parent scopes of a subshell belong to another runner, but are
	// replaced before modifying them; see [overlayEnviron.up].
	for o := r.writeEnv; o != nil; {
		o.syms = r.syms
		if o.sharedParent {
			break
		}
		o, _ = o.parent.(*overlayEnviron)
	}
}

// sym returns the variable which a symbol refers to, for reading it only.
func (r *Runner) sym(s *symbol) *namedVariable {
	if s.gen == r.syms.gen {
		return s.vr
	}
	return r.findSym(s)
}

func (r *Runner) findSym(s *symbol) *namedVariable {
	vr, env := r.writeEnv.find(s.name)
	if vr != nil && vr.Kind == expand.NameRef {
		if target := r.refTarget(vr); target != nil {
			vr, r.syms.refs = target, true
		}
	} else if vr != nil {
		vr.sym = s
	} else {
		vr = r.envSym(s, env)
	}
	s.vr, s.scope, s.gen = vr, nil, r.syms.gen
	return vr
}

// refTarget returns the variable which a nameref refers to, or nil if there is
// none, or if using it takes more than that.
func (r *Runner) refTarget(vr *namedVariable) *namedVariable {
	for range 10 {
		name := vr.Str
		if !syntax.ValidName(name) || !plainName(name) && (dynamicVar(name) || name == "LINENO") {
			return nil
		}
		if vr, _ = r.writeEnv.find(name); vr == nil || vr.Kind != expand.NameRef {
			return vr
		}
	}
	return nil // most likely a cycle
}

// envSym returns the variable of the environment which the shell was started
// with, which never changes.
func (r *Runner) envSym(s *symbol, env expand.Environ) *namedVariable {
	if s.env == nil {
		s.env = &namedVariable{Name: s.name}
		if env != nil {
			s.env.Variable = env.Get(s.name)
		}
	}
	return s.env
}

// modifiableSym is like [overlayEnviron.modifiable] for a symbol, except that
// the variable may hold a number. It returns nil for variables which must be
// set another way.
func (r *Runner) modifiableSym(s *symbol) *namedVariable {
	vr := s.vr
	if s.gen != r.syms.gen || s.scope == nil {
		if r.opts[optAllExport] {
			return nil
		}
		scope, found := r.writeEnv.modifiable(s.name)
		if found != nil && found.Kind == expand.NameRef {
			target := r.refTarget(found)
			if target == nil {
				return nil
			}
			scope, found = r.writeEnv.modifiable(target.Name)
			r.syms.refs = true
		} else if found != nil {
			found.sym = s
		}
		if found == nil {
			return nil
		}
		s.vr, s.scope, s.gen = found, scope, r.syms.gen
		return found
	}
	if vr.ReadOnly || vr.Integer || vr.Lower || vr.Upper || r.opts[optAllExport] {
		return nil
	}
	return vr
}

// modifiableNum is like [Runner.modifiableStr] for assigning a number, which
// includes variables with the integer attribute.
func (r *Runner) modifiableNum(s *symbol) *namedVariable {
	if vr := s.vr; s.gen == r.syms.gen && s.scope != nil && vr.Integer && vr.Kind == expand.String &&
		!vr.ReadOnly && !r.opts[optAllExport] {
		return vr
	}
	if vr := r.modifiableStr(s); vr != nil {
		return vr
	}
	scope, vr := r.writeEnv.settable(s.name)
	if vr == nil || !vr.Integer || vr.Kind != expand.String || r.opts[optAllExport] {
		return nil
	}
	vr.sym = s
	s.vr, s.scope, s.gen = vr, scope, r.syms.gen
	return vr
}

// modifiableStr is like [Runner.modifiableSym] for string variables only.
func (r *Runner) modifiableStr(s *symbol) *namedVariable {
	if vr := r.modifiableSym(s); vr != nil && vr.Kind == expand.String {
		return vr
	}
	return nil
}

// int returns the value of a variable which is set to a number.
func (vr *namedVariable) int() (int64, bool) {
	if vr.isNum {
		return vr.num, true
	}
	if vr.Kind != expand.String || !vr.Set {
		return 0, false
	}
	n, ok := expand.ParseArithmNum(vr.Str)
	if ok && plainInt(vr.Str) {
		vr.num, vr.isNum = n, true
	}
	return n, ok
}

// plainInt reports whether a string is what formatting a number results in,
// as long as it isn't too large.
func plainInt(s string) bool {
	if len(s) > 1 && s[0] == '-' && s[1] != '0' {
		s = s[1:]
	}
	if s == "" || len(s) > 18 || s[0] == '0' && len(s) > 1 {
		return false
	}
	for i := range len(s) {
		if s[i]-'0' > 9 {
			return false
		}
	}
	return true
}

// smallInts returns the numbers from 0 to 9999 one after another.
var smallInts = sync.OnceValue(func() string {
	buf := make([]byte, 0, 10+2*90+3*900+4*9000)
	for i := range 10_000 {
		buf = strconv.AppendInt(buf, int64(i), 10)
	}
	return string(buf)
})

// formatInt is like [strconv.FormatInt], but without allocating for small
// numbers, as shells store all of them as strings.
func formatInt(n int64) string {
	if n < 100 || n >= 10_000 {
		return strconv.FormatInt(n, 10) // doesn't allocate for tiny ones either
	}
	if n < 1000 {
		i := 10 + 2*90 + 3*(n-100)
		return smallInts()[i : i+3]
	}
	i := 10 + 2*90 + 3*900 + 4*(n-1000)
	return smallInts()[i : i+4]
}
