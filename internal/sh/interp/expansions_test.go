// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp_test

import (
	"context"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/bn4t/bsh/internal/sh/interp"
)

// The output is that of Bash 5.3, sorting files by their bytes.
var expansionTests = []struct{ name, in, want string }{
	{"split keeps empty fields", `IFS=:; v=a::b; p $v; v=:a; p $v; v=a:; p $v; p $v""; v=::; p $v; set -- '' b ''; p $@; p $*`,
		"3:<a><><b>\n2:<><a>\n1:<a>\n2:<a><>\n2:<><>\n2:<><b>\n2:<><b>\n"},
	{"split mixes whitespace and other delimiters", `IFS=' :'; v=' a : b  c::d '; p $v; v=': :'; p $v; IFS=é; v=1é2ééc; p $v`,
		"5:<a><b><c><><d>\n2:<><>\n4:<1><2><><c>\n"},
	{"split keeps an empty quoted part", `v=; p $v""; p ""$v; p $v; v=' '; p $v""; p a$v""`,
		"1:<>\n1:<>\n0:<>\n1:<>\n2:<a><>\n"},
	{"split lists with IFS", `a=(one 'two three' '' x:y); IFS=; p ${a[@]}; p ${a[*]/x/z}; IFS=:; p ${a[@]}; p ${a[@]#o}; p ${a[*]@Q}`,
		"3:<one><two three><x:y>\n3:<one><two three><z:y>\n5:<one><two three><><x><y>\n5:<ne><two three><><x><y>\n5:<'one'><'two three'><''><'x><y'>\n"},
	{"operand quotes", `n=; y='a b'; p ${n:-"a b"}; p ${n:-'a b'}; p ${n:-a\ b}; p ${n:-a b}; p ${n:-"$y"} ${n:-$y}; p ${y:+"$y"} ${y:+$y}; p ${n:-""}; p ${n:-$'c d'}`,
		"1:<a b>\n1:<a b>\n1:<a b>\n2:<a><b>\n3:<a b><a><b>\n3:<a b><a><b>\n1:<>\n1:<c d>\n"},
	{"operand quotes with parameters", `set -- 'a b' c; p ${1+"$@"}; p ${1+"$1"}; p ${n:-"$*"}; set --; p ${1+"$@"}; p ${@:-"x y"}`,
		"2:<a b><c>\n1:<a b>\n1:<a b c>\n0:<>\n1:<x y>\n"},
	{"operand single quotes within double quotes", `n=; s=1; echo "${n:-'a b'}" "${n:-'$s'}" "${n:-{a,b\}}" "${s:+'x'}" "${n:-"q r"}"; cat <<X
${n:-'a $s'}
X`,
		"'a b' '1' {a,b} 'x' q r\n'a 1'\n"},
	{"operand quotes in patterns", `n=; y='*'; x='a*b'; echo "${x//${n:-"$y"}/-}" "${x//${n:-$y}/-}" "${x#${n:-"$y"}}"`,
		"a-b - a*b\n"},
	{"replacement ampersand", `v=aba; r='<&>'; echo "${v//a/&&}" "${v/b/[&]}" "${v//a/\&}" "${v//a/"&"}" "${v//a/$r}" "${v//a/"$r"}" "${v/#a/&x}" "${v/%a/x&}" "${v//[ab]/&.}"`,
		"aabaa a[b]a &b& &b& <a>b<a> <&>b<&> axba abxa a.b.a.\n"},
	{"replacement ampersand turned off", `shopt -u patsub_replacement; v=aba; echo "${v//a/&&}" "${v//a/\&}"; shopt -s patsub_replacement; echo "${v//a/&&}"`,
		"&&b&& &b&\naabaa\n"},
	{"replacement of slashes", `x=a/b//c; echo "${x////-}" "${x///}" "${x///b/-}" "${x//\//-}" "${x/\//-}"`,
		"a-b--c abc a-//c a-b--c a-b//c\n"},
	{"replacement of an unset parameter", `unset u; e=; echo "[${u/#/P}]" "[${u/%/S}]" "[${e/#/P}]" "[${e/%/S}]" "[${e/*/x}]"`,
		"[] [] [P] [S] [x]\n"},
	{"replacement of empty matches", `shopt -s extglob; v=abc; echo "${v//*(x)/Z}" "${v//?(b)/Z}" "${v/%*(x)/Z}" "${v/#*(x)/Z}"`,
		"ZaZbZc ZaZZc abcZ Zabc\n"},
	{"nocasematch in replacements", `shopt -s nocasematch; v=aBAb; echo "${v//b/-}" "${v/#A/-}" "${v#A}" "${v%B}"; shopt -u nocasematch; echo "${v//b/-}"`,
		"a-A- -BAb aBAb aBAb\naBA-\n"},
	{"extglob takes the longest alternative", `shopt -s extglob; v=abab; echo "${v##@(a|ab)}" "${v#@(a|ab)}" "${v%%@(b|ab)}" "${v/@(a|ab|aba)/-}" "${v%%+(ab)}"`,
		"ab bab ab -b \n"},
	{"extglob negation", `shopt -s extglob; for v in a.c b.txt ab; do case $v in *.!(c|h)) echo 1;; !(*.c)) echo 2;; a!(b).c) echo 3;; esac; [[ $v == !(a*)!(x) ]] && echo 4; [[ $v == *a!(b) ]] && echo 5; done; v=abc; echo "${v##!(b)}" "${v//!(a)/-}"`,
		"3\n4\n5\n1\n4\n2\n4\n -\n"},
	{"extglob in a variable needs extglob", `shopt -s extglob; x='+(a|b)'; case ab in $x) echo on;; esac; shopt -u extglob; case ab in $x) echo off;; esac; [[ ab == $x ]] && echo test`,
		"on\ntest\n"},
	{"quoted pattern characters", `shopt -s extglob; case '+(a|b)' in '+(a|b)') echo 1;; esac; case ab in '+(a|b)') echo 2;; esac; [[ b == [a"-"c] ]] || echo 3; [[ - == [a"-"c] ]] && echo 4; q=']'; [[ x == ["$q"x] ]] && echo 5`,
		"1\n3\n4\n5\n"},
	{"character classes", `for c in é É ß 5 _ ' '; do for k in alpha upper lower digit alnum word space; do [[ $c == [[:$k:]] ]] && printf '%s ' $k; done; echo; done; [[ a == [[=a=]] ]] && echo eq; [[ a == [[.a.]b] ]] && echo sym; [[ b == [z-a]* ]] || echo range`,
		"alpha lower alnum word \nalpha upper alnum word \nalpha lower alnum word \ndigit alnum word \nword \nspace \neq\nsym\nrange\n"},
	{"array transformations", `a=('x y' b '$z'); echo "${a[@]@K}"; echo "${a[*]@A}"; set -- 'p q' r; echo "${*@A}"; t=$'a\tb\001\177'; echo "${t@Q}" "${a[@]@Q}"`,
		"0 \"x y\" 1 \"b\" 2 \"\\$z\"\ndeclare -a a=([0]=\"x y\" [1]=\"b\" [2]=\"\\$z\")\nset -- 'p q' 'r'\n$'a\\tb\\001\\177' 'x y' 'b' '$z'\n"},
	{"associative array transformations", `declare -A m=(['k 1']='v "w"'); echo "[${m[*]@K}]" "[${m[*]@A}]"`,
		"[\"k 1\" \"v \\\"w\\\"\" ] [declare -A m=([\"k 1\"]=\"v \\\"w\\\"\" )]\n"},
	{"prompt expansion", `s=S; q='\[\e[1m\]\101 $s $(echo c) \\ \$s "x" \n.'; r=${q@P}; printf '%q\n' "$r"`,
		"$'\\E[1mA S c \\\\ $s \"x\" \\n.'\n"},
	{"prompt expansion of directories", `(HOME=$PWD/p; mkdir -p 'p/long/$(echo no)' $'p/\e[1m'; cd 'p/long/$(echo no)'; q='\w'; echo "${q@P}"; q='\W$(:)'; echo "${q@P}"; PROMPT_DIRTRIM=1; q='\w'; echo "${q@P}"; cd $'../../\e[1m'; echo "${q@P}"; HOME=/; cd /; echo "${q@P}"; x=1; q='a\\$x \$x \l'; echo "${q@P}")`,
		"~/long/$(echo no)\n$(echo no)\n~/.../$(echo no)\n~/^[[1m\n/\na$x $x tty\n"},
	{"case conversion", `s='éa ßb'; echo "${s^}" "${s^^}" "${s^^[é]}" "${s^^[ab]}"`,
		"Éa ßb ÉA ßB Éa ßb éA ßB\n"},
	{"nounset and empty lists", `(set -u; unset nn; echo "[${nn[*]}]" "[${!nn[@]}]" ${nn[@]}; echo ok; set --; echo "[$*]" "$@"; echo "${#nn[@]}") 2>/dev/null || echo unbound`,
		"[] []\nok\n[]\nunbound\n"},
	{"assigning lists", `(echo ${@=x}; echo no) 2>/dev/null || echo 1; (unset b; : "${b[@]=x}"; echo no) 2>/dev/null || echo 2`,
		"1\n2\n"},
	{"tilde", `HOME=$PWD; cd /; cd - >/dev/null; [[ ~+ == "$PWD" && ~- == / && ~+/x == "$PWD/x" ]] && echo ok; p foo=~ foo=a:~ --foo=~ 1=~ | sed "s@$PWD@DIR@g"`,
		"ok\n4:<foo=DIR><foo=a:DIR><--foo=~><1=~>\n"},
	{"unicode slices", `s=aéb日c; s=$s$s$s$s$s$s$s$s$s$s$s$s$s$s$s$s; echo ${#s} "${s:1:1}" "${s:78}" "${s: -3:2}" "${s:3:-74}" "${s:80}" "[${s:81}]"`,
		"80 é 日c b日 日ca  []\n"},
	{"glob leading dots", `mkdir -p d; cd d; touch .dot x; echo [^a]* ?dot [.]* .*; shopt -s extglob; echo !(x) @(.dot|x) *(.)dot; shopt -s dotglob; echo *; echo !(x); shopt -u dotglob; cd ..`,
		"x ?dot [.]* .dot\n!(x) .dot x .dot\n.dot x\n.dot\n"},
	{"glob patterns in variables", `mkdir -p e; cd e; touch ab abc 'a(b)'; shopt -s extglob; v='@(ab|abc)'; echo $v; v='a(b)'; echo $v; v='!(ab*)'; echo $v; cd ..`,
		"ab abc\na(b)\na(b)\n"},
	{"glob of an unreadable directory", `mkdir -p u/no u/yes; touch u/yes/f; chmod 0 u/no; echo u/*/*; echo u/*/f; chmod 755 u/no`,
		"u/yes/f\nu/yes/f\n"},
	{"glob through a symbolic link", `mkdir -p l/d/e l/f; ln -sfn d/e l/s; echo l/s/../*`,
		"l/s/../e\n"},
	{"glob slashes", `mkdir -p s/a/b s/c; echo s//*; echo s/*//; echo s/*//b; echo ./s/*///`,
		"s//a s//c\ns/a/ s/c/\ns/a/b\n./s/a/ ./s/c/\n"},
	{"globstar", `mkdir -p g/a/b g/c; touch g/a/x g/a/b/y; cd g; shopt -s globstar; echo **; echo **/; echo **/*; echo a/**; echo **/a/**; echo */**; echo nope/**; echo **/y; cd ..; shopt -u globstar`,
		"a a/b a/b/y a/x c\na/ a/b/ c/\na a/b a/b/y a/x c\na/ a/b a/b/y a/x\na a/b a/b/y a/x\na a/b a/b/y a/x c\nnope/**\na/b/y\n"},
	{"GLOBIGNORE", `mkdir -p i; cd i; touch a.c a.h .hid b; GLOBIGNORE='*.h:b'; echo *; GLOBIGNORE='[[:alpha:]]:x'; echo *; unset GLOBIGNORE; cd ..; GLOBIGNORE='i/a*'; echo i/*; unset GLOBIGNORE`,
		".hid a.c\n.hid a.c a.h\ni/.hid i/b\n"},
	{"failglob", `(shopt -s failglob; echo nomatch*; echo no) 2>/dev/null; echo $?`,
		"1\n"},
	{"replacement patterns with a broken class", `a='[[:x:]]'; echo "${a//[[:}" "${a//[[/-}" "${a#[[:}"`,
		"[[:x:]] -:x:]] x:]]\n"},
	{"length of an element from the end", `a=(xy '' abc); b=([3]=xy [7]=abcd); i=-1; echo "${#a[-1]}" "${#a[-3]}" "${#b[-1]}" "${#b[-5]}" "${#a[i]}"`,
		"3 2 4 2 3\n"},
	{"splitting numbers", `IFS=1; set -- a; p $# $((10+1)) ${#1} $((2)); a=(x); p ${#a[@]}`,
		"5:<><><><><2>\n1:<>\n"},
	{"joining lists in assignments", `IFS=,; a=(xa xb); set -- xa xb xc; v="${a[@]#x}"; echo "$v"; v="${@:2}"; echo "$v"; v=${@:2}; echo "$v"; v="${a[@]}"; echo "$v"; v="${!a[@]}"; echo "$v"; IFS=; v=${a[@]^}; echo "$v"`,
		"a,b\nxb,xc\nxb xc\nxa xb\n0,1\nXa Xb\n"},
	{"replacing an empty string", `shopt -s extglob; v=; echo "[${v/?(x)/Z}]" "[${v/*(x)/Z}]" "[${v//!(b)/Z}]" "[${v/#*/Z}]" "[${v/%?(x)/Z}]"`,
		"[] [Z] [] [Z] [Z]\n"},
	{"brace expansion of literals", `echo {a,b}{1..3} x{a,,b}y {08..11} {c..a} {a,b\ c}\* "{a,b}" {a,"b c"}; p {,a} {,}`,
		"a1 a2 a3 b1 b2 b3 xay xy xby 08 09 10 11 c b a a* b c* {a,b} a b c\n1:<a>\n"},
}

// TestExpansions runs each script on its own, and in a loop which repeats it
// often enough for the compiled code to be used too.
func TestExpansions(t *testing.T) {
	t.Parallel()
	const prelude = `p() { printf '%d:' "$#"; printf '<%s>' "$@"; echo; }` + "\n"
	for _, test := range expansionTests {
		t.Run(test.name, func(t *testing.T) {
			skipIfUnsupported(t, test.in)
			if strings.Contains(test.in, "chmod 0") && (runtime.GOOS == "windows" || os.Geteuid() == 0) {
				t.Skip("cannot make a directory unreadable")
			}
			t.Parallel()
			for _, n := range []int{1, 8} {
				src, want := prelude+test.in, strings.Repeat(test.want, n)
				if n > 1 {
					src = prelude + "for _i in {1..8}; do\n" + test.in + "\ndone"
				}
				file := parse(t, nil, src)
				var stdout, stderr concBuffer
				r, err := interp.New(interp.Dir(t.TempDir()), interp.StdIO(nil, &stdout, &stderr))
				if err != nil {
					t.Fatal(err)
				}
				if err := r.Run(context.Background(), file); err != nil {
					t.Error(err)
				}
				if got := stdout.String(); got != want {
					t.Errorf("wrong output when running it %d times:\n%s\nwant: %q\ngot:  %q\nstderr: %s", n, test.in, want, got, &stderr)
				}
			}
		})
	}
}
