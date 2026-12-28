// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package expand

import (
	"errors"
	"io/fs"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/bn4t/bsh/internal/sh/internal"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

type mapEnviron map[string]Variable

func (m mapEnviron) Get(name string) Variable { return m[name] }

func (m mapEnviron) Each(fn func(name string, vr Variable) bool) {
	for name, vr := range m {
		if !fn(name, vr) {
			return
		}
	}
}

func parseArg(t *testing.T, src string) *syntax.Word {
	t.Helper()
	file, err := syntax.NewParser().Parse(strings.NewReader("x "+src), "")
	if err != nil {
		t.Fatal(err)
	}
	return file.Stmts[0].Cmd.(*syntax.CallExpr).Args[1]
}

// TestFieldsShortcuts checks that the short-cuts for simple words and lists
// have the same results as expanding a word's parts.
func TestFieldsShortcuts(t *testing.T) {
	t.Parallel()
	var words []*syntax.Word
	for _, src := range []string{
		`$x`, `"$x"`, `$x$y`, `a$x"b"`, `$x""`, `"$x$y"`, `$*`, `$@`, `"$*"`, `"$@"`, `${a[@]}`, `"${a[@]}"`,
		`"${a[*]}"`, `${a[*]}`, `"${a[@]/x/$y}"`, `"${a[@]#?}"`, `"${a[@]:1:2}"`, `"${a[*]:1}"`, `"${!a[@]}"`,
		`"${a[@]@Q}"`, `"${x[@]}"`, `${x[@]}`, `"${u[@]}"`, `"${u[*]}"`, `"${u[@]/x/y}"`, `$u`, `"$u"`, `{a,b}$x`, `{a,,b}`, `x{1..3}{a,b}`,
	} {
		words = append(words, parseArg(t, src))
	}
	rng := rand.New(rand.NewPCG(1, 2))
	value := func() string {
		var sb strings.Builder
		for range rng.IntN(8) {
			sb.WriteString([]string{" ", "\t", "\n", ":", ":", "x", "y", "é", "\xff", "*", "(", "[x]", "1"}[rng.IntN(13)])
		}
		if rng.IntN(20) == 0 {
			return strings.Repeat(sb.String(), 100)
		}
		return sb.String()
	}
	for range 4000 {
		list := make([]string, rng.IntN(4))
		for i := range list {
			list[i] = value()
		}
		params := Variable{Set: true, Kind: Indexed, List: list}
		env := mapEnviron{
			"x": {Set: true, Kind: String, Str: value()},
			"y": {Set: true, Kind: String, Str: value()},
			"a": params, "@": params, "*": params,
		}
		if ifs := []string{"", ":", " :", ": ", "xé", "\n", "unset"}[rng.IntN(7)]; ifs != "unset" {
			env["IFS"] = Variable{Set: true, Kind: String, Str: ifs}
		}
		cfg := &Config{Env: env, ExtGlob: rng.IntN(2) == 0, PatsubReplacement: true}
		word := words[rng.IntN(len(words))]
		got, err := Fields(cfg, word)
		if err != nil {
			t.Fatal(err)
		}
		var want []string
		e := newExpander(cfg)
		e.fieldsSeq([]*syntax.Word{word}, func(field string, err error) bool {
			if err != nil {
				t.Fatal(err)
			}
			want = append(want, field)
			return true
		})
		size, fields := e.size, e.fields
		e.release()
		if !slices.Equal(got, want) {
			var src strings.Builder
			syntax.NewPrinter().Print(&src, word)
			t.Fatalf("%s with %q:\ngot:  %q\nwant: %q", &src, env, got, want)
		}
		if total := len(strings.Join(want, "")); size != total || fields < len(want) {
			t.Fatalf("counted %d fields of %d bytes for %q", fields, size, want)
		}
	}
}

func TestFieldsLimits(t *testing.T) {
	t.Parallel()
	list := slices.Repeat([]string{"x"}, internal.MaxExpandFields+1)
	env := mapEnviron{
		"a": {Set: true, Kind: Indexed, List: list},
		"x": {Set: true, Kind: String, Str: strings.Repeat("x ", len(list))},
		"y": {Set: true, Kind: String, Str: strings.Repeat(":", len(list))},
	}
	for _, src := range []string{`"${a[@]}"`, `${a[@]}`, `$x`, `"${a[@]/x/y}"`, `$y`} {
		cfg := &Config{Env: env}
		if src == "$y" {
			env["IFS"] = Variable{Set: true, Kind: String, Str: ":"}
		}
		if _, err := Fields(cfg, parseArg(t, src)); !errors.Is(err, errTooManyFields) {
			t.Errorf("%s: got error %v", src, err)
		}
	}
}

func TestConvertCase(t *testing.T) { // not parallel, as it counts allocations
	for _, test := range []struct {
		op        syntax.ParExpOperator
		pat, str  string
		want      string
		unchanged bool
	}{
		{op: syntax.UpperAll, str: "abC é ß", want: "ABC É ß"},
		{op: syntax.UpperAll, str: "a\xffb\xc3", want: "A\xffB\xc3"},
		{op: syntax.LowerAll, str: "ABÉ\xff", want: "abé\xff"},
		{op: syntax.UpperFirst, str: "éa", want: "Éa"},
		{op: syntax.UpperFirst, str: "1a", want: "1a", unchanged: true},
		{op: syntax.LowerFirst, str: "AB", want: "aB"},
		{op: syntax.UpperAll, str: "ABC", want: "ABC", unchanged: true},
		{op: syntax.UpperAll, str: "", want: "", unchanged: true},
		{op: syntax.UpperAll, pat: "[a-b]", str: "abcab", want: "ABcAB"},
		{op: syntax.UpperFirst, pat: "b", str: "ab", want: "ab", unchanged: true},
	} {
		cfg := &Config{}
		e := newExpander(cfg)
		got, err := e.caseConvElems(test.op, test.pat, []string{test.str})
		if err != nil || got[0] != test.want {
			t.Errorf("%q with %s%s: got %q, %v, want %q", test.str, test.op, test.pat, got, err, test.want)
		}
		if allocs := testing.AllocsPerRun(10, func() { convertCase(test.op, test.str, nil) }); test.unchanged && test.pat == "" && allocs > 0 {
			t.Errorf("%q with %s: got %v allocations", test.str, test.op, allocs)
		}
		e.release()
	}
}

func TestShellQuote(t *testing.T) {
	t.Parallel()
	for str, want := range map[string]string{
		"": "''", "abc": "abc", "a b": `a\ b`, "~x": `\~x`, "x~": "x~", "#a": `\#a`, "a#": "a#", "é'": `é\'`,
		"a\tb": `$'a\tb'`, "a\x1b'\x01\xff": `$'a\E\'\001\377'`, "a,b=^{}": `a\,b=\^\{\}`,
	} {
		if got := ShellQuote(str); got != want {
			t.Errorf("%q: got %s, want %s", str, got, want)
		}
	}
}

// TestGlobCalls checks that globbing doesn't do more with the file system
// than it has to.
func TestGlobCalls(t *testing.T) {
	t.Parallel()
	fsys := fstest.MapFS{"a/x.c": {}, "a/y.h": {}, "b/x.c": {}, "b/d/e/x.c": {}, "f": {}, ".h/x.c": {}}
	for _, test := range []struct {
		pat   string
		want  string
		calls string
	}{
		{"*", "a b f", "read /"},
		{"*/", "a/ b/", "read /"},
		{"a/*.c", "a/x.c", "read /a"},
		{"*/x.c", "a/x.c b/x.c", "read /, stat /a/x.c, stat /b/x.c"},
		{"*/d/*/x.c", "b/d/e/x.c", "read /, read /a/d, read /b/d, stat /b/d/e/x.c"},
		{"nope/*", "", "read /nope"},
		{"**/*.c", "a/x.c b/d/e/x.c b/x.c", "read /, read /b, read /b/d, read /b/d/e, read /a"},
		{"b/**/", "b/ b/d/ b/d/e/", "stat /b, read /b, read /b/d, read /b/d/e"},
	} {
		var calls []string
		name := func(op, path string) string {
			calls = append(calls, op+" "+path)
			if path == "/" {
				return "."
			}
			return strings.TrimPrefix(path, "/")
		}
		cfg := &Config{
			GlobStar: true,
			ReadDir2: func(path string) ([]fs.DirEntry, error) { return fs.ReadDir(fsys, name("read", path)) },
			Stat:     func(path string, _ bool) (fs.FileInfo, error) { return fs.Stat(fsys, name("stat", path)) },
		}
		got, err := newExpander(cfg).glob("/", test.pat)
		if err != nil || strings.Join(got, " ") != test.want {
			t.Errorf("%s: got %q, %v, want %q", test.pat, got, err, test.want)
		}
		if got := strings.Join(calls, ", "); got != test.calls {
			t.Errorf("%s: got calls %s, want %s", test.pat, got, test.calls)
		}
	}
}
