// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp_test

import (
	"context"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"

	"github.com/bn4t/bsh/internal/sh/interp"
)

// Scripts with the output of Bash 5.3 and its status, without the errors.
var scriptTests = []struct{ in, want string }{
	// Function bodies are a single command, which the list or pipeline goes on after.
	{"f() { echo a; } && f", "a\n"},
	{"f() { echo a; } | cat; declare -F f; echo $?", "1\n"},
	{"function f { echo a; } && f && echo b", "a\nb\n"},
	{"f() ( echo a ) && f; g() if true; then echo g; fi && g", "a\ng\n"},
	{"f() echo hi", "exit status 2"},
	{"function i (echo 4); i", "4\n"},
	{"declare () { echo D; }; echo ok", "ok\n"},
	{"let() { echo l; }; echo ok", "ok\n"},

	// Exclamation marks and time.
	{"! ! true; echo $?; ! ! ! true; echo $?; ! ! false; echo $?", "0\n1\n1\n"},
	{"! ; echo $?; if ! ; then echo a; else echo b; fi", "1\nb\n"},
	{"{ time ! true; } 2>/dev/null; echo $?; { time ! false; } 2>/dev/null; echo $?", "1\n0\n"},
	{"{ time time true; } 2>&1 | grep -c real; { time -p -- echo hi; time -- echo ho; } 2>/dev/null", "1\nhi\nho\n"},

	// Array elements starting with a bracket.
	{"touch 1 2 a; x=([0-9]*); echo ${x[@]}; y=([a-z] [12]); echo ${y[@]}", "1 2\na 1 2\n"},
	{`x=(a [b] c); echo "${x[@]}"; x+=([z]); echo "${x[@]}"; x=([abc]d x[1] [e]); echo "${x[@]}"`, "a [b] c\na [b] c [z]\n[abc]d x[1] [e]\n"},
	{`x=([1]= [2]=a [3]= b); echo "${#x[@]} ${x[4]}"; x=([0]+=a [0]+=b); echo "${x[0]}"; x+=([0]+=c); echo "${x[0]}"`, "4 b\nab\nabc\n"},
	{`declare -A x=([k]=a); x+=([k]+="c d"); echo "${x[k]}"`, "ac d\n"},
	{`x=([1] =a); echo "${x[@]}"; x=($=y); echo "${x[@]}"`, "[1] =a\n$=y\n"},

	// Operands of expansions within double quotes.
	{`y='a b'; echo "${x:-'$y'}" "${x-'a"b"c'}" "${x:-'}'}" "${x-'a'b'c'}" "${x:-\'a}" "${x:-'\'}"`, "'a b' 'abc' '}' 'a'b'c' \\'a '\\'\n"},
	{`y='a b'; echo "${y+'q'}" "${y:+'q r'}" "${x:-"${x:-'a'}"}" "${x:-${x:-'a}'}}"`, "'q' 'q r' 'a' 'a}'\n"},
	{`echo "${x='q r'}"; echo "$x"`, "'q r'\n'q r'\n"},
	{`echo "${x:-{a\}b}" "${x:-a\}}" "${x:-'"'}" "${x:-'"q"'}"`, "{a}b a} '' 'q'\n"},
	{`for i in 1 2 3 4 5 6 7 8 9; do y="${x:-'a $i'}" z="${x-a\}b}" w="${i:+'q'}"; done; echo "$y" "$z" "$w"`, "'a 9' a}b 'q'\n"},
	{`f() { local y="${1:-'d'}" z="${1:-{x\}}"; echo "$y" "$z"; }; f; f; f; f; f; f`, "'d' {x}\n'd' {x}\n'd' {x}\n'd' {x}\n'd' {x}\n'd' {x}\n"},
	{"cat <<A\n${x:-'a b'} ${x:-\"a b\"} ${HOME:+'x'} ${x:-a\\}b} \"${x:-'q'}\"\nA", "'a b' a b 'x' a}b \"'q'\"\n"},
	{`x=a/b/c; echo ${x////} ${x//\//} "${x////_}" ${x///b/_} ${x//} ${x/}`, "abc abc a_b_c a_/c a/b/c a/b/c\n"},

	// Bad substitutions only fail once they're expanded.
	{`if false; then echo ${x y} ${} "${1a}" ${x*} ${#x:-1} ${@[1]} ${x[1][2]} ${%x} ${"x"} ${#${x}} ${x:#a} ${x&} ${x:}; fi; echo ok`, "ok\n"},
	{`f() { echo "${x!}"; }; echo defined; (f) 2>/dev/null; echo $?`, "defined\n1\n"},
	{`(echo ${x "}" y}) 2>/dev/null; echo "st $?"; echo ${x y} 2>/dev/null; echo no`, "st 1\nexit status 1"},

	// Here-documents.
	{"cat <<A\n${x}A\nA\necho c", "A\nc\n"},
	{"cat <<A\n$xA\n`echo q`A\n$((1))A\nA\necho c", "\nqA\n1A\nc\n"},
	{"echo $(cat <<A\nhi\nA); echo $(cat <<-'A' ; echo x\n\tho\n\tA\n) end", "hi\nho x end\n"},
	{"cat <<$x; cat <<\"$x\"; cat <<$x\"b\"\n1\n$x\n2 $x\n$x\n3\n$xb", "1\n2 $x\n3\n"},
	{"cat <<A$; cat <<a$x; cat <<-a.$?\"b\"\n1\nA$x\nA$\n2 $x\na$x\n\t3\n\ta.$?b\necho c", "1\nA\n2 \n3\nc\n"},

	// Escaped newlines within operators.
	{"echo a &\\\n& echo b; echo c |\\\n| echo d; echo e |\\\n& cat", "a\nb\nc\ne\n"},
	{"case a in a) echo 1;\\\n; esac", "1\n"},
	{"echo a >\\\n> f; cat f; echo b >\\\n& 1; cat <\\\n<\\\n< z; cat <\\\n< A\nq\nA", "a\nb\nz\nq\n"},
	{"x=5; echo $\\\n((1+\\\n1)) $(\\\n(1+1)) $\\\n(echo x) $\\\nx $\\\n{x} \"$\\\n{x}\"", "2 2 x 5 5 5\n"},
	{"[[ a =\\\n= a &\\\n& b ]]; echo $?", "0\n"},

	// Backslashes and backquotes.
	{"echo \"a\\\\\\\nb\" 'c\\\\\\\nd' e\\\\\\\nf", "a\\b c\\\\\\\nd e\\f\n"},
	{"echo `echo \\`echo \\\\\\`echo q\\\\\\`\\``", "q\n"},
	{"echo `echo \\`echo \\\\\\`echo \\\\\\\\\\\\\\`echo deep\\\\\\\\\\\\\\`\\\\\\`\\``", "deep\n"},
	{"x=v; echo `echo \\\\$x \\\\\\\\$x \\\\\\\\\\\\$x`; echo `echo \\`echo \\\\$x \\\\\\\\$x \\\\\\\\\\\\\\$x\\``", "$x \\v \\$x\nv $x $x\n"},
	{"echo `echo 'a\\\nb' 'c\\\\\\\nd' '\\\ne'`", "ab c\\d e\n"},

	// Others.
	{"shopt -s extglob\ncase function in function|@(a|b)) echo 1;; esac; for i in function @(a|b); do echo $i; done", "1\nfunction\n@(a|b)\n"},
	{"shopt -s extglob\nif false; then case x in ?(x|\"y z\"|'w)')) echo 1;; esac; fi; [[ 'a\"' == @(b|a\\\"|c\\)) ]]; echo $?", "0\n"},
	{"shopt -s extglob\ntouch 'a b' c 'd)'\n[[ 'c)' == @(x|'c)') ]]; echo $?; case 'w)' in ?(x|\"w)\")) echo 1;; esac; v='*'; [[ a == @(\"$v\") ]]; echo $?; [[ a == @($v) ]]; echo $?; printf '<%s>' @('a b'|c) *('d)'); echo", "0\n1\n1\n0\n<a b><c><d)>\n"},
	{"export a=1 2>/dev/null b=2; echo $a $b; >f export c=3; echo $c; >f time 2>/dev/null; echo ok", "1 2\n3\nok\n"},

	// A script runs line by line, so up to a syntax error.
	{"trap 'echo bye $?' EXIT\necho a\nif then", "a\nbye 2\nexit status 2"},
	{"echo a\necho b; if; echo c", "a\nexit status 2"},
	{"eval 'echo a\necho b; )\necho c' 2>/dev/null; echo \"st $?\"", "a\nst 2\n"},
	{`printf 'echo in1\necho x; if; echo y\necho in2\n' >f; . ./f 2>/dev/null; echo "st $?"`, "in1\nst 2\n"},
	{`printf 'echo in1\nreturn 3\nif then (((\n' >f; . ./f; echo "st $?"`, "in1\nst 3\n"},
	{"echo a\nexit 3\nif then (((", "a\nexit status 3"},

	// Aliases are text which is expanded as a line is read.
	{"shopt -s expand_aliases\nalias k='FOO=1 eval' g='echo >f' t='! true' tt='time true' ex='export QQ=5' br='[[ a == a ]]'\nk 'echo $FOO'; g hi; cat f; t; echo $?; ex; echo $QQ; br && echo yes; tt 2>/dev/null", "1\nhi\n1\n5\nyes\n"},
	{"a() { echo fa; }; shopt -s expand_aliases\nalias ls='echo ls' ll='ls -l' a=b b=a echo='echo x'\nll; a; echo hi; unalias a\na; b", "x ls -l\nfa\nx hi\nfa\nfa\n"},
	{"shopt -s expand_aliases\nalias b='echo b &&' c='echo c |' foo='echo 1\necho 2' w='while read x; do echo \"<$x>\"; done' f='function ff'\nb b echo x; c cat; foo 3; echo a | w\nf { echo ff; }; ff", "b\nb\nx\nc\n1\n2 3\n<a>\nff\n"},
	{"shopt -s expand_aliases\nalias c='# comment' d='echo d # x' nl='\n' em='' s='echo   a   b' e='echo ' z='echo q'\nc foo\nd e\nnl echo 3\nem echo 4\nalias s; e z; e e z", "d\n3\n4\nalias s='echo   a   b'\necho q\necho echo q\n"},
	{"a() { echo fa; }; shopt -s expand_aliases; alias a='echo hi'\nf() { a; }; alias a='echo ho'\nf; a>f; cat f; $(a); echo $(a) `a`; if a; then a; fi; { a; }; (a); x=1 a; >f a; ! a; \"a\"; \\a", "hi\nho\nho ho\nho\nho\nho\nho\nho\nho\nfa\nfa\n"},
	{"shopt -s expand_aliases; alias a='echo $LINENO'\na\na; a\n\na\necho $LINENO", "2\n3\n3\n5\n6\n"},
	{"shopt -s expand_aliases; alias e='echo `echo b`' f='echo \"a b\" $(echo \"c)\")' h='cat <<X'\ne; f; echo `e` `f`; echo $(e) $(f)\nh\nbody\nX\necho $LINENO", "b\na b c)\nb a b c)\nb a b c)\nbody\n6\n"},
	{"shopt -s expand_aliases\nalias r='read x' put='echo >&3' test=false\nfor i in 1 2 3 4 5 6 7 8; do r <<<v$i; put $x; test 1 = 1 || put no; done 3>f; tail -n 3 f\nf() { r <<A; put $x; }\nf $1\nA\nfor i in 1 2 3 4 5 6; do f $i; done 3>f; tail -n 1 f; unalias r; f 7 3>&1", "no\nv8\nno\nf 6\nf 7\n"},
	{"shopt -s expand_aliases; alias 'a b=c' 2>/dev/null; echo $?; alias 'a/b=c' 2>/dev/null; echo $?; alias", "1\n1\n"},
}

func runLines(t *testing.T, in string) (out string, reported []error) {
	t.Helper()
	var buf concBuffer
	r, err := interp.New(interp.Dir(t.TempDir()), interp.StdIO(nil, &buf, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), runnerRunTimeout)
	defer cancel()
	err = r.RunScript(ctx, strings.NewReader(in), "s", func(err error) { reported = append(reported, err) })
	if err != nil {
		fmt.Fprint(&buf, err)
	}
	return buf.String(), reported
}

func TestRunScript(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || !canExec {
		t.Skip("the scripts use Unix programs")
	}
	for i, test := range scriptTests {
		t.Run(fmt.Sprintf("#%d", i), func(t *testing.T) {
			t.Parallel()
			if got, _ := runLines(t, test.in+"\n"); got != test.want {
				t.Errorf("wrong output in:\n%s\nwant: %q\ngot:  %q", test.in, test.want, got)
			}
		})
	}
}

func TestRunScriptReport(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ in, out, err string }{
		{"echo a\necho b\n", "a\nb\n", ""},
		{"echo a\nif; then", "a\nexit status 2", "s:2:1: `if` must be followed by a statement list"},
		{"exit 3\nif; then", "exit status 3", ""},
		{"set -n\necho a\n)\n", "exit status 2", "s:3:1: `)` can only be used to close a subshell"},
		// Lines within the text of an alias don't count.
		{"shopt -s expand_aliases; alias x='echo 1\necho 2\n'\nx\n)", "1\n2\nexit status 2", "s:5:1: `)` can only be used to close a subshell"},
	} {
		out, reported := runLines(t, test.in)
		var got string
		if len(reported) > 0 {
			got = reported[0].Error()
		}
		if out != test.out || got != test.err || len(reported) > 1 {
			t.Errorf("in %q:\nwant: %q, %q\ngot:  %q, %q", test.in, test.out, test.err, out, reported)
		}
	}
}
