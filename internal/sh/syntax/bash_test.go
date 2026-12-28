// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package syntax

import (
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/bn4t/bsh/internal/sh/internal/qt"
)

// Programs which Bash 5.3 accepts, or the error for those which it rejects.
// Unlike in [fileTests], the parser is set up like for running scripts.
var bashTests = []struct{ in, err string }{
	// Function bodies.
	{"f() { a; } && b", ""},
	{"f() { a; } | b", ""},
	{"f() (a) >f || b; function g { a; } & b", ""},
	{"function i (echo 4)", ""},
	{"declare() { :; }; let () { :; }; export( ){ :; }", ""},
	{"f() echo hi", "1:5: a function body must be a compound command"},
	{"a() b() { :; }", "1:5: a function body must be a compound command"},
	{"() # c\n{ :; }", "1:1: anonymous functions are a zsh feature; tried parsing as bash"},
	{"()\n{ :; }", "1:1: anonymous functions are a zsh feature; tried parsing as bash"},

	// Negated and timed commands.
	{"! ! a; ! ! ! a; !; ! ; if ! ; then a; fi", ""},
	{"time ! a; time time a; time -p -- a; time; time -p", ""},
	{"! & a", "1:1: `!` cannot form a statement alone"},

	// Reserved words.
	{">f time a; >f export b=1 >g c=2; 2>f declare x", ""},
	{">f { a; }", "1:9: `}` can only be used to close a block"},
	{">f if a; then b; fi", "1:10: `then` can only be used in an `if`"},

	// Array elements.
	{"a=([0-9]*); a=(a [b] c); a=([1] =a); a=([1]= x); a=([0]+=a); a=($=x)", ""},
	{"a=([i])", ""},

	// Expansions.
	{`"${x:-'a}'}" "${x:-'"'}" "${x:-'"a"'}" "${x-a'b"c'}"`, ""},
	{"${x////-} ${x///} ${x//} ${x/}", ""},
	{`${x y} ${} "${1a}" ${x*} ${x "}" y} ${%x} ${x:} ${x!} ${x { a} ${x ${y}}`, ""},
	{"${x y", "1:1: reached EOF without matching `${` with `}`"},

	// Nested subscripts, which used to take exponential time.
	{strings.Repeat("${a[", 60) + "1" + strings.Repeat("]}", 60), ""},
	{strings.Repeat("a[", 60) + "1" + strings.Repeat("]", 60) + "=1", ""},

	// Here-documents.
	{"cat <<A\n${x}A\n`b`A\n$((1))A\n$(c)A\nA", ""},
	{"x=$(cat <<A\na\nA); y=$(cat <<-A\n\ta\n\tA)", ""},
	{"cat <<$x <<\"$y\"\n$x\n$y", ""},

	// Escaped newlines within operators.
	{"a &\\\n& b |\\\n| c >\\\n> d <\\\n<\\\n< e <\\\n<A\nA", ""},
	{"echo $\\\n{x} $\\\n(y) $\\\n((1)) $\\\nz", ""},
	{"case a in a) b;\\\n; esac; [[ a =\\\n= b &\\\n& c ]]", ""},

	// Patterns.
	{`case x in @('w)'|"z)"|\)|(b))) a;; esac`, ""},
	{"case x in function|@(a|b)) a;; esac; a function @(a|b); a=(function !(a))", ""},

	// Text which is not valid UTF-8.
	{"echo \xe9 \"\xff\" \xff\xfe\xfe1 '\xc3' $x\xe9 # \xe9\ncat <<A\n\xe9\nA", ""},
	{"\xe9=1", ""},
}

func newBashParser(options ...ParserOption) *Parser {
	return NewParser(append([]ParserOption{ArithmTexts(true)}, options...)...)
}

func TestParseBash(t *testing.T) {
	t.Parallel()
	p, printer := newBashParser(KeepComments(true)), NewPrinter()
	print := func(in string) (string, error) {
		f, err := p.Parse(strings.NewReader(in), "")
		if err != nil {
			return "", err
		}
		var sb strings.Builder
		printer.Print(&sb, f)
		return sb.String(), nil
	}
	for _, test := range bashTests {
		out, err := print(test.in)
		if got := errText(err); got != test.err {
			t.Errorf("wrong error for %q:\nwant: %q\ngot:  %q", test.in, test.err, got)
		}
		if err != nil {
			continue
		}
		if again, err := print(out); err != nil || again != out {
			t.Errorf("%q does not print the same twice: %v\nonce:  %q\ntwice: %q", test.in, err, out, again)
		}
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// TestParseChunks checks that it doesn't matter how the input is split up when
// it's read, as the parser looks ahead and keeps parts of its buffer.
func TestParseChunks(t *testing.T) {
	t.Parallel()
	inputs := []string{
		strings.Repeat("a", 3*maxBufSize+10) + " 'b" + strings.Repeat("c\n", maxBufSize) + "'\n",
		"cat <<A\n" + strings.Repeat("some $x text\n", 1000) + "A\n",
		"a=(" + strings.Repeat("[a b]=c [d]+=\"e\"\n", 500) + ")",
		"`" + strings.Repeat("echo \\\\\\$x \\\\\n", 500) + "`",
	}
	for _, test := range bashTests {
		inputs = append(inputs, test.in)
	}
	for _, test := range fileTests {
		inputs = append(inputs, test.inputs...)
	}
	for _, test := range errorCases {
		inputs = append(inputs, test.in)
	}
	readers := map[string]func(io.Reader) io.Reader{
		"one byte":  iotest.OneByteReader,
		"half":      iotest.HalfReader,
		"data, err": iotest.DataErrReader,
	}
	p := newBashParser(KeepComments(true))
	for _, in := range inputs {
		want, wantErr := p.Parse(strings.NewReader(in), "")
		for name, reader := range readers {
			got, err := p.Parse(reader(strings.NewReader(in)), "")
			if errText(err) != errText(wantErr) {
				t.Errorf("wrong error for %.80q with reader %q:\nwant: %v\ngot:  %v", in, name, wantErr, err)
			} else if wantErr == nil {
				qt.Check(t, qt.DeepEquals(got, want), qt.Commentf("%.80q with reader %q", in, name))
			}
		}
	}
}

func TestParseLines(t *testing.T) {
	t.Parallel()
	in := "a; b\n\nif c\nthen d; fi; e\n# f\ncat <<A <<B; g\n1\nA\n2\nB\nh; )\ni\n"
	// The parser must not read past a line before that line is used.
	pr, pw := io.Pipe()
	defer pr.Close()
	lines := strings.SplitAfter(in, "\n")
	written := 0
	write := func(n int) {
		text := strings.Join(lines[written:written+n], "")
		written += n
		go io.WriteString(pw, text)
	}
	var got []string
	write(1)
	printer := NewPrinter(SingleLine(true))
	for stmts, err := range newBashParser().Lines(iotest.OneByteReader(pr), "name") {
		if err != nil {
			got = append(got, err.Error())
			continue
		}
		var sb strings.Builder
		for _, s := range stmts {
			fmt.Fprintf(&sb, "%d:", s.Pos().Line())
			printer.Print(&sb, s)
			sb.WriteString(" ")
		}
		got = append(got, sb.String())
		if next := []int{3, 6, 1}; len(got) <= len(next) {
			write(next[len(got)-1])
		}
	}
	want := []string{
		"1:a 1:b ",
		"3:if c; then d; fi 4:e ",
		"6:cat <<A <<B\n1\nA\n2\nB 6:g ",
		"name:11:4: `)` can only be used to close a subshell",
	}
	if !slices.Equal(got, want) {
		t.Errorf("wrong lines:\nwant: %q\ngot:  %q", want, got)
	}
}

func TestOpenHeredoc(t *testing.T) {
	t.Parallel()
	p := newBashParser()
	for in, want := range map[string]bool{
		"cat <<A":                  true,
		"cat <<A\nb":               true,
		"cat <<A\nb\nA":            false,
		"cat <<A <<B\nA":           true,
		"cat <<A; echo \"<<B\"\nA": false,
		"echo '<<A'":               false,
		"echo $((1 << 2))":         false,
		"x=$(cat <<A\nb\nA\n)":     false,
	} {
		if _, err := p.Parse(strings.NewReader(in), ""); err != nil {
			t.Errorf("%q: %v", in, err)
		}
		if got := p.OpenHeredoc(); got != want {
			t.Errorf("OpenHeredoc after %q is %v", in, got)
		}
	}
}

func TestParseAliases(t *testing.T) {
	t.Parallel()
	aliases := map[string]string{
		"e": "echo", "b": "echo ", "two": "echo 1; echo", "while": "echo", "loop": "for i in 1 2;",
		"self": "self x", "ping": "pong", "pong": "ping 1", "c": "#", "q": "echo 'a b", "or": "a ||",
		"empty": "", "lines": "a\nd\n",
	}
	p := newBashParser(Aliases(func(name string) (string, bool) {
		text, ok := aliases[name]
		return text, ok
	}))
	printer := NewPrinter(SingleLine(true))
	for _, test := range []struct{ in, want string }{
		{"e x; e", "echo x; echo"},
		{`\e; "e"; e""; $e; x e; ./e`, `\e; "e"; e""; $e; x e; ./e`},
		{"x=1 e; >f e; ! e; (e); $(e); `e`", "x=1 echo; >f echo; ! echo; (echo); $(e); $(echo)"},
		{"b e e; b b e", "echo echo e; echo echo echo"},
		{"two 2", "echo 1; echo 2"},
		{"loop do e; done", "for i in 1 2; do echo; done"},
		{"self; ping", "self x; ping 1"},
		{"c foo\ne", "echo"},
		{"q c'", "echo 'a b c'"},
		{"or b", "a || echo"},
		{"empty e; empty", "echo"},
		{"lines c", "a; d"},
		{"case e in e) e;; esac", "case e in e) echo ;; esac"},
		{"while a", "echo a"},
	} {
		f, err := p.Parse(strings.NewReader(test.in), "")
		if err != nil {
			t.Errorf("%q: %v", test.in, err)
			continue
		}
		var sb strings.Builder
		printer.Print(&sb, f)
		if got := strings.TrimSpace(sb.String()); got != test.want {
			t.Errorf("wrong expansion of %q:\nwant: %q\ngot:  %q", test.in, test.want, got)
		}
	}

	// Lines within an alias don't count.
	_, err := p.Parse(strings.NewReader("lines\ne )"), "")
	qt.Assert(t, qt.ErrorMatches(err, "2:.*"))
}

// TestSlab checks that what a slab hands out stays separate.
func TestSlab(t *testing.T) {
	t.Parallel()
	var s slab[int]
	var ptrs []*int
	var slices [][]int
	for i := range 500 {
		p := s.new()
		if *p != 0 {
			t.Fatalf("value %d is not zero", i)
		}
		*p = i
		ptrs = append(ptrs, p)
		vals := make([]int, i%40)
		for j := range vals {
			vals[j] = 1000*i + j
		}
		sl := s.slice(vals...)
		if len(sl) != len(vals) || len(sl) == 0 && sl != nil {
			t.Fatalf("slice %d has length %d", i, len(sl))
		}
		slices = append(slices, sl)
		_ = append(sl, -1) // must not write into the array
	}
	for i := range ptrs {
		if *ptrs[i] != i {
			t.Errorf("value %d changed to %d", i, *ptrs[i])
		}
		for j, v := range slices[i] {
			if v != 1000*i+j {
				t.Errorf("slice %d changed at %d to %d", i, j, v)
			}
		}
	}
}

// TestPlainBytes checks the table against the bytes which end a literal.
func TestPlainBytes(t *testing.T) {
	t.Parallel()
	p := newBashParser()
	for b := range 256 {
		c := string([]byte{byte(b)})
		for _, in := range []string{"echo ab%scd ef", "echo \"ab%scd\" ef", "cat <<A\nab%scd\nA", "echo 'ab%scd' ef", "# ab%scd\ne"} {
			in = strings.Replace(in, "%s", c, 1)
			// A reader which returns one byte at a time leaves nothing to skip.
			want, wantErr := p.Parse(iotest.OneByteReader(strings.NewReader(in)), "")
			got, err := p.Parse(strings.NewReader(in), "")
			if errText(err) != errText(wantErr) {
				t.Errorf("wrong error for %q:\nwant: %v\ngot:  %v", in, wantErr, err)
			} else if err == nil {
				qt.Check(t, qt.DeepEquals(got, want), qt.Commentf("%q", in))
			}
		}
	}
}

// FuzzParseBash checks that a program parses the same however it is read, and
// that it can be printed, with the parser set up like for running scripts.
func FuzzParseBash(f *testing.F) {
	for _, test := range bashTests {
		f.Add(test.in)
	}
	aliases := map[string]string{"a": "b ", "b": "c; d |", "f": "if x; then\n", "h": "cat <<A\n", "q": "echo '"}
	f.Fuzz(func(t *testing.T, src string) {
		p := newBashParser(KeepComments(true), Aliases(func(name string) (string, bool) {
			text, ok := aliases[name]
			return text, ok
		}))
		want, wantErr := p.Parse(strings.NewReader(src), "")
		got, err := p.Parse(iotest.OneByteReader(strings.NewReader(src)), "")
		if errText(err) != errText(wantErr) {
			t.Fatalf("wrong error for %q when read by bytes:\nwant: %v\ngot:  %v", src, wantErr, err)
		}
		if err == nil && !reflect.DeepEqual(got, want) {
			t.Fatalf("wrong program for %q when read by bytes", src)
		}
		var stmts []*Stmt
		for line, err := range p.Lines(strings.NewReader(src), "") {
			if errText(err) != errText(wantErr) && err != nil {
				t.Fatalf("wrong error for %q when read by lines:\nwant: %v\ngot:  %v", src, wantErr, err)
			}
			stmts = append(stmts, line...)
		}
		if wantErr != nil {
			return
		}
		if len(stmts) != len(want.Stmts) || len(stmts) > 0 && !reflect.DeepEqual(stmts, want.Stmts) {
			t.Fatalf("wrong statements for %q when read by lines", src)
		}
		if err := NewPrinter().Print(io.Discard, want); err != nil {
			t.Fatalf("can't print %q: %v", src, err)
		}
	})
}
