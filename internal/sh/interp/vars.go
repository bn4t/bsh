// Copyright (c) 2017, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

package interp

import (
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	mathrand "math/rand/v2"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/internal"
	"github.com/bn4t/bsh/internal/sh/internal/arithm"
	"github.com/bn4t/bsh/internal/sh/syntax"
	"github.com/bn4t/bsh/internal/term"
)

// overlayEnviron is our main implementation of [expand.WriteEnviron].
//
// A runner's variables live in a chain of scopes: the global scope at the
// root, over which each function call, temporary environment of prefix
// assignments, and subshell adds a scope of its own. Reads walk the chain,
// and writes land in the scope which owns a variable, so that a function
// modifies its caller's local variables like in Bash.
type overlayEnviron struct {
	// parent is the enclosing scope, which is [Runner.Env] for the root.
	parent expand.Environ

	// values holds variables by normalized name, per [overlayEnviron.normalize].
	// The variables are modified in place, unless shared is set.
	values varMap

	// syms is the [Runner.syms] of the runner whose [Runner.writeEnv] this is
	// a part of, which must be told about any variable added or removed.
	syms *symTable

	// shared is set when values is shared with the scope of a parent shell,
	// in which case changes holds the variables which were added or modified
	// since, being copies of theirs; see [overlayEnviron.share].
	shared  bool
	changes varMap

	// sharedParent is set when parent is a scope of a parent shell, so that
	// it is copied before it or any scope beyond it is modified; see
	// [overlayEnviron.up].
	sharedParent bool

	kind scopeKind

	// ofFunc is set for a temporary scope which holds what was given before
	// the call of a function, rather than before a builtin such as eval.
	ofFunc bool

	// epoch identifies the arrays which only this scope refers to, being
	// those with the same [namedVariable.epoch], or none if zero;
	// see [overlayEnviron.own].
	epoch uint64

	// shares is set once a subshell may refer to this scope, which then can't
	// be used again for another function call; see [Runner.leaveScope].
	shares bool
}

// lastEpoch is the last value given to an [overlayEnviron.epoch], which are
// never reused, so that copies of a variable don't match any other scope.
var lastEpoch atomic.Uint64

type scopeKind uint8

const (
	// scopeGlobal holds global variables in the root scope. A subshell
	// clones the chain, so that it can modify any scope without affecting
	// the parent shell.
	scopeGlobal scopeKind = iota
	// scopeFunc holds the local variables of a function call.
	scopeFunc
	// scopeTemp holds the prefix assignments of a command, like `x=1 cmd`.
	scopeTemp
)

// namedVariable records the original name of a variable for platforms
// where variable names are matched in a case-insensitive way.
type namedVariable struct {
	// TODO(v4): remove along with normalize, as variables should be
	// case sensitive on Windows too; otherwise `for path in *` overwrites
	// PATH. See doc/plan-v4.md.
	Name string
	expand.Variable

	// epoch is the [overlayEnviron.epoch] of the scope whose variable owns
	// its List, Indexes, and Map, so that their elements can be set without
	// copying them all first.
	epoch uint64

	// strBuf holds Str at its start when it was appended to, with spare
	// capacity, so that a loop of x+=y takes linear rather than quadratic
	// time. Bytes are only ever added past the end of Str, as any copy of the
	// string shares them. Copies of a variable never share its strBuf.
	strBuf []byte

	// num is the value of a string variable holding a decimal number the way
	// the shell formats them, if isNum is set. If noStr is set too, then Str
	// is outdated and must be set from num before it is used, so that
	// arithmetic in a loop doesn't format numbers that are never read.
	// Use [namedVariable.load] to read any variable which may be a number,
	// and [namedVariable.settle] before modifying one.
	num   int64
	isNum bool
	noStr bool

	// sym is the symbol which last referred to this variable, if any.
	sym *symbol
}

// load returns the variable including its string value.
func (vr *namedVariable) load() expand.Variable {
	if vr.noStr {
		vr.Str, vr.noStr = formatInt(vr.num), false
	}
	return vr.Variable
}

// settle prepares for the variable to be modified as if it was not a number.
func (vr *namedVariable) settle() {
	if vr.noStr {
		vr.Str = formatInt(vr.num)
	}
	vr.isNum, vr.noStr = false, false
}

// setNum sets a string variable to a number.
func (vr *namedVariable) setNum(n int64) {
	vr.num, vr.isNum, vr.noStr, vr.Set = n, true, true, true
	if vr.strBuf != nil {
		vr.strBuf = nil
	}
}

// setStr sets a string variable to a string.
func (vr *namedVariable) setStr(s string) {
	vr.Str, vr.isNum, vr.noStr, vr.Set = s, false, false, true
	if vr.strBuf != nil {
		vr.strBuf = nil
	}
}

// cloneValues copies the variables of the scope, not owning their arrays.
func (o *overlayEnviron) cloneValues() varMap {
	m := cloneValues(o.values)
	for name, vr := range o.changes.all {
		m.put(name, &namedVariable{Name: vr.Name, Variable: vr.load()})
	}
	return m
}

func cloneValues(values varMap) varMap {
	if values.len() == 0 {
		return varMap{}
	}
	var m varMap
	if n := values.len(); n < maxVarList {
		m.list = make([]varEntry, 0, n+1)
	} else {
		m.m = make(map[string]*namedVariable, n+1)
	}
	vars := make([]namedVariable, 0, values.len()) // a single allocation
	for name, vr := range values.all {
		vars = append(vars, namedVariable{Name: vr.Name, Variable: vr.load()})
		m.put(name, &vars[len(vars)-1])
	}
	return m
}

// disown records that the arrays held by this scope and those enclosing it
// may have other users, such as a subshell, so that they are copied before
// they are next modified.
func (o *overlayEnviron) disown() {
	for o != nil {
		o.epoch, o.shares = 0, true
		o, _ = o.parent.(*overlayEnviron)
	}
}

// adopt records that only vr, a variable of this scope, refers to its array.
func (o *overlayEnviron) adopt(vr *namedVariable) {
	if o.epoch == 0 {
		o.epoch = lastEpoch.Add(1)
	}
	vr.epoch = o.epoch
}

// own ensures that only vr, a variable of this scope, refers to its array.
func (o *overlayEnviron) own(vr *namedVariable) {
	if o.epoch == 0 {
		o.epoch = lastEpoch.Add(1)
	}
	if vr.epoch != o.epoch {
		vr.List, vr.Indexes = slices.Clone(vr.List), slices.Clone(vr.Indexes)
		vr.Map = maps.Clone(vr.Map)
		vr.epoch = o.epoch
	}
}

// modifiable returns the variable which assigning to name modifies, along
// with its scope, or nil when it doesn't exist or when assigning to it takes
// more than storing the value, as is the case with some attributes.
func (o *overlayEnviron) modifiable(name string) (*overlayEnviron, *namedVariable) {
	if scope, vr := o.settable(name); vr != nil && !vr.Integer && !vr.Lower && !vr.Upper {
		return scope, vr
	}
	return nil, nil
}

// settable is like [overlayEnviron.modifiable], but includes variables with
// attributes which change what is assigned; see [Runner.convertAttrs].
func (o *overlayEnviron) settable(name string) (*overlayEnviron, *namedVariable) {
	if name == "OPTIND" {
		return nil, nil // see [Runner.setVarIn]
	}
	return o.owned(name)
}

// owned is like [overlayEnviron.settable], but for the shell itself.
func (o *overlayEnviron) owned(name string) (*overlayEnviron, *namedVariable) {
	scope := o.owner(name)
	normalized := o.normalize(name)
	vr := scope.value(normalized)
	if vr == nil || vr.ReadOnly {
		return nil, nil
	}
	if scope.shared && scope.changes.get(normalized) == nil {
		vr = &namedVariable{Name: vr.Name, Variable: vr.load()}
		scope.put(normalized, vr)
		scope.syms.changed(name)
	}
	vr.settle()
	return scope, vr
}

func (o *overlayEnviron) normalize(name string) string {
	if runtime.GOOS == "windows" {
		return strings.ToUpper(name)
	}
	return name
}

// clone copies a chain of scopes for a background subshell, which runs
// alongside the parent shell, including the variables in [Runner.Env] into
// the root scope unless these can't change. Other subshells use
// [overlayEnviron.share] instead.
func (o *overlayEnviron) clone() *overlayEnviron {
	o.epoch = 0
	c := &overlayEnviron{kind: o.kind, ofFunc: o.ofFunc, values: o.cloneValues()}
	switch parent := o.parent.(type) {
	case *overlayEnviron:
		c.parent = parent.clone()
	case nil:
	default:
		if expand.Frozen(parent) {
			c.parent = parent
			break
		}
		for name, vr := range parent.Each {
			normalized := o.normalize(name)
			if c.values.get(normalized) == nil {
				c.values.put(normalized, &namedVariable{Name: name, Variable: vr})
			}
		}
	}
	return c
}

// share returns a copy of this scope which shares its values and its parent
// scopes, so that a subshell copies each of them only when modifying it.
func (o *overlayEnviron) share() *overlayEnviron {
	if o.changes.len() > 0 {
		o.unshare()
	}
	o.disown()
	return &overlayEnviron{
		parent:       o.parent,
		values:       o.values,
		shared:       true,
		sharedParent: true,
		kind:         o.kind,
		ofFunc:       o.ofFunc,
	}
}

// up returns the parent scope to be modified, first copying it if it is
// shared with a parent shell.
func (o *overlayEnviron) up() *overlayEnviron {
	p := o.parent.(*overlayEnviron)
	if o.sharedParent {
		p = p.share()
		p.syms = o.syms
		o.parent, o.sharedParent = p, false
	}
	return p
}

// unshare copies all values if they are shared with a parent shell.
func (o *overlayEnviron) unshare() {
	if o.shared {
		o.values = o.cloneValues()
		o.shared, o.changes = false, varMap{}
		o.syms.reset()
	}
}

// value returns the variable held by this scope, or nil. It may only be
// modified if it isn't shared with a parent shell.
func (o *overlayEnviron) value(normalized string) *namedVariable {
	if o.shared {
		if vr := o.changes.get(normalized); vr != nil {
			return vr
		}
	}
	return o.values.get(normalized)
}

// put adds or replaces a variable of this scope.
func (o *overlayEnviron) put(normalized string, vr *namedVariable) {
	if o.shared {
		o.changes.put(normalized, vr)
	} else {
		o.values.put(normalized, vr)
	}
}

func (o *overlayEnviron) Get(name string) expand.Variable {
	vr, env := o.find(name)
	if vr != nil {
		return vr.load()
	}
	if env != nil {
		return env.Get(name)
	}
	return expand.Variable{}
}

// find returns the variable which name refers to in any of the scopes, or
// else the environment beyond them. Either may be nil.
func (o *overlayEnviron) find(name string) (*namedVariable, expand.Environ) {
	normalized := o.normalize(name)
	for {
		if vr := o.value(normalized); vr != nil {
			return vr, nil
		}
		parent, ok := o.parent.(*overlayEnviron)
		if !ok {
			return nil, o.parent
		}
		o = parent
	}
}

// held returns the variable held by this scope, if any.
// A nil scope holds no variables.
func (o *overlayEnviron) held(name string) (expand.Variable, bool) {
	if o == nil {
		return expand.Variable{}, false
	}
	if vr := o.value(o.normalize(name)); vr != nil {
		return vr.load(), true
	}
	return expand.Variable{}, false
}

// owner returns the scope which a plain assignment or unset of name applies
// to: the innermost scope holding it, or else the innermost global scope.
func (o *overlayEnviron) owner(name string) *overlayEnviron {
	normalized := o.normalize(name)
	for {
		if o.kind == scopeGlobal || o.value(normalized) != nil {
			return o
		}
		o = o.up()
	}
}

// globalScope returns the innermost global scope.
func (o *overlayEnviron) globalScope() *overlayEnviron {
	for o.kind != scopeGlobal {
		o = o.up()
	}
	return o
}

// funcScope returns the scope of the current function call, or nil.
func (o *overlayEnviron) funcScope() *overlayEnviron {
	for {
		switch o.kind {
		case scopeFunc:
			return o
		case scopeGlobal:
			return nil
		}
		o = o.parent.(*overlayEnviron)
	}
}

// Set sets a variable like a plain assignment does, in the scope which owns
// it; see [overlayEnviron.owner].
func (o *overlayEnviron) Set(name string, vr expand.Variable) error {
	return o.owner(name).set(name, vr)
}

// setLocal declares a variable in the current scope, like the local builtin.
// Like in Bash, temporary scopes are skipped unless they hold the variable,
// so that `x=1 eval 'local y=2'` declares y beyond the eval command,
// whereas `x=1 eval 'local x=2'` only modifies the temporary x.
func (o *overlayEnviron) setLocal(name string, vr expand.Variable) error {
	vr.Local = true
	scope := o.localScope(name)
	if scope.value(o.normalize(name)) == nil && scope.kind == scopeFunc {
		if outer := scope.Get(name); outer.ReadOnly && outer.Local {
			// Like Bash, only a read-only global variable can't be hidden.
			scope.put(o.normalize(name), &namedVariable{Name: name})
			scope.syms.changed(name)
		}
	}
	return scope.set(name, vr)
}

// localScope returns the innermost temporary scope holding name, or else
// the innermost scope which is not temporary; see [overlayEnviron.setLocal].
func (o *overlayEnviron) localScope(name string) *overlayEnviron {
	normalized := o.normalize(name)
	for o.kind == scopeTemp {
		if o.value(normalized) != nil {
			break
		}
		o = o.up()
	}
	return o
}

// setGlobal sets a variable in the global scope, like `declare -g`.
func (o *overlayEnviron) setGlobal(name string, vr expand.Variable) error {
	vr.Local = false
	return o.globalScope().set(name, vr)
}

// set writes a variable into this scope, where an unset variable hides any
// outer variable of the same name.
func (o *overlayEnviron) set(name string, vr expand.Variable) error {
	normalized := o.normalize(name)
	held := o.value(normalized)
	var prev expand.Variable
	if held != nil {
		prev = held.load()
	} else if o.parent != nil {
		prev = o.parent.Get(name)
	}
	if vr.Kind == expand.KeepValue {
		vr.Set = prev.Set
		vr.Kind = prev.Kind
		vr.Str = prev.Str
		vr.List = prev.List
		vr.Indexes = prev.Indexes
		vr.Map = prev.Map
	} else if prev.ReadOnly {
		return fmt.Errorf("%s: %w", name, errReadOnly)
	}
	vr.Local = prev.Local || vr.Local
	if held != nil && (!o.shared || o.changes.get(normalized) != nil) {
		if held.Kind == expand.NameRef || vr.Kind == expand.NameRef {
			o.syms.reset()
		}
		*held = namedVariable{Name: name, Variable: vr, sym: held.sym}
		return nil
	}
	o.put(normalized, &namedVariable{Name: name, Variable: vr})
	o.syms.changed(name)
	return nil
}

// unset unsets a variable like the unset builtin. Like in Bash, a local
// variable unset within its own function stays declared and hides any outer
// variable, whereas one unset from a called function is removed entirely,
// revealing the outer variable.
func (o *overlayEnviron) unset(name string) error {
	scope := o.owner(name)
	if scope.kind != scopeGlobal && scope != o.funcScope() {
		if scope.Get(name).ReadOnly {
			return fmt.Errorf("%s: %w", name, errReadOnly)
		}
		scope.unshare()
		scope.values.remove(scope.normalize(name))
		scope.syms.changed(name)
		return nil
	}
	return scope.set(name, expand.Variable{})
}

// localInFunc reports whether name is a local variable of the current function,
// including when it was declared outside of the current subshell.
func (o *overlayEnviron) localInFunc(name string) bool {
	normalized := o.normalize(name)
	for {
		if vr := o.value(normalized); vr != nil {
			return vr.Local
		}
		if o.kind != scopeTemp {
			return false
		}
		o = o.parent.(*overlayEnviron)
	}
}

// fromPrefix reports whether the variable which name refers to was given before
// a command, as in "x=1 f", including once f declared it as a local variable.
func (o *overlayEnviron) fromPrefix(name string) bool {
	normalized := o.normalize(name)
	for o.value(normalized) == nil {
		parent, ok := o.parent.(*overlayEnviron)
		if !ok {
			return false
		}
		o = parent
	}
	if o.kind == scopeFunc {
		o = o.parent.(*overlayEnviron)
		return o.ofFunc && o.value(normalized) != nil
	}
	return o.kind == scopeTemp
}

func (o *overlayEnviron) Each(f func(name string, vr expand.Variable) bool) {
	if o.parent != nil {
		o.parent.Each(f)
	}
	for name := range o.values.all {
		if vr := o.value(name); !f(vr.Name, vr.load()) {
			return
		}
	}
	for name, vr := range o.changes.all {
		if o.values.get(name) == nil && !f(vr.Name, vr.load()) {
			return
		}
	}
}

// execEnv lists the exported variables to run a program with, in the form
// "name=value". [expand.Environ.Each] may yield a name more than once, with
// the innermost variable last; like Bash, the innermost set variable wins,
// except that a local variable without a value does not hide an outer one.
func execEnv(env expand.Environ) []string {
	list := make([]string, 0, 64)
	index := make(map[string]int, 64)
	for name, vr := range env.Each {
		if name == "_" || isFuncVar(name) {
			continue // see programEnv
		}
		i, seen := index[name]
		switch {
		case vr.IsSet() && vr.Exported && vr.Kind == expand.String:
			if seen {
				list[i] = name + "=" + vr.String()
			} else {
				index[name] = len(list)
				list = append(list, name+"="+vr.String())
			}
		case vr.IsSet() || !vr.Local:
			// Hidden by a set variable which is not exported,
			// or unset by the shell.
			if seen {
				list[i] = ""
				delete(index, name)
			}
		}
	}
	return slices.DeleteFunc(list, func(s string) bool { return s == "" })
}

func (r *Runner) lookupVar(name string) expand.Variable {
	if name == "" {
		return expand.Variable{}
	}
	if plainName(name) {
		vr := r.writeEnv.Get(name)
		if vr.Kind == expand.Unknown && strings.HasSuffix(name, "]") {
			return r.elemVar(name)
		}
		return vr
	}
	return r.lookupSpecialVar(name)
}

// elemVar returns an array element like a[1], which a nameref may refer to,
// as a variable of its own.
func (r *Runner) elemVar(name string) expand.Variable {
	if base, sub, ok := cutElemSubscript(name); ok {
		if str, set := r.lookupElem(base, sub); set {
			return expand.Variable{Set: true, Kind: expand.String, Str: str}
		}
	}
	return expand.Variable{}
}

// plainName reports whether a variable's name is not one of those which the
// shell gives a meaning to, judging by its first letter alone.
func plainName(name string) bool {
	return name != "" && (name[0] >= 'a' && name[0] <= 'z' || name[0] == '_' && len(name) > 1)
}

// lookupSpecialVar implements [Runner.lookupVar] for names which may be of
// variables that the shell computes.
func (r *Runner) lookupSpecialVar(name string) expand.Variable {
	var vr expand.Variable
	switch name {
	case "#":
		vr.Kind, vr.Str = expand.String, strconv.Itoa(len(r.Params))
	case "@", "*":
		vr.Kind = expand.Indexed
		if r.Params == nil {
			// r.Params may be nil but positional parameters always exist
			vr.List = []string{}
		} else {
			vr.List = r.Params
		}
	case "!":
		if id := r.lastBgID(); id != "" {
			vr.Kind, vr.Str = expand.String, id
		}
	case "?":
		vr.Kind, vr.Str = expand.String, strconv.Itoa(int(r.lastExit.code))
	case "_":
		vr.Kind, vr.Str = expand.String, r.LastArg()
	case "-":
		// Note that we don't support some of Bash's flags, such as h or B.
		vr.Kind, vr.Str = expand.String, r.posixOptFlags()
	case "$":
		vr.Kind, vr.Str = expand.String, strconv.Itoa(os.Getpid())
	case "PPID":
		vr.Kind, vr.Str = expand.String, strconv.Itoa(os.Getppid())
	case "BASH_COMMAND":
		vr.Kind, vr.Str = expand.String, r.bashCommand()
	case "BASH_SUBSHELL":
		vr.Kind, vr.Str = expand.String, strconv.Itoa(r.subshellLevel)
	case "LINENO":
		if r.line == 0 {
			break // such as for a command given to [Runner.Run]
		}
		vr.Kind, vr.Str = expand.String, strconv.Itoa(int(r.line))
	case "BASH_LINENO":
		if len(r.funcLines) > 0 || r.mainFile != "" {
			vr.Kind = expand.Indexed
			vr.List = []string{}
			for i := len(r.funcLines) - 1; i >= 0; i-- {
				vr.List = append(vr.List, strconv.Itoa(int(r.funcLines[i])))
			}
			if r.mainFile != "" {
				vr.List = append(vr.List, "0")
			}
		}
	case "BASH_SOURCE":
		if len(r.funcFiles) > 0 || r.mainFile != "" {
			vr.Kind = expand.Indexed
			vr.List = slices.Clone(r.funcFiles)
			slices.Reverse(vr.List)
			if r.mainFile != "" {
				vr.List = append(vr.List, r.mainFile)
			}
		}
	case "BASHPID":
		vr.Kind, vr.Str = expand.String, strconv.Itoa(r.shellPid())
	case "PIPESTATUS":
		vr.Kind = expand.Indexed
		for _, code := range r.pipeStatus {
			vr.List = append(vr.List, strconv.Itoa(code))
		}
		if vr.List == nil {
			vr.List = []string{strconv.Itoa(int(r.lastExit.code))}
		}
	case "FUNCNAME":
		// Set while a function runs, including the "source" frames.
		if slices.ContainsFunc(r.funcStack, func(n string) bool { return n != "source" }) {
			vr.Kind, vr.List = expand.Indexed, slices.Clone(r.funcStack)
			slices.Reverse(vr.List)
			if r.mainFile != "" {
				vr.List = append(vr.List, "main") // like bash, in scripts
			}
		}
	case "SECONDS":
		base := r.secondsBase
		if base.IsZero() {
			base = shellStart
		}
		vr.Kind, vr.Str = expand.String, strconv.Itoa(int(time.Since(base).Seconds()))
	case "EPOCHSECONDS":
		vr.Kind, vr.Str = expand.String, strconv.FormatInt(time.Now().Unix(), 10)
	case "EPOCHREALTIME":
		now := time.Now()
		vr.Kind, vr.Str = expand.String, fmt.Sprintf("%d.%06d", now.Unix(), now.Nanosecond()/1000)
	case "RANDOM": // not for cryptographic use
		// Without a seed we use the global generator, which is seeded randomly
		// and also uses ChaCha8. Note that [Runner.subshell] does not copy the
		// seeded generator, so subshells start afresh like in bash.
		var n int
		if r.rand != nil {
			n = r.rand.IntN(randomMax)
		} else {
			n = mathrand.IntN(randomMax)
		}
		vr.Kind, vr.Str = expand.String, strconv.Itoa(n)
	case "SRANDOM":
		// The global generator is ChaCha8, seeded by the system. crypto/rand
		// would do as well, but loading it slows down every start of the shell.
		vr.Kind, vr.Str = expand.String, strconv.FormatUint(uint64(mathrand.Uint32()), 10)
	case "DIRSTACK":
		// Like dirs, the top of the stack comes first.
		vr.Kind, vr.List = expand.Indexed, slices.Clone(r.dirStack)
		slices.Reverse(vr.List)
	case "0":
		vr.Kind = expand.String
		if r.filename != "" {
			vr.Str = r.filename
		} else {
			vr.Str = "bsh"
		}
	default:
		// Positional parameters like $1 or ${10}.
		if name[0] >= '1' && name[0] <= '9' && strings.Trim(name, "0123456789") == "" {
			if n, err := strconv.Atoi(name); err == nil && n <= len(r.Params) {
				vr.Kind = expand.String
				vr.Str = r.Params[n-1]
			}
		}
	}
	if vr.Kind != expand.Unknown {
		vr.Set = true
		return vr
	}
	if vr := r.writeEnv.Get(name); vr.Declared() {
		return vr
	}
	if strings.HasSuffix(name, "]") {
		return r.elemVar(name)
	}
	return shellInfoVar(name)
}

// shellStart is when the shell started, for SECONDS.
var shellStart = time.Now()

// BashVersion is the version of bash which bsh aims to be compatible with,
// reported in BASH_VERSION so that scripts checking for bash features work.
var BashVersion = [...]string{"5", "2", "0", "1", "release"}

// PromptInfo returns what a prompt shows about the shell, for ${x@P}.
func (r *Runner) PromptInfo() expand.PromptInfo {
	if !r.didReset {
		r.Reset()
	}
	version := BashVersion[0] + "." + BashVersion[1]
	return expand.PromptInfo{
		Dir:     r.envGet("PWD"),
		Home:    r.envGet("HOME"),
		DirTrim: r.envGet("PROMPT_DIRTRIM"),
		Shell:   "bsh",
		Version: version,
		Release: version + "." + BashVersion[2],
		Jobs:    len(r.jobList()),
		Command: 1,
		Visible: term.Visible,
	}
}

// shellInfoVar returns the variables bash sets to describe itself and the
// system, unless they were assigned.
func shellInfoVar(name string) expand.Variable {
	var vr expand.Variable
	switch name {
	case "BASH_VERSION":
		v := BashVersion
		vr.Kind, vr.Str = expand.String, v[0]+"."+v[1]+"."+v[2]+"("+v[3]+")-"+v[4]
	case "BASH_VERSINFO":
		vr.Kind, vr.List = expand.Indexed, append(BashVersion[:], runtime.GOARCH+"-"+runtime.GOOS)
	case "BASH":
		if exe, err := os.Executable(); err == nil {
			vr.Kind, vr.Str = expand.String, exe
		}
	case "OSTYPE":
		vr.Kind, vr.Str = expand.String, osType()
	case "HOSTTYPE":
		vr.Kind, vr.Str = expand.String, map[string]string{"amd64": "x86_64", "arm64": "aarch64", "386": "i686"}[runtime.GOARCH]
		if vr.Str == "" {
			vr.Str = runtime.GOARCH
		}
	case "MACHTYPE":
		vr = shellInfoVar("HOSTTYPE")
		vr.Str += "-" + runtime.GOOS
	case "HOSTNAME":
		if h, err := os.Hostname(); err == nil {
			vr.Kind, vr.Str = expand.String, h
		}
	}
	if vr.Kind != expand.Unknown {
		vr.Set = true
	}
	return vr
}

func (r *Runner) envGet(name string) string {
	_, vr := r.resolveName(name)
	return vr.String()
}

// varErr reports a variable error, if any, and returns it for the caller
// to fail the command at hand. A fatal error, such as a value over the
// limits in [expand], abandons the current commands like an expansion error.
func (r *Runner) varErr(err error) error {
	if _, ok := errors.AsType[internal.FatalError](err); ok {
		r.expandErr(err)
	} else if err != nil {
		r.errf("%v\n", err)
	}
	return err
}

// failVar reports a variable error like [Runner.varErr].
func (r *Runner) failVar(format string, args ...any) error {
	return r.varErr(fmt.Errorf(format, args...))
}

// invalidIdent reports that a builtin got an argument which is not a valid
// identifier, returning the exit status, like Bash.
func (r *Runner) invalidIdent(builtin, arg string) uint8 {
	r.errf("%s: `%s': not a valid identifier\n", builtin, arg)
	return 1
}

func (r *Runner) invalidIdentErr(arg string) error {
	return r.failVar("`%s': not a valid identifier", arg)
}

// delVar unsets a variable, reporting any error like [Runner.varErr].
// A nameref unsets the variable it refers to.
func (r *Runner) delVar(name string) error {
	name, _ = r.resolveName(name)
	if base, sub, ok := cutElemSubscript(name); ok {
		return r.unsetElem(base, sub)
	}
	return r.unsetVar(name)
}

// unsetVar is like [Runner.delVar] for a nameref itself.
func (r *Runner) unsetVar(name string) error {
	if name == "FUNCNEST" {
		r.funcNest = 0
	}
	err := r.writeEnv.unset(name)
	if name == "OPTIND" {
		r.resetGetopts()
	}
	if errors.Is(err, errReadOnly) {
		return r.failVar("unset: %s: cannot unset: %w", name, errReadOnly)
	}
	return r.varErr(err)
}

// resolveName follows any namerefs, returning the name of the variable
// which name ultimately refers to. The variable is returned too.
func (r *Runner) resolveName(name string) (string, expand.Variable) {
	vr := r.lookupVar(name)
	if n, v := vr.Resolve(expandEnv{r}); n != "" {
		return n, v
	}
	return name, vr
}

// setVarString sets a variable's value to a string, keeping its attributes
// such as whether it is exported. Errors are handled like in [Runner.varErr].
func (r *Runner) setVarString(name, value string) error {
	if base, sub, ok := cutElemSubscript(name); ok {
		return r.setElemString(base, sub, value)
	}
	vr := r.lookupVar(name)
	if vr.Kind == expand.NameRef && vr.Str == "" {
		// Like an assignment, this sets the target of a nameref without one.
		return r.setNameRef(name, vr, value, true)
	}
	if n, v := vr.Resolve(expandEnv{r}); n != "" {
		name, vr = n, v
		if base, sub, ok := cutElemSubscript(name); ok {
			return r.setElemString(base, sub, value)
		}
	}
	return r.setVar(name, withString(vr, value))
}

// withString returns a variable with a string assigned to it, which is the
// first element of an array.
func withString(vr expand.Variable, value string) expand.Variable {
	switch vr.Kind {
	case expand.Indexed:
		vr.List, vr.Indexes = indexedElems(vr)
		vr.List, vr.Indexes = internal.SetIndexedElem(vr.List, vr.Indexes, 0, value)
	case expand.Associative:
		vr.Map = maps.Clone(vr.Map)
		if vr.Map == nil {
			vr.Map = make(map[string]string)
		}
		vr.Map["0"] = value
	default:
		vr.Kind, vr.Str = expand.String, value
	}
	vr.Set = true
	return vr
}

// setElemString sets an array element named like a[3] or h[key], as printf
// -v and read do, as if assigned with name[sub]='value'.
func (r *Runner) setElemString(name, sub, value string) error {
	as, err := r.elemAssign(name, sub, &syntax.Assign{Value: expandedWord(value)}, false)
	if err != nil {
		return err
	}
	prev := r.lookupVar(name)
	if done, err := r.assignInPlace(name, prev, as); done {
		return err
	}
	name, vr, err := r.assignVal(name, prev, as, "")
	if err != nil {
		return err
	}
	return r.setVar(name, vr)
}

// elemAssign returns an assignment to name[sub] of what as assigns. assoc is
// set if that makes the variable an associative array.
func (r *Runner) elemAssign(name, sub string, as *syntax.Assign, assoc bool) (*syntax.Assign, error) {
	elem := *as
	elem.Name = &syntax.Lit{Value: name}
	if _, vr := r.resolveName(name); (assoc || vr.Kind == expand.Associative) && sub != "" {
		elem.Index = expandedWord(r.fieldKey(sub))
		return &elem, nil
	}
	expr, err := newParser().Arithmetic(strings.NewReader(sub))
	if err != nil || expr == nil || sub == "@" || sub == "*" {
		return nil, r.failVar("%s[%s]: bad array subscript", name, sub)
	}
	elem.Index = expr
	return &elem, nil
}

// fieldKey returns the key which the subscript of an associative array stands
// for when given to a builtin, like in unset 'm[$key]'. Like in bash, quotes
// and expansions work as in a script.
func (r *Runner) fieldKey(sub string) string {
	if !strings.ContainsAny(sub, "$`\"'\\") || r.shopt("assoc_expand_once") {
		return sub
	}
	key, err := expand.SubscriptKey(r.ecfg, sub)
	if err != nil {
		r.expandErr(err)
		return sub
	}
	return key
}

// lookupElem returns an array element named like a[3] or h[key], and
// whether it is set, as test -v and {a[1]}>&- look it up. a[@] and a[*]
// are set when the array has any elements; their value is the first. Like in
// Bash, they are keys of an associative array like any other.
func (r *Runner) lookupElem(name, sub string) (string, bool) {
	_, vr := r.resolveName(name)
	switch vr.Kind {
	case expand.Associative:
		v, ok := vr.Map[r.fieldKey(sub)]
		return v, ok
	case expand.Unknown, expand.Indexed, expand.String:
		list, indexes := indexedElems(vr)
		if sub == "@" || sub == "*" {
			if len(list) == 0 {
				return "", false
			}
			return list[0], true
		}
		expr, err := newParser().Arithmetic(strings.NewReader(sub))
		if err != nil || expr == nil {
			return "", false
		}
		i, err := r.subscript(expr)
		if err != nil {
			return "", false
		}
		k, ok := internal.IndexedAbs(list, indexes, i)
		if !ok {
			r.errf("%s: bad array subscript\n", name)
			return "", false
		}
		return internal.IndexedElem(list, indexes, k)
	}
	return "", false
}

// setNameRef sets the target of the nameref vr, keeping its attributes.
// Errors are handled like in [Runner.varErr]; see [Runner.checkNameRefTarget].
func (r *Runner) setNameRef(name string, vr expand.Variable, target string, allowSelf bool) error {
	if err := r.checkNameRefTarget("", name, target, allowSelf); err != nil {
		return err
	}
	vr.Set, vr.Str = true, target
	return r.setVar(name, vr)
}

// checkNameRefTarget fails like [Runner.varErr] if the nameref name cannot
// refer to target, which must be a variable name. Unless allowSelf is set,
// like for an assignment, target cannot be the nameref itself either.
// A declaration builtin like declare, given as decl, reports errors its own
// way, like in Bash.
func (r *Runner) checkNameRefTarget(decl, name, target string, allowSelf bool) error {
	prefix := ""
	if decl != "" {
		prefix = decl + ": "
	}
	switch {
	case !allowSelf && target == name:
		return r.failVar("%s%s: nameref variable self references not allowed", prefix, name)
	case syntax.ValidName(target):
		return nil
	case strings.HasSuffix(target, "]"):
		if _, _, ok := cutElemSubscript(target); ok {
			return nil
		}
	}
	if decl != "" {
		return r.failVar("%s`%s': invalid variable name for name reference", prefix, target)
	}
	return r.invalidIdentErr(target)
}

// setVar sets a variable, reporting any error like [Runner.varErr].
// Namerefs must have been followed already; see [Runner.setVarIn].
func (r *Runner) setVar(name string, vr expand.Variable) error {
	return r.varErr(r.setVarIn(name, vr, declPlain))
}

// declScope is the scope which a declaration builtin assigns in.
type declScope uint8

const (
	declPlain  declScope = iota // like a plain assignment; see [overlayEnviron.Set]
	declLocal                   // the current scope, like `local`
	declGlobal                  // the global scope, like `declare -g`
)

// errReadOnly is returned when trying to modify a read-only variable.
var errReadOnly = errors.New("readonly variable")

// errAbandoned is returned by [Runner.assignVal] when an expansion error
// abandoned the current commands, which it has already reported.
var errAbandoned = errors.New("assignment abandoned")

// randomMax is one past the highest value that RANDOM expands to, like in Bash.
const randomMax = 32768

// setVarIn sets a variable in the given scope. The name must have any
// nameref followed already, as done by [Runner.assignVal] and
// [Runner.resolveName], since declaring a nameref sets the nameref itself.
func (r *Runner) setVarIn(name string, vr expand.Variable, scope declScope) error {
	if name == "_" {
		r.lastArg.set(vr.String())
		return nil
	}
	if r.opts[optAllExport] {
		vr.Exported = true
	}
	if vr.Integer || vr.Lower || vr.Upper {
		var err error
		if vr, err = r.applyAttrs(vr); err != nil {
			return err
		}
	}
	// An array is bounded like the fields of an expansion, as it can
	// outgrow them via a+=(...). Strings are checked where they are built.
	if len(vr.List) > internal.MaxExpandFields || len(vr.Map) > internal.MaxExpandFields {
		return internal.Fatalf("%s: value would exceed %d elements", name, internal.MaxExpandFields)
	}
	var err error
	switch scope {
	case declLocal:
		err = r.writeEnv.setLocal(name, vr)
	case declGlobal:
		err = r.writeEnv.setGlobal(name, vr)
	default:
		err = r.writeEnv.Set(name, vr)
	}
	if err != nil {
		return err
	}
	if name == "SECONDS" && vr.Kind == expand.String {
		// Assigning to SECONDS sets the count it continues from.
		n, _ := strconv.Atoi(vr.Str)
		r.secondsBase = time.Now().Add(-time.Duration(n) * time.Second)
	}
	if name == "FUNCNEST" {
		r.funcNest = int(atoi(vr.String()))
	}
	if name == "OPTIND" {
		r.resetGetopts()
	}
	if name == "RANDOM" && vr.Kind == expand.String {
		// Assigning to RANDOM seeds its generator; the stored value is never
		// read, as [Runner.lookupVar] always computes a new number. We only
		// seed once the assignment succeeds so that attributes such as
		// read-only still apply. We use ChaCha8 rather than PCG, whose only
		// edge is speed, which is irrelevant next to expanding a variable.
		var seed [32]byte
		binary.LittleEndian.PutUint64(seed[:], uint64(atoi(vr.Str)))
		r.rand = mathrand.New(mathrand.NewChaCha8(seed))
	}
	return nil
}

// cutElemSubscript splits an array element argument like `a[3]`, as used by
// the unset builtin, into the array name and the subscript between brackets.
func cutElemSubscript(arg string) (name, sub string, ok bool) {
	i := strings.IndexByte(arg, '[')
	if i > 0 && strings.HasSuffix(arg, "]") && syntax.ValidName(arg[:i]) {
		return arg[:i], arg[i+1 : len(arg)-1], true
	}
	return "", "", false
}

// unsetElem unsets a single element of an indexed or associative array, like
// `unset 'a[3]'`. Unsetting an indexed array element may leave a hole.
// Errors are handled like in [Runner.delVar].
func (r *Runner) unsetElem(name, sub string) error {
	name, vr := r.resolveName(name)
	switch vr.Kind {
	case expand.Indexed:
		if sub == "@" || sub == "*" {
			// Like Bash, this only unsets the elements.
			vr.List, vr.Indexes = []string{}, nil
			return r.setVar(name, vr)
		}
		expr, err := newParser().Arithmetic(strings.NewReader(sub))
		if err != nil {
			return r.failVar("unset: %s[%s]: bad array subscript", name, sub)
		}
		if expr == nil {
			return nil // an empty subscript like `unset 'a[]'` is a no-op
		}
		i, err := r.subscript(expr)
		if err != nil {
			return err
		}
		k, ok := internal.IndexedAbs(vr.List, vr.Indexes, i)
		if !ok {
			return r.failVar("unset: %s[%s]: bad array subscript", name, sub)
		}
		// TODO: only clone when inside a subshell and getting a var from outside for the first time
		vr.List = slices.Clone(vr.List)
		vr.Indexes = slices.Clone(vr.Indexes)
		vr.List, vr.Indexes = internal.DeleteIndexedElem(vr.List, vr.Indexes, k)
		return r.setVar(name, vr)
	case expand.Associative:
		if vr.ReadOnly {
			return r.failVar("unset: %s: cannot unset: readonly variable", name)
		}
		// TODO: only clone when inside a subshell and getting a var from outside for the first time
		vr.Map = maps.Clone(vr.Map)
		delete(vr.Map, r.fieldKey(sub))
		return r.setVar(name, vr)
	case expand.String:
		// A scalar can be unset via subscript zero.
		if sub == "0" {
			return r.delVar(name)
		}
		return r.failVar("unset: %s: not an array variable", name)
	}
	return nil
}

// setElem sets an element of an existing array without copying the others,
// at key for an associative array and at index otherwise. It reports false,
// changing nothing, when the variable must be set via [Runner.setVar].
// The value must already be what the variable's attributes make of it.
func (r *Runner) setElem(name string, assoc bool, index int, key, val string) bool {
	if r.opts[optAllExport] {
		return false
	}
	scope, vr := r.writeEnv.settable(name)
	switch {
	case vr == nil || len(vr.List) >= internal.MaxExpandFields || len(vr.Map) >= internal.MaxExpandFields:
		return false
	case assoc && vr.Kind == expand.Associative:
		scope.own(vr)
		if vr.Map == nil {
			vr.Map = make(map[string]string)
		}
		vr.Map[key] = val
	case !assoc && vr.Kind == expand.Indexed:
		scope.own(vr)
		vr.List, vr.Indexes = internal.SetIndexedElem(vr.List, vr.Indexes, index, val)
	default:
		return false
	}
	vr.Set = true
	return true
}

// appendElems is like [Runner.setElem], but adding to the end of an indexed
// array.
func (r *Runner) appendElems(name string, vals []string) bool {
	if r.opts[optAllExport] {
		return false
	}
	scope, vr := r.writeEnv.settable(name)
	if vr == nil || vr.Kind != expand.Indexed || len(vr.List)+len(vals) > internal.MaxExpandFields {
		return false
	}
	scope.own(vr)
	if vr.Indexes != nil {
		index := internal.IndexedMax(vr.List, vr.Indexes) + 1
		for i := range vals {
			vr.Indexes = append(vr.Indexes, index+i)
		}
	}
	vr.List = append(vr.List, vals...)
	if vr.List == nil {
		vr.List = []string{} // set, but without elements
	}
	vr.Set = true
	return true
}

// setString sets an existing string variable without any special meaning.
// It reports false, changing nothing, when it must be set via
// [Runner.setVar].
func (r *Runner) setString(name, val string) bool {
	if r.opts[optAllExport] || !plainName(name) && dynamicVar(name) {
		return false
	}
	_, vr := r.writeEnv.modifiable(name)
	if vr == nil || vr.Kind != expand.String {
		return false
	}
	vr.setStr(val)
	return true
}

// dynamicVar reports whether getting or setting a variable takes more than
// loading or storing its value.
func dynamicVar(name string) bool {
	return name == "IFS" || slices.Contains(dynamicVars, name)
}

// intVar returns the value of a variable which is set to a number.
func (r *Runner) intVar(name string) (int64, bool) {
	if plainName(name) {
		vr, env := r.writeEnv.find(name)
		if vr != nil {
			if vr.Kind != expand.String || !vr.Set {
				return 0, false
			}
			return vr.int()
		}
		if env == nil {
			return 0, false
		}
	}
	vr := r.lookupVar(name)
	if vr.Kind != expand.String || !vr.Set {
		return 0, false
	}
	return expand.ParseArithmNum(vr.Str)
}

// minStrBuf is how long a string is before [Runner.appendString] keeps spare
// capacity for it.
const minStrBuf = 128

// appendString is like [Runner.setElem], but adding to the end of a string.
func (r *Runner) appendString(name, val string) bool {
	if r.opts[optAllExport] {
		return false
	}
	_, vr := r.writeEnv.modifiable(name)
	if vr == nil || vr.Kind != expand.String || !vr.Set {
		return false
	}
	switch name {
	case "SECONDS", "RANDOM":
		return false // see [Runner.setVarIn]
	}
	size := len(vr.Str) + len(val)
	if size < minStrBuf || size > internal.MaxExpandSize {
		return false
	}
	vr.appendStr(unsafe.Slice(unsafe.StringData(val), len(val)))
	return true
}

// appendStr adds to the end of a string which has at least [minStrBuf] bytes
// then.
func (vr *namedVariable) appendStr(val []byte) {
	if vr.strBuf == nil {
		vr.strBuf = append(make([]byte, 0, 2*(len(vr.Str)+len(val))), vr.Str...)
	}
	vr.strBuf = append(vr.strBuf, val...)
	vr.Str = unsafe.String(unsafe.SliceData(vr.strBuf), len(vr.strBuf))
}

// assignInPlace runs an assignment like x+=y, x[i]=y or x+=(y) if it can be
// done by modifying the variable, which takes time in proportion to what is
// added rather than to the entire value. It reports false, having done
// nothing, when [Runner.assignVal] and [Runner.setVar] must be used instead.
// They define how an assignment behaves; keep the two in sync.
//
// A plain x=y is covered too, as most assignments are.
func (r *Runner) assignInPlace(name string, prev expand.Variable, as *syntax.Assign) (bool, error) {
	if prev.Kind == expand.NameRef {
		if prev.Str == "" {
			return false, nil
		}
		var err error
		if name, prev, as, err = r.resolveAssign(prev, as); err != nil {
			return true, err
		}
	}
	attrs := prev.Integer || prev.Lower || prev.Upper
	if prev.ReadOnly || attrs && prev.Kind == expand.String || r.opts[optAllExport] {
		return false, nil
	}
	exiting := r.exit.exiting
	abandoned := func() bool { return r.exit.exiting && !exiting }
	switch {
	case as.Array != nil:
		if !as.Append || prev.Kind != expand.Indexed {
			return false, nil
		}
		for _, elem := range as.Array.Elems {
			if elem.Index != nil {
				return false, nil
			}
		}
		var vals []string
		for _, elem := range as.Array.Elems {
			vals = append(vals, r.fields(elem.Value)...)
			if abandoned() {
				return true, errAbandoned
			}
			if len(vals) > internal.MaxExpandFields {
				break
			}
		}
		if attrs {
			for i, val := range vals {
				var err error
				if vals[i], err = r.convertAttrs(prev, val); err != nil {
					return true, r.varErr(err)
				}
			}
		}
		if !r.appendElems(name, vals) {
			prev.List, prev.Indexes = indexedElems(prev)
			for _, val := range vals {
				prev.List, prev.Indexes = internal.SetIndexedElem(prev.List, prev.Indexes,
					internal.IndexedMax(prev.List, prev.Indexes)+1, val)
			}
			prev.Set = true
			return true, r.setVar(name, prev)
		}
		return true, nil

	case prev.Kind == expand.Associative, prev.Kind == expand.Indexed:
		str := ""
		if as.Value != nil {
			if str = r.assignWord(as.Value); abandoned() {
				return true, errAbandoned
			}
			prev = r.reread(name, prev, as.Value)
		}
		assoc := prev.Kind == expand.Associative
		index, key, old := 0, "0", ""
		if assoc {
			if as.Index != nil {
				if key = r.assignKey(name, as.Index); abandoned() {
					return true, errAbandoned
				}
			}
			old = prev.Map[key]
		} else {
			if as.Index != nil {
				i, err := r.assignIndex(name, as.Index)
				if err != nil {
					return true, err
				}
				var ok bool
				if index, ok = internal.IndexedAbs(prev.List, prev.Indexes, i); !ok {
					return true, r.failVar("%s[%s]: bad array subscript", name, subscriptText(as.Index))
				}
			}
			old, _ = internal.IndexedElem(prev.List, prev.Indexes, index)
		}
		if as.Append {
			var err error
			if str, err = r.appendValue(prev, old, str); err != nil {
				return true, err
			}
		}
		if attrs {
			var err error
			if str, err = r.convertAttrs(prev, str); err != nil {
				return true, r.varErr(err)
			}
		}
		if len(str) > internal.MaxExpandSize {
			r.expandErr(internal.Fatalf("%s: value would exceed %d bytes", name, internal.MaxExpandSize))
			return true, errAbandoned
		}
		if r.setElem(name, assoc, index, key, str) {
			return true, nil
		}
		// Such as when there are too many elements.
		if assoc {
			prev.Map = maps.Clone(prev.Map)
			if prev.Map == nil {
				prev.Map = make(map[string]string)
			}
			prev.Map[key] = str
		} else {
			prev.List, prev.Indexes = indexedElems(prev)
			prev.List, prev.Indexes = internal.SetIndexedElem(prev.List, prev.Indexes, index, str)
		}
		prev.Set = true
		return true, r.setVar(name, prev)

	case prev.Kind == expand.String && !as.Append && as.Index == nil:
		str := ""
		if as.Value != nil {
			if str = r.assignWord(as.Value); abandoned() {
				return true, errAbandoned
			}
		}
		if len(str) <= internal.MaxExpandSize && r.setString(name, str) {
			return true, nil
		}
		if len(str) > internal.MaxExpandSize {
			r.expandErr(internal.Fatalf("%s: value would exceed %d bytes", name, internal.MaxExpandSize))
			return true, errAbandoned
		}
		prev.Str, prev.Set = str, true
		return true, r.setVar(name, prev)

	case prev.Kind == expand.String && as.Append && as.Index == nil && len(prev.Str) >= minStrBuf:
		str := ""
		if as.Value != nil {
			if str = r.assignWord(as.Value); abandoned() {
				return true, errAbandoned
			}
		}
		if r.appendString(name, str) {
			return true, nil
		}
		if len(prev.Str)+len(str) > internal.MaxExpandSize {
			r.expandErr(internal.Fatalf("%s: value would exceed %d bytes", name, internal.MaxExpandSize))
			return true, errAbandoned
		}
		prev.Str += str
		prev.Set = true
		return true, r.setVar(name, prev)
	}
	return false, nil
}

// reread updates the value of a variable which is about to be assigned to, as
// expanding the new one may have changed it: x+=$((x=5)) results in 55.
func (r *Runner) reread(name string, prev expand.Variable, val *syntax.Word) expand.Variable {
	if !prev.Set || !mayAssign(val.Parts) {
		return prev
	}
	if _, vr := r.resolveName(name); vr.Set && vr.Kind == prev.Kind {
		prev.Str, prev.List, prev.Indexes, prev.Map = vr.Str, vr.List, vr.Indexes, vr.Map
	}
	return prev
}

// mayAssign reports whether expanding a word could assign to any variable.
func mayAssign(parts []syntax.WordPart) bool {
	for _, part := range parts {
		switch part := part.(type) {
		case *syntax.Lit, *syntax.SglQuoted, *syntax.CmdSubst, *syntax.ProcSubst:
		case *syntax.DblQuoted:
			if mayAssign(part.Parts) {
				return true
			}
		case *syntax.ParamExp:
			if !expand.PlainParam(part) {
				return true
			}
		default:
			return true
		}
	}
	return false
}

func (r *Runner) setFunc(name string, body *syntax.Stmt) {
	if r.funcAttrs[name].readonly {
		r.errf("%s: readonly function\n", name)
		r.exit.code = 1
		return
	}
	r.unshareFuncs()
	if r.Funcs == nil {
		r.Funcs = make(map[string]*syntax.Stmt, 4)
	}
	r.Funcs[name] = body
	r.funcsChanged()
}

// assocKey expands an associative array subscript into its key.
func (r *Runner) assocKey(index syntax.ArithmExpr) string {
	key, err := expand.AssocKey(r.ecfg, index)
	r.expandErr(err)
	return key
}

// assignKey is like assocKey for an assignment to the element of the array
// called name. Like in Bash, an empty key abandons the current commands.
func (r *Runner) assignKey(name string, index syntax.ArithmExpr) string {
	key := r.assocKey(index)
	if key == "" && !r.exit.exiting {
		r.badSubscript(name, index)
	}
	return key
}

// assignIndex is like assignKey for the subscript of an indexed array.
func (r *Runner) assignIndex(name string, index syntax.ArithmExpr) (int, error) {
	if text, ok := index.(*syntax.ArithmText); ok && len(text.Parts) == 0 {
		return 0, r.badSubscript(name, index)
	}
	return r.subscript(index)
}

func (r *Runner) badSubscript(name string, index syntax.ArithmExpr) error {
	err := internal.Fatalf("%s[%s]: bad array subscript", name, subscriptText(index))
	r.expandErr(err)
	return err
}

// subscriptText returns a subscript as it was written, for an error. Expanding
// it once more could have effects.
func subscriptText(index syntax.ArithmExpr) string {
	printer := syntax.NewPrinter(syntax.SingleLine(true))
	var sb strings.Builder
	for _, part := range arithm.Word(index).Parts {
		if sq, ok := part.(*syntax.SglQuoted); ok && !sq.Left.IsValid() {
			sb.WriteString(sq.Value) // an operator
		} else {
			printer.Print(&sb, part)
		}
	}
	return sb.String()
}

func stringIndex(index syntax.ArithmExpr) bool {
	w, ok := index.(*syntax.Word)
	if !ok || len(w.Parts) != 1 {
		return false
	}
	switch w.Parts[0].(type) {
	case *syntax.DblQuoted, *syntax.SglQuoted:
		return true
	}
	return false
}

// TODO: make assignVal and [setVar] consistent with the [expand.WriteEnviron] interface

// indexedElems returns a copy of a variable's elements as an indexed array,
// where a string value is the first element.
func indexedElems(vr expand.Variable) ([]string, []int) {
	switch {
	case vr.Kind == expand.Indexed:
		// TODO: only clone when inside a subshell and getting a var from outside for the first time
		return slices.Clone(vr.List), slices.Clone(vr.Indexes)
	case vr.Kind == expand.String && vr.IsSet():
		return []string{vr.Str}, nil
	}
	return nil, nil
}

// convertKind converts a variable to the kind given by a declaration flag
// like -a or -A, if any, like Bash does: a string becomes the first
// element, whereas an array cannot be converted to the other kind of array.
// Errors are handled like in [Runner.delVar].
func (r *Runner) convertKind(name string, vr expand.Variable, valType string) (expand.Variable, error) {
	switch valType {
	case "-a":
		switch vr.Kind {
		case expand.Associative:
			return vr, r.failVar("declare: %s: cannot convert associative to indexed array", name)
		case expand.Indexed:
		default:
			vr.List, vr.Indexes = indexedElems(vr)
			vr.Kind, vr.Str = expand.Indexed, ""
		}
	case "-A":
		switch vr.Kind {
		case expand.Indexed:
			return vr, r.failVar("declare: %s: cannot convert indexed to associative array", name)
		case expand.Associative:
		default:
			if vr.IsSet() {
				vr.Map = map[string]string{"0": vr.Str}
			}
			vr.Kind, vr.Str = expand.Associative, ""
		}
	}
	return vr, nil
}

// assignVal computes a variable's new value for an assignment word like
// x=y, x+=y, x[i]=y, x=(a b), or x+=(a b), given its current value.
// valType is "-a", "-A", or "-n" when a declaration builtin gives the kind.
// The name is returned too, as a nameref is resolved first.
// Errors are handled like in [Runner.delVar].
// Like Bash, an expansion error which abandons the current commands
// leaves the variable unchanged, returning [errAbandoned].
func (r *Runner) assignVal(name string, prev expand.Variable, as *syntax.Assign, valType string) (string, expand.Variable, error) {
	exiting := r.exit.exiting
	abandoned := func() bool { return r.exit.exiting && !exiting }
	str := ""
	if as.Value != nil {
		if str = r.assignWord(as.Value); abandoned() {
			return name, prev, errAbandoned
		}
		prev = r.reread(name, prev, as.Value)
	}
	if prev.Kind == expand.NameRef && prev.Str == "" && valType != "-n" {
		// Assigning to a nameref without a target, like `declare -n r; r=x`,
		// sets the target. A declaration builtin checks it on its own.
		valType = "-n"
		if str != "" && as.Array == nil {
			if err := r.checkNameRefTarget("", name, str, true); err != nil {
				return name, prev, err
			}
		}
	}
	if valType != "-n" {
		// Assigning to a nameref assigns to the variable it refers to,
		// unless we are declaring the nameref itself.
		if prev.Kind == expand.NameRef {
			var err error
			if name, prev, as, err = r.resolveAssign(prev, as); err != nil {
				return name, prev, err
			}
		}
	}
	prev, err := r.convertKind(name, prev, valType)
	if err != nil {
		return name, prev, err
	}
	if as.Array != nil {
		prev, err := r.assignArray(name, prev, as, abandoned)
		return name, prev, err
	}
	// A scalar value like x=y or x[i]+=y; `x=` has no value at all.
	switch {
	case valType == "-n":
		prev.Kind, prev.Str = expand.NameRef, str
	case prev.Kind == expand.Associative:
		key := "0"
		if as.Index != nil {
			if key = r.assignKey(name, as.Index); abandoned() {
				return name, prev, errAbandoned
			}
		}
		// TODO: only clone when inside a subshell and getting a var from outside for the first time
		prev.Map = maps.Clone(prev.Map)
		if prev.Map == nil {
			prev.Map = make(map[string]string)
		}
		if as.Append {
			var err error
			if str, err = r.appendValue(prev, prev.Map[key], str); err != nil {
				return name, prev, err
			}
		}
		prev.Map[key] = str
	case prev.Kind == expand.Indexed || as.Index != nil:
		// Assigning to an element, where a plain x=y sets the first one.
		list, indexes := indexedElems(prev)
		k := 0
		if as.Index != nil {
			i, err := r.assignIndex(name, as.Index)
			if err != nil {
				return name, prev, err
			}
			var ok bool
			if k, ok = internal.IndexedAbs(list, indexes, i); !ok {
				return name, prev, r.failVar("%s[%s]: bad array subscript", name, subscriptText(as.Index))
			}
		}
		if as.Append {
			old, _ := internal.IndexedElem(list, indexes, k)
			var err error
			if str, err = r.appendValue(prev, old, str); err != nil {
				return name, prev, err
			}
		}
		list, indexes = internal.SetIndexedElem(list, indexes, k, str)
		prev.Kind, prev.Str = expand.Indexed, ""
		prev.List, prev.Indexes = list, indexes
	default:
		if as.Append && prev.Kind == expand.String {
			var err error
			if str, err = r.appendValue(prev, prev.Str, str); err != nil {
				return name, prev, err
			}
		}
		prev.Kind, prev.Str = expand.String, str
	}
	// Appending can grow a value past the limits in [expand].
	if len(str) > internal.MaxExpandSize {
		r.expandErr(internal.Fatalf("%s: value would exceed %d bytes", name, internal.MaxExpandSize))
		return name, prev, errAbandoned
	}
	prev.Set = true
	return name, prev, nil
}

// appendValue returns the result of += given the old value, which is a sum for
// a variable with the integer attribute.
func (r *Runner) appendValue(vr expand.Variable, old, val string) (string, error) {
	if !vr.Integer {
		return old + val, nil
	}
	sum := 0
	for _, s := range []string{old, val} {
		n, err := expand.ArithmString(r.ecfg, "", s)
		if err != nil {
			return "", r.varErr(internal.Fatal(err))
		}
		sum += n
	}
	return strconv.Itoa(sum), nil
}

// resolveAssign follows the nameref vr for an assignment, which it returns
// along with the variable to assign to. It differs from the given one if the
// nameref refers to an array element.
func (r *Runner) resolveAssign(vr expand.Variable, as *syntax.Assign) (string, expand.Variable, *syntax.Assign, error) {
	name, target := vr.Resolve(expandEnv{r})
	base, sub, ok := cutElemSubscript(name)
	if !ok {
		return name, target, as, nil
	}
	if as.Index != nil || as.Array != nil {
		return name, target, as, r.invalidIdentErr(name)
	}
	as, err := r.elemAssign(base, sub, as, false)
	return base, r.lookupVar(base), as, err
}

// assignArray implements [Runner.assignVal] for an array value,
// returning [errAbandoned] once abandoned reports that an expansion error
// abandoned the current commands.
func (r *Runner) assignArray(name string, prev expand.Variable, as *syntax.Assign, abandoned func() bool) (expand.Variable, error) {
	elems := as.Array.Elems
	assoc := prev.Kind == expand.Associative
	if prev.Kind == expand.Unknown && len(elems) > 0 && stringIndex(elems[0].Index) {
		assoc = true // a quoted subscript like x=(["k"]=v)
	}
	if assoc {
		var amap map[string]string
		if as.Append {
			// TODO: only clone when inside a subshell and getting a var from outside for the first time
			amap = maps.Clone(prev.Map)
		}
		if amap == nil {
			amap = make(map[string]string, len(elems))
		}
		if len(elems) > 0 && elems[0].Index == nil {
			// Like Bash, words without subscripts are key-value pairs,
			// and a subscripted word like [k]=v is taken as a whole.
			var key string
			for i, elem := range elems {
				word := r.literal(elem.Value)
				if elem.Index != nil {
					word = "[" + r.assocKey(elem.Index) + "]=" + word
				}
				if i%2 == 0 {
					key, amap[word] = word, ""
				} else {
					amap[key] = word
				}
				if abandoned() {
					return prev, errAbandoned
				}
			}
		} else {
			for _, elem := range elems {
				if elem.Index == nil {
					return prev, r.failVar("%s: %s: must use subscript when assigning associative array", name, r.literal(elem.Value))
				}
				key := r.assignKey("", elem.Index)
				if abandoned() {
					return prev, errAbandoned
				}
				val := r.assignWord(elem.Value)
				if elem.Append {
					val = amap[key] + val
				}
				amap[key] = val
				if abandoned() {
					return prev, errAbandoned
				}
			}
		}
		prev.Kind, prev.Str = expand.Associative, ""
		prev.Map = amap
		prev.Set = true
		return prev, nil
	}
	// The base array which the new elements are set on; empty unless
	// we are appending to an existing value.
	var list []string
	var indexes []int
	if as.Append {
		list, indexes = indexedElems(prev)
	}
	// Evaluate values for each array element. An explicit index like
	// [5]=x resets our index counter, which otherwise advances for every
	// value, starting after the maximum index of the base array.
	index := internal.IndexedMax(list, indexes) + 1
	for _, elem := range elems {
		if elem.Index != nil {
			// Index resets our index with a literal value.
			i, err := r.assignIndex("", elem.Index)
			if err != nil {
				return prev, err
			}
			var ok bool
			if index, ok = internal.IndexedAbs(list, indexes, i); !ok {
				return prev, r.failVar("%s: bad array subscript", name)
			}
			val := r.assignWord(elem.Value)
			if elem.Append {
				old, _ := internal.IndexedElem(list, indexes, index)
				val = old + val
			}
			list, indexes = internal.SetIndexedElem(list, indexes, index, val)
			index++
		} else {
			// Implicit index, advancing for every word.
			vals := r.fields(elem.Value)
			switch {
			case indexes != nil || index != len(list):
				for _, val := range vals {
					list, indexes = internal.SetIndexedElem(list, indexes, index, val)
					index++
				}
			case list == nil:
				list, index = vals, len(vals)
			default:
				list = append(list, vals...)
				index = len(list)
			}
		}
		if abandoned() {
			return prev, errAbandoned
		}
		// Each word may add a million elements, so stop before the next one;
		// [Runner.setVarIn] fails on the result.
		if len(list) > internal.MaxExpandFields {
			break
		}
	}
	if list == nil {
		// An empty array like a=() must still expand to zero fields.
		list = []string{}
	}
	prev.Kind, prev.Str = expand.Indexed, ""
	prev.List, prev.Indexes = list, indexes
	prev.Set = true
	return prev, nil
}

// applyAttrs transforms a value being assigned as its attributes say:
// declare -i evaluates it as arithmetic, -l and -u change its case.
func (r *Runner) applyAttrs(vr expand.Variable) (expand.Variable, error) {
	conv := func(s string) (string, error) { return r.convertAttrs(vr, s) }
	var err error
	switch vr.Kind {
	case expand.String:
		if vr.IsSet() {
			vr.Str, err = conv(vr.Str)
		}
	case expand.Indexed:
		list := slices.Clone(vr.List)
		for i := range list {
			if list[i], err = conv(list[i]); err != nil {
				break
			}
		}
		vr.List = list
	case expand.Associative:
		m := make(map[string]string, len(vr.Map))
		for k, v := range vr.Map {
			if m[k], err = conv(v); err != nil {
				break
			}
		}
		vr.Map = m
	}
	return vr, err
}

// convertAttrs is [Runner.applyAttrs] for the value of a string or element.
func (r *Runner) convertAttrs(vr expand.Variable, s string) (string, error) {
	switch {
	case vr.Integer:
		if plainInt(s) {
			return s, nil
		}
		if strings.TrimSpace(s) == "" {
			return "0", nil
		}
		n, err := expand.ArithmString(r.ecfg, "", s)
		if err != nil {
			return "", internal.Fatal(err)
		}
		return strconv.Itoa(n), nil
	case vr.Lower:
		return strings.ToLower(s), nil
	case vr.Upper:
		return strings.ToUpper(s), nil
	}
	return s, nil
}
