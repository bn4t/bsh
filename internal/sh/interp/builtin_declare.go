// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// funcAttrs are the attributes of a function, as set by export -f and such.
type funcAttrs struct {
	exported, readonly, traced bool
}

// setFuncAttrs changes the attributes of a function. The map is shared with
// subshells, so it is replaced rather than modified.
func (r *Runner) setFuncAttrs(name string, attrs funcAttrs) {
	if r.funcAttrs[name] == attrs {
		return
	}
	r.funcAttrs = maps.Clone(r.funcAttrs)
	if r.funcAttrs == nil {
		r.funcAttrs = make(map[string]funcAttrs)
	}
	r.funcAttrs[name] = attrs
}

// unsetFunc removes a function.
func (r *Runner) unsetFunc(name string) error {
	if r.funcAttrs[name].readonly {
		return r.failVar("unset: %s: cannot unset: readonly function", name)
	}
	r.unshareFuncs()
	delete(r.Funcs, name)
	r.setFuncAttrs(name, funcAttrs{})
	r.funcsChanged()
	return nil
}

// funcEnvPrefix and funcEnvSuffix surround the name of an exported function
// in the environment, like in bash.
const (
	funcEnvPrefix = "BASH_FUNC_"
	funcEnvSuffix = "%%"
)

// isFuncVar reports whether an environment variable is an exported function.
func isFuncVar(name string) bool {
	return strings.HasPrefix(name, funcEnvPrefix) && strings.HasSuffix(name, funcEnvSuffix)
}

// funcEnvs remembers how exported functions are passed to programs, for a shell
// and its subshells.
type funcEnvs struct {
	mu     sync.Mutex
	byName map[string]funcEnv
}

type funcEnv struct {
	body *syntax.Stmt
	env  string
}

// appendFuncEnv adds the environment variables of the exported functions.
func (r *Runner) appendFuncEnv(list []string) []string {
	if len(r.funcAttrs) == 0 {
		return list
	}
	r.funcEnvs.mu.Lock()
	defer r.funcEnvs.mu.Unlock()
	for name, attrs := range r.funcAttrs {
		body := r.Funcs[name]
		if body == nil || !attrs.exported {
			continue
		}
		fn := r.funcEnvs.byName[name]
		if fn.body != body {
			fn = funcEnv{body, funcEnvPrefix + name + funcEnvSuffix + "=() " + string(r.appendFuncBody(nil, body))}
			if r.funcEnvs.byName == nil {
				r.funcEnvs.byName = make(map[string]funcEnv)
			}
			r.funcEnvs.byName[name] = fn
		}
		list = append(list, fn.env)
	}
	return list
}

// importFuncs defines the functions which the shell's environment holds,
// leaving out those which aren't just a function.
func (r *Runner) importFuncs() {
	for key, vr := range r.Env.Each {
		if !isFuncVar(key) || !strings.HasPrefix(vr.Str, "() {") {
			continue
		}
		name := key[len(funcEnvPrefix) : len(key)-len(funcEnvSuffix)]
		file, err := newParser().Parse(strings.NewReader("function "+name+" "+vr.Str), "environment")
		if err == nil && len(file.Stmts) == 1 && len(file.Stmts[0].Redirs) == 0 {
			if fn, ok := file.Stmts[0].Cmd.(*syntax.FuncDecl); ok && fn.Name != nil && fn.Name.Value == name {
				r.setFunc(name, fn.Body)
				r.defFiles.Store(fn.Body, "environment")
				r.setFuncAttrs(name, funcAttrs{exported: true})
				continue
			}
		}
		r.errf("error importing function definition for `%s'\n", name)
	}
}

// appendFuncBody prints the body of a function in braces. Like in bash, these
// are on lines of their own, as scripts remove the first and last lines to get
// what is in between.
func (r *Runner) appendFuncBody(dst []byte, body *syntax.Stmt) []byte {
	block, ok := body.Cmd.(*syntax.Block)
	if ok {
		b := *block
		b.Rbrace = syntax.NewPos(b.End().Offset(), b.End().Line()+1, 1)
		stmt := *body
		stmt.Cmd = &b
		body = &stmt
	} else {
		body = &syntax.Stmt{Position: body.Pos(), Cmd: &syntax.Block{
			Lbrace: body.Pos(),
			Stmts:  []*syntax.Stmt{body},
			Rbrace: syntax.NewPos(body.End().Offset(), body.End().Line()+1, 1),
		}}
	}
	// The printer puts the opening brace on its own line only for a function.
	var sb strings.Builder
	if r.funcPrinter == nil {
		r.funcPrinter = syntax.NewPrinter(syntax.Indent(4), syntax.FunctionNextLine(true))
	}
	r.funcPrinter.Print(&sb, &syntax.Stmt{
		Position: body.Pos(),
		Cmd: &syntax.FuncDecl{
			Position: body.Pos(),
			Parens:   true,
			Name:     &syntax.Lit{Value: "f"},
			Body:     body,
		},
	})
	_, code, _ := strings.Cut(sb.String(), "\n")
	if rest, ok := strings.CutPrefix(code, "{\n"); ok {
		code = "{ \n" + rest
	}
	return append(dst, code...)
}

// appendFunc prints the definition of a function, for declare -f.
func (r *Runner) appendFunc(dst []byte, name string, body *syntax.Stmt) []byte {
	dst = append(append(dst, name...), " () \n"...)
	return append(r.appendFuncBody(dst, body), '\n')
}

func (a funcAttrs) appendDeclare(dst []byte, name string) []byte {
	dst = append(dst, "declare -f"...)
	if a.readonly {
		dst = append(dst, 'r')
	}
	if a.traced {
		dst = append(dst, 't')
	}
	if a.exported {
		dst = append(dst, 'x')
	}
	return append(append(append(dst, ' '), name...), '\n')
}

// appendDeclare prints a declare command which recreates a variable, like
// declare -p, other than that the keys of associative arrays are sorted.
func appendDeclare(dst []byte, name string, vr expand.Variable) []byte {
	flags := vr.Flags()
	if flags == "" {
		flags = "-"
	}
	dst = append(append(append(append(dst, "declare -"...), flags...), ' '), name...)
	if vr.IsSet() {
		dst = append(dst, '=')
		dst = appendDeclValue(dst, vr)
	}
	return append(dst, '\n')
}

func appendDeclValue(dst []byte, vr expand.Variable) []byte {
	switch vr.Kind {
	case expand.Indexed:
		dst = append(dst, '(')
		for i, v := range vr.List {
			if i > 0 {
				dst = append(dst, ' ')
			}
			if vr.Indexes != nil {
				i = vr.Indexes[i]
			}
			dst = strconv.AppendInt(append(dst, '['), int64(i), 10)
			dst = appendDeclQuote(append(dst, "]="...), v)
		}
		return append(dst, ')')
	case expand.Associative:
		dst = append(dst, '(')
		for _, k := range slices.Sorted(maps.Keys(vr.Map)) {
			dst = append(dst, '[')
			if k == "" || k == "@" || k == "*" || hasMeta(k) || expand.NeedsAnsiCQuote(k) {
				dst = appendDeclQuote(dst, k)
			} else {
				dst = append(dst, k...)
			}
			dst = appendDeclQuote(append(dst, "]="...), vr.Map[k])
			dst = append(dst, ' ')
		}
		return append(dst, ')')
	}
	return appendDeclQuote(dst, vr.Str)
}

// appendDeclQuote quotes a value like bash's declare -p: in double quotes,
// or like $'...' if it holds control characters.
func appendDeclQuote(dst []byte, s string) []byte {
	if expand.NeedsAnsiCQuote(s) {
		return expand.AppendAnsiCQuote(dst, s)
	}
	dst = append(dst, '"')
	for i := range len(s) {
		switch s[i] {
		case '\\', '"', '$', '`':
			dst = append(dst, '\\')
		}
		dst = append(dst, s[i])
	}
	return append(dst, '"')
}

// hasMeta reports whether a word needs quotes for the shell to take it as is.
func hasMeta(s string) bool {
	for i := range len(s) {
		switch s[i] {
		case ' ', '\t', '\n', '\'', '"', '\\', '|', '&', ';', '(', ')', '<', '>',
			'!', '{', '}', '*', '[', '?', ']', '^', '$', '`':
			return true
		case '~':
			if i == 0 || s[i-1] == '=' || s[i-1] == ':' {
				return true
			}
		case '#':
			if i == 0 {
				return true
			}
		}
	}
	return false
}

// appendAssignment prints a variable like set does without arguments.
func appendAssignment(dst []byte, name string, vr expand.Variable) []byte {
	dst = append(append(dst, name...), '=')
	switch {
	case vr.Kind == expand.Indexed || vr.Kind == expand.Associative:
		dst = appendDeclValue(dst, vr)
	default:
		dst = appendQuoted(dst, vr.Str)
	}
	return append(dst, '\n')
}

// eachVar calls f for all variables with a valid name, sorted by name.
func (r *Runner) eachVar(f func(name string, vr expand.Variable)) {
	names := make(map[string]string) // normalized to original names
	for name := range r.writeEnv.Each {
		if syntax.ValidName(name) {
			names[r.writeEnv.normalize(name)] = name
		}
	}
	for _, name := range slices.Sorted(maps.Values(names)) {
		if vr := r.lookupVar(name); vr.Declared() {
			f(name, vr)
		}
	}
}

// listVars lists all variables and functions, like set without arguments.
func (r *Runner) listVars() {
	defer r.holdOutput()()
	r.eachVar(func(name string, vr expand.Variable) {
		if vr.IsSet() {
			r.outBytes(appendAssignment(nil, name, vr))
		}
	})
	for _, name := range slices.Sorted(maps.Keys(r.Funcs)) {
		r.outBytes(r.appendFunc(nil, name, r.Funcs[name]))
	}
}

// attrSet is a set of the letters of attributes.
type attrSet uint64

func (a attrSet) has(attr byte) bool { return a&(1<<(attr&63)) != 0 }
func (a *attrSet) add(attr byte)     { *a |= 1 << (attr & 63) }
func (a *attrSet) remove(attr byte)  { *a &^= 1 << (attr & 63) }

// attrs returns the set of some letters.
func attrs(letters string) (a attrSet) {
	for i := range len(letters) {
		a.add(letters[i])
	}
	return a
}

// declFlags are the options of a declaration builtin.
type declFlags struct {
	on, off attrSet // the attributes to set and to unset

	funcs, funcNames bool // -f and -F
	print            bool // -p
	global, inherit  bool // -g and -I
}

func (f *declFlags) has(flag byte) bool { return f.on.has(flag) }

// apply returns an attribute after setting or unsetting it.
func (f *declFlags) apply(was bool, attr byte) bool {
	return (was || f.on.has(attr)) && !f.off.has(attr)
}

// valType returns the option for a kind of variable, if any.
func (f *declFlags) valType() string {
	switch {
	case f.has('a'):
		return "-a"
	case f.has('A'):
		return "-A"
	case f.has('n'):
		return "-n"
	}
	return ""
}

// parse adds the options of an argument, reporting any which is invalid.
func (f *declFlags) parse(variant, arg string) (bad string) {
	valid := "aAfFgiIlnprtux"
	switch variant {
	case "export", "readonly":
		valid = "aAfnp"
	}
	for _, flag := range []byte(arg[1:]) {
		if strings.IndexByte(valid, flag) < 0 {
			return arg[:1] + string(flag)
		}
		set := arg[0] == '-'
		switch flag {
		case 'f':
			f.funcs = set
		case 'F':
			f.funcs, f.funcNames = set, set
		case 'g':
			f.global = set
		case 'I':
			f.inherit = set
		case 'p':
			f.print = set
		case 'n':
			if variant == "export" {
				f.on.remove('x')
				f.off.add('x')
				break
			} else if variant == "readonly" {
				break
			}
			fallthrough
		default:
			if set {
				f.on.add(flag)
			} else {
				f.off.add(flag)
			}
		}
	}
	return ""
}

// declaration is a command like declare or local. Like in Bash, its arguments
// are all expanded before any redirections, and before any of them is assigned,
// other than arrays, which are assigned right away.
type declaration struct {
	variant string // the name of the builtin
	flags   declFlags
	given   attrSet // the attributes which the variant sets without any flags
	scope   declScope
	temp    *overlayEnviron // the assignments before the command, if any

	flagsDone, sawName bool

	badFlag string // the first one which is invalid
	noFunc  bool   // it is a local outside of a function

	named []*syntax.Assign
	buf   [8]*syntax.Assign // for named, usually
}

// declClause runs a declaration builtin like declare, as parsed.
func (r *Runner) declClause(ctx context.Context, cm *syntax.DeclClause) {
	var d declaration
	if r.expandDecl(ctx, &d, cm) {
		r.declare(ctx, &d)
	}
}

// declBuiltin runs a declaration builtin from its fields.
func (r *Runner) declBuiltin(ctx context.Context, name string, args []string) exitStatus {
	r.exit = exitStatus{}
	var d declaration
	r.startDecl(&d, name)
	for _, arg := range args {
		if !d.flag(arg) {
			r.addDecl(ctx, &d, fieldAssign(arg))
		}
	}
	r.declare(ctx, &d)
	return r.exit
}

// fieldAssign returns the assignment which a field stands for.
func fieldAssign(field string) *syntax.Assign {
	name, val, ok := strings.Cut(field, "=")
	as := &syntax.Assign{Name: &syntax.Lit{Value: name}, Naked: !ok}
	if ok {
		as.Value = expandedWord(val)
		as.Name.Value, as.Append = strings.CutSuffix(name, "+")
	}
	return as
}

// startDecl sets what a declaration does without any options.
func (r *Runner) startDecl(d *declaration, variant string) {
	d.variant = variant
	d.named = d.buf[:0]
	switch variant {
	case "declare", "typeset":
		// When used in a function, "declare" acts as "local"
		// unless the "-g" option is used.
		if r.inFunc {
			d.scope = declLocal
		}
	case "local":
		d.scope, d.noFunc = declLocal, !r.inFunc
	case "export":
		d.flags.on.add('x')
	case "readonly":
		d.flags.on.add('r')
	case "nameref":
		d.flags.on.add('n')
	}
	d.given = d.flags.on
}

// flag parses an argument if it holds options. These are only parsed before
// the first name, and "--" ends them, so that a name may start with a dash.
func (d *declaration) flag(arg string) bool {
	if d.flagsDone || len(arg) < 2 || arg[0] != '-' && arg[0] != '+' {
		return false
	}
	if arg == "--" {
		d.flagsDone = true
	} else if bad := d.flags.parse(d.variant, arg); d.badFlag == "" {
		d.badFlag = bad
	}
	return true
}

// expandDecl expands the arguments of a declaration, and traces it. It reports
// false if an error, such as one in an expansion, abandons the command.
func (r *Runner) expandDecl(ctx context.Context, d *declaration, cm *syntax.DeclClause) bool {
	r.startDecl(d, cm.Variant.Value)
	if len(cm.Assigns) > 0 {
		// Like Bash, the arguments are expanded and assigned outside of
		// the temporary environment, which only provides the values of
		// the variables it holds.
		d.temp = r.prefixAssigns(cm.Assigns)
	}
	xtrace := r.opts[optXTrace]
	var traced []string
	if xtrace {
		traced = append(traced, d.variant)
	}
	for _, as := range cm.Args {
		if as.Name == nil {
			// Convert "declare $x" into "declare value".
			fields := r.fields(as.Value)
			if r.stop(ctx) {
				return false
			}
			if xtrace {
				traced = append(traced, fields...)
			}
			for _, field := range fields {
				if !d.flag(field) && !r.addDecl(ctx, d, fieldAssign(field)) {
					return false
				}
			}
			continue
		}
		switch {
		case as.Array != nil:
			if xtrace {
				r.trace(nodeSource(as))
				traced = append(traced, as.Name.Value)
			}
		case as.Naked:
			name := as.Name
			if as.Index != nil {
				name = &syntax.Lit{Value: nodeSource(as)}
				as = &syntax.Assign{Naked: true, Name: name}
			}
			if xtrace {
				traced = append(traced, name.Value)
			}
			if d.flag(name.Value) {
				continue
			}
		case as.Value == nil:
			if xtrace {
				traced = append(traced, assignTarget(as))
			}
		case xtrace || !constWord(as.Value):
			val := r.assignWord(as.Value)
			if r.stop(ctx) {
				return false
			}
			expanded := *as
			expanded.Value = expandedWord(val)
			as = &expanded
			if xtrace {
				traced = append(traced, assignTarget(as)+val)
			}
		}
		if !r.addDecl(ctx, d, as) {
			return false
		}
	}
	if xtrace {
		r.trace(traceFields(traced))
		if d.variant == "export" || d.variant == "readonly" {
			for _, as := range d.named {
				if !as.Naked {
					r.traceAssign(as) // Bash prints these twice
				}
			}
		}
	}
	return true
}

// addDecl adds a name to declare, whose value is expanded.
func (r *Runner) addDecl(ctx context.Context, d *declaration, as *syntax.Assign) bool {
	if !d.sawName {
		d.flagsDone, d.sawName = true, true
		if d.flags.global && d.scope == declLocal && d.variant != "local" {
			d.scope = declGlobal
		}
	}
	if as.Array != nil && !d.flags.funcs {
		if d.badFlag == "" && !d.noFunc {
			r.declareNamed(d, as)
		}
		return !r.stop(ctx)
	}
	d.named = append(d.named, as)
	return true
}

// declare does what is left of a declaration once it is expanded.
func (r *Runner) declare(ctx context.Context, d *declaration) {
	switch {
	case d.noFunc:
		r.errf("local: can only be used in a function\n")
		r.exit.code = 1
	case d.badFlag != "":
		r.errf("%s: %s: invalid option\n", d.variant, d.badFlag)
		r.usage(d.variant)
		r.exit.code = 2
	case !d.sawName:
		r.listDecls(d.variant, &d.flags, d.flags.on != d.given)
	default:
		for _, as := range d.named {
			if r.stop(ctx) {
				return
			}
			r.declareNamed(d, as)
		}
	}
}

// constWord reports whether a word expands to its own text.
func constWord(word *syntax.Word) bool { return constParts(word.Parts) }

func constParts(parts []syntax.WordPart) bool {
	for _, part := range parts {
		switch part := part.(type) {
		case *syntax.SglQuoted:
		case *syntax.DblQuoted:
			if !constParts(part.Parts) {
				return false
			}
		case *syntax.Lit:
			if strings.ContainsAny(part.Value, "~\\") {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// declareNamed runs a declaration builtin for one name.
func (r *Runner) declareNamed(d *declaration, as *syntax.Assign) {
	switch {
	case d.variant == "local" && as.Naked && as.Name.Value == "-":
		// Its function's changes to set options are local too.
		if r.localOpts == nil || r.localOpts.frame != r.frame {
			r.localOpts = &localOpts{frame: r.frame, opts: r.opts, outer: r.localOpts}
		}
	case d.flags.funcs:
		r.declareFunc(d.variant, as, &d.flags)
	default:
		if err := r.declareVar(d, as); err != nil {
			r.exit.code = 1
		}
	}
}

// localOpts are the set options to restore once a function which ran
// "local -" returns.
type localOpts struct {
	frame uint64
	opts  runnerOpts
	outer *localOpts
}

// declareFunc prints a function or changes its attributes.
func (r *Runner) declareFunc(variant string, as *syntax.Assign, flags *declFlags) {
	name := as.Name.Value
	body := r.Funcs[name]
	switch {
	case !as.Naked:
		r.errf("%s: cannot use `-f' to make functions\n", variant)
		r.exit.code = 1
	case body == nil:
		// Bash only reports a missing function when changing it.
		if variant == "export" || variant == "readonly" {
			r.errf("%s: %s: not a function\n", variant, name)
		} else if flags.print {
			r.errf("%s: %s: not found\n", variant, name)
		}
		r.exit.code = 1
	case flags.on != 0 || flags.off != 0:
		attrs := r.funcAttrs[name]
		if attrs.readonly && flags.off.has('r') {
			r.errf("%s: %s: readonly function\n", variant, name)
			r.exit.code = 1
			return
		}
		attrs.exported = flags.apply(attrs.exported, 'x')
		attrs.traced = flags.apply(attrs.traced, 't')
		attrs.readonly = attrs.readonly || flags.has('r')
		r.setFuncAttrs(name, attrs)
	case flags.funcNames && flags.print:
		r.outBytes(r.funcAttrs[name].appendDeclare(nil, name))
	case flags.funcNames && r.shopt("extdebug"):
		file, _ := r.defFiles.Load(body)
		if file == nil || file == "" {
			file = "main"
		}
		r.outf("%s %d %s\n", name, body.Pos().Line(), file)
	case flags.funcNames:
		r.out(name + "\n")
	default:
		r.outBytes(r.appendFunc(nil, name, body))
	}
}

// declareVar declares or prints a variable. It reports any error itself.
func (r *Runner) declareVar(d *declaration, as *syntax.Assign) error {
	variant, flags, scope := d.variant, &d.flags, d.scope
	valType := flags.valType()
	name := as.Name.Value
	if base, sub, ok := cutElemSubscript(name); ok && !(as.Naked && (variant == "export" || variant == "readonly")) {
		// A field like a[1]=x, rather than what the parser took for one.
		if flags.print && as.Naked {
			return r.failVar("%s: %s: not found", variant, name)
		}
		if as.Naked {
			// Like Bash, only declares the array.
			as = &syntax.Assign{Name: &syntax.Lit{Value: base}, Naked: true}
			if valType == "" && r.lookupVar(base).Kind != expand.Associative {
				valType = "-a"
			}
		} else {
			var err error
			if as, err = r.elemAssign(base, sub, as, valType == "-A"); err != nil {
				return err
			}
		}
		name = base
	}
	if !syntax.ValidName(name) {
		arg := name
		if !as.Naked {
			arg += "=" + r.literal(as.Value)
		}
		r.invalidIdent(variant, arg)
		return errInvalidName
	}
	vr, inTemp := d.temp.held(name)
	if !inTemp {
		vr = r.lookupVar(name)
	}
	if flags.print && variant != "export" && variant != "readonly" {
		if !vr.Declared() || variant == "local" && !r.writeEnv.localInFunc(name) {
			return r.failVar("%s: %s: not found", variant, name)
		}
		r.outBytes(appendDeclare(nil, name, vr))
		return nil
	}
	unref := flags.off.has('n')
	if inTemp {
		// Like Bash, a temporary variable is discarded with its
		// environment, unless it is exported, made read-only, or
		// declared as a local variable which starts from its value.
		if flags.on&^attrs("aAn") == 0 && flags.off == 0 && scope != declLocal {
			return nil
		}
	} else if as.Naked && valType != "-n" && !unref && (scope != declLocal || r.writeEnv.localInFunc(name)) {
		// Attributes apply to the variable a nameref refers to.
		name, vr = r.resolveName(name)
	}
	if unref && vr.Kind == expand.NameRef {
		vr.Kind = expand.String
	}
	// Like Bash, a new local variable starts without a value,
	// inheriting only the export attribute.
	newLocal := scope == declLocal && !inTemp && !r.writeEnv.localInFunc(name)
	hides := newLocal && vr.Local // a variable of a caller, even a read-only one
	switch {
	case !vr.ReadOnly || hides:
	case as.Array != nil && !newLocal:
		// Like in Bash, an array is assigned as if by a command of its own,
		// which abandons the current ones if it fails.
		r.exit.discard()
		return r.failVar("%s: readonly variable", name)
	case newLocal, (flags.on|flags.off)&^attrs("rtx") != 0, flags.off.has('r'):
		return r.failVar("%s: %s: readonly variable", variant, name)
	}
	if newLocal && (as.Naked || as.Append) && valType == "" && r.writeEnv.fromPrefix(name) {
		// After "x=1 f", the local x of f starts with that value, though
		// with none of the attributes which it got since.
		newLocal = false
		vr.ReadOnly, vr.Integer, vr.Lower, vr.Upper = false, false, false, false
	}
	if newLocal && !flags.inherit && !r.shopt("localvar_inherit") {
		vr = expand.Variable{Exported: vr.Exported}
	}
	switch {
	case vr.Kind == expand.Indexed && flags.off.has('a'),
		vr.Kind == expand.Associative && flags.off.has('A'):
		return r.failVar("%s: %s: cannot destroy array variables in this way", variant, name)
	}
	if as.Naked {
		switch {
		case valType == "-n":
			// A nameref to what the value names, or without a target
			// yet; assigning to it sets the target.
			if vr.Kind != expand.String && vr.Kind != expand.NameRef || !vr.IsSet() {
				vr.Str = ""
			}
			vr.Kind = expand.NameRef
		case valType == "-a" || valType == "-A":
			var err error
			if vr, err = r.convertKind(name, vr, valType); err != nil {
				return err
			}
		case !vr.Declared():
			if variant == "export" && flags.off.has('x') {
				return nil // export -n doesn't declare any
			}
			// Like Bash, declare a string variable without a value.
			vr.Kind = expand.String
		case newLocal, inTemp, unref:
			// Keep the temporary or inherited value.
		default:
			vr.Kind = expand.KeepValue
		}
	} else {
		as = r.compoundField(as, vr, valType)
		var err error
		if name, vr, err = r.assignVal(name, vr, as, valType); err != nil {
			return err
		}
	}
	if vr.Kind == expand.NameRef && vr.Str != "" {
		if err := r.checkNameRefTarget(variant, name, vr.Str, false); err != nil {
			return err
		}
	}
	vr.Exported = flags.apply(vr.Exported, 'x')
	vr.ReadOnly = vr.ReadOnly || flags.has('r')
	vr.Integer = flags.apply(vr.Integer, 'i')
	switch lower, upper := flags.has('l'), flags.has('u'); {
	case lower && upper:
		vr.Lower, vr.Upper = false, false
	case lower:
		vr.Lower, vr.Upper = true, false
	case upper:
		vr.Lower, vr.Upper = false, true
	}
	vr.Lower = vr.Lower && !flags.off.has('l')
	vr.Upper = vr.Upper && !flags.off.has('u')
	if as.Naked && (vr.Kind == expand.KeepValue || vr.List != nil || vr.Map != nil) {
		// The scope being declared in may now share an array
		// with the one it was found in.
		r.writeEnv.disown()
	}
	if err := r.setVarIn(name, vr, scope); err != nil {
		if variant != "export" && variant != "readonly" {
			err = fmt.Errorf("%s: %w", variant, err)
		}
		return r.varErr(err)
	}
	return nil
}

// errInvalidName is returned for a name which was already reported.
var errInvalidName = fmt.Errorf("invalid name")

// compoundField turns an assignment whose value is a field such as
// "(a b)" into one of an array, if that is what it declares.
func (r *Runner) compoundField(as *syntax.Assign, vr expand.Variable, valType string) *syntax.Assign {
	if as.Value == nil || as.Index != nil {
		return as
	}
	if valType != "-a" && valType != "-A" && (valType != "" || vr.Kind != expand.Indexed && vr.Kind != expand.Associative) {
		return as
	}
	val := r.literal(as.Value)
	compound := *as
	compound.Value = expandedWord(val) // to not expand it again
	if len(val) < 2 || val[0] != '(' || val[len(val)-1] != ')' {
		return &compound
	}
	file, err := newParser().Parse(strings.NewReader("a="+val), "")
	if err != nil || len(file.Stmts) != 1 {
		return &compound
	}
	if cm, ok := file.Stmts[0].Cmd.(*syntax.CallExpr); ok && len(cm.Args) == 0 && len(cm.Assigns) == 1 && cm.Assigns[0].Array != nil {
		compound.Value, compound.Array = nil, cm.Assigns[0].Array
	}
	return &compound
}

// listDecls lists variables or functions like the declaration builtins do
// when given no names. filtered tells whether options select any.
func (r *Runner) listDecls(variant string, flags *declFlags, filtered bool) {
	defer r.holdOutput()()
	switch variant {
	case "export", "readonly":
		filtered = true
	}
	switch {
	case flags.funcs:
		for _, name := range slices.Sorted(maps.Keys(r.Funcs)) {
			fa := r.funcAttrs[name]
			if flags.on != 0 && !(fa.exported && flags.has('x') || fa.readonly && flags.has('r') || fa.traced && flags.has('t')) {
				continue
			}
			if !flags.funcNames {
				r.outBytes(r.appendFunc(nil, name, r.Funcs[name]))
			}
			if flags.funcNames || fa != (funcAttrs{}) {
				r.outBytes(fa.appendDeclare(nil, name))
			}
		}
	case variant == "local":
		r.eachVar(func(name string, vr expand.Variable) {
			if r.writeEnv.localInFunc(name) {
				r.outBytes(appendDeclare(nil, name, vr))
			}
		})
	case !filtered && !flags.print:
		r.listVars()
	default:
		r.eachVar(func(name string, vr expand.Variable) {
			if declMatches(vr, flags.on) {
				r.outBytes(appendDeclare(nil, name, vr))
			}
		})
	}
}

// declMatches reports whether a declaration builtin with no names lists a
// variable: one with an array type if that is among the attributes, and with
// any of the others.
func declMatches(vr expand.Variable, on attrSet) bool {
	if on.has('a') && vr.Kind != expand.Indexed || on.has('A') && vr.Kind != expand.Associative {
		return false
	}
	others := on &^ attrs("aA")
	return others == 0 || others&attrs(vr.Flags()) != 0
}
