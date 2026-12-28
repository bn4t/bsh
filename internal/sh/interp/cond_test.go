// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp_test

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/bn4t/bsh/internal/sh/interp"
)

type repeatTest struct{ in, want string }

// runRepeated runs each test on its own, and as part of a loop and a function
// which run often enough to be compiled, as the result must be the same. The
// output is Bash's.
func runRepeated(t *testing.T, tests []repeatTest) {
	const n = 9
	forms := []struct {
		name, format string
		times        int
	}{
		{"once", "%s\n", 1},
		{"loop", "for _ in {1..9}; do %s\ndone", n},
		{"func", "fn() { %s\n}; for _ in {1..9}; do fn; done", n},
	}
	for i, test := range tests {
		for _, form := range forms {
			t.Run(fmt.Sprintf("#%d/%s", i, form.name), func(t *testing.T) {
				skipIfUnsupported(t, test.in)
				t.Parallel()
				file := parse(t, nil, fmt.Sprintf(form.format, test.in))
				var out concBuffer
				r, err := interp.New(interp.Dir(t.TempDir()), interp.StdIO(nil, &out, &out))
				if err != nil {
					t.Fatal(err)
				}
				if err := r.Run(context.Background(), file); err != nil {
					if _, ok := interp.IsExitStatus(err); !ok {
						t.Fatal(err)
					}
				}
				if got, want := out.String(), strings.Repeat(test.want, form.times); got != want {
					t.Errorf("wrong output in %q:\nwant: %q\ngot:  %q", test.in, want, got)
				}
			})
		}
	}
}

// Tests of [[, [ and test.
var condTests = []repeatTest{
	{
		`x=1 y=y; [[ ! $x == 1 || $y == y ]]; echo $?; [[ ! $x == 2 && $y == z ]]; echo $?; [[ ! ! -n $x ]]; echo $?; [[ ! ( $x == 2 || $y == z ) ]]; echo $?`,
		"0\n1\n0\n0\n",
	},
	{
		`i=1; [[ a == b && $((i++)) -eq 1 ]]; echo $? $i; [[ a == a || $((i++)) -eq 1 ]]; echo $? $i; [[ a == a && $((i++)) -eq 1 ]]; echo $? $i`,
		"1 1\n0 1\n0 2\n",
	},
	{
		`x=b; [[ abc =~ $x || abc =~ c ]]; echo $? ${BASH_REMATCH[0]}; [[ abc =~ z && abc =~ c ]]; echo $? ${#BASH_REMATCH[@]}; [[ abc =~ (a) && abc =~ z ]]; echo $? "${BASH_REMATCH[1]}"`,
		"0 b\n1 0\n1 \n",
	},
	{
		`set -u; [[ a == b && $nope == 1 ]]; echo $?; [[ a == a || $nope == 1 ]]; echo $?; [[ -n ${nope+x} ]]; echo $?; [[ ${nope-d} == d ]]; echo $?; set +u`,
		"1\n0\n1\n0\n",
	},
	{
		`i=1; [[ $i -lt 5 && 1/0 -eq 1 ]] 2>/dev/null; echo $?; [[ i++ -eq 1 && i -eq 2 ]]; echo $? $i; [[ i++ -eq $i ]]; echo $? $i; [[ i -eq $((i++)) ]]; echo $? $i`,
		"1\n0 2\n0 3\n1 4\n",
	},
	{
		`a=5 e= n=a arr=(3 4); [[ a+1 -eq 6 ]]; echo $?; [[ a -eq 5 ]]; echo $?; [[ $n -eq 5 ]]; echo $?; [[ $e -eq 0 ]]; echo $?; [[ "" -lt 1 ]]; echo $?; [[ arr[1] -eq 4 ]]; echo $?; [[ 16#ff -eq 255 && 010 -eq 8 ]]; echo $?`,
		"0\n0\n0\n0\n0\n0\n0\n",
	},
	{
		`[ 1 -eq "" ] 2>/dev/null; echo $?; [ "" -eq 0 ] 2>/dev/null; echo $?; [ 5 -eq " 5 " ]; echo $?; [ 5 -eq +5 ]; echo $?; [ 5 -eq +-5 ] 2>/dev/null; echo $?; [ 9223372036854775807 -gt 0 ]; echo $?; [ 9223372036854775808 -gt 0 ] 2>/dev/null; echo $?; [ $'5\r' -eq 5 ]; echo $?; [ 0x10 -eq 16 ] 2>/dev/null; echo $?; [ 010 -eq 10 ]; echo $?`,
		"2\n2\n0\n0\n2\n0\n2\n0\n2\n0\n",
	},
	{
		`x=; [ $x ]; echo $?; [ -n $x ]; echo $?; [ -z $x ]; echo $?; [ "$x" ]; echo $?; [ ! "$x" ]; echo $?; [ ! ]; echo $?; [ -n ]; echo $?; [ ]; echo $?; test; echo $?`,
		"1\n0\n0\n1\n0\n0\n0\n1\n1\n",
	},
	{
		`a=1 b=2; [ $a = 1 -a $b = 2 ]; echo $?; [ $a = 2 -o $b = 2 ]; echo $?; [ ! $a = 1 -o $b = 2 ]; echo $?; [ ! -n x -o -n x ]; echo $?; [ \( $a = 1 \) -a \( $b = 3 -o x \) ]; echo $?; [ x -o x -a "" ]; echo $?; [ ! ! x ]; echo $?`,
		"0\n0\n0\n0\n0\n0\n0\n",
	},
	{
		`[ -n = -n ]; echo $?; [ ! = ! ]; echo $?; [ \( = \) ]; echo $?; [ -a = -a ]; echo $?; [ ! -n "" ]; echo $?; [ \( x \) ]; echo $?; [ \( "" \) ]; echo $?; [ -f = -f ]; echo $?; [ ! x = y ]; echo $?`,
		"0\n0\n1\n0\n0\n0\n1\n0\n0\n",
	},
	{
		`[ a b ] 2>/dev/null; echo $?; [ a b c ] 2>/dev/null; echo $?; [ a b c d ] 2>/dev/null; echo $?; [ x = x \) ] 2>/dev/null; echo $?; [ \( x ] 2>/dev/null; echo $?; [ -n -n ! ")" ] 2>/dev/null; echo $?; [ x -a ] 2>/dev/null; echo $?; [ a = b c ] 2>/dev/null; echo $?`,
		"2\n2\n2\n2\n2\n2\n2\n2\n",
	},
	{
		`x=1; [ $x = 1 -a 1 -eq x ] 2>/dev/null; echo $?; [ x -o 1 -eq x ] 2>/dev/null; echo $?`,
		"2\n2\n",
	},
	{
		`a=b; [ $a \< c ]; echo $?; [ $a \> c ]; echo $?; [[ $a < c ]]; echo $?; [[ $a > c ]]; echo $?; [ $a '<' a ]; echo $?; [ ! $a \< c ]; echo $?`,
		"0\n1\n0\n1\n1\n1\n",
	},
	{
		`x= s=abc; unset u; [ -v x ]; echo $?; [ -v u ]; echo $?; [[ -v s ]]; echo $?; [[ -v u ]]; echo $?; [ ! -v u ]; echo $?; n=s; [[ -v $n ]]; echo $?; [[ -v LINENO && -v RANDOM ]]; echo $?; [ -v '' ]; echo $?; [ -v 'a b' ]; echo $?`,
		"0\n1\n0\n1\n0\n0\n0\n1\n1\n",
	},
	{
		`unset arr; arr=([1]=x [3]=); [[ -v arr ]]; echo $?; [[ -v arr[1] ]]; echo $?; [[ -v arr[2] ]]; echo $?; [[ -v arr[3] ]]; echo $?; i=0; [[ -v arr[i+1] ]]; echo $?; [ -v 'arr[$i]' ]; echo $?; [ -v 'arr[-1]' ]; echo $?; [ -v 'arr[@]' ]; echo $?; arr[0]=; [[ -v arr ]]; echo $?`,
		"1\n0\n1\n0\n0\n1\n0\n0\n0\n",
	},
	{
		`declare -A m=([k]=1 ['a b']=2); k='a b'; [[ -v m ]]; echo $?; [[ -v m[k] ]]; echo $?; [[ -v m[$k] ]]; echo $?; [ -v 'm[$k]' ]; echo $?; [ -v 'm["a b"]' ]; echo $?; [ -v 'm[a b]' ]; echo $?; [[ -v m[q] ]]; echo $?; m[0]=; [[ -v m ]]; echo $?; unset 'm[0]'`,
		"1\n0\n0\n0\n0\n0\n1\n0\n",
	},
	{
		`set -- a b; for v in 0 1 2 3 01 +1 ' 1' -1 1x @ '*' '#' '?' '$' -; do [ -v "$v" ]; echo -n "$? "; done; echo`,
		"0 0 0 1 0 0 0 1 1 1 1 1 1 1 1 \n",
	},
	{
		`[ -t x ] 2>/dev/null; echo $?; [[ -t x ]] 2>/dev/null; echo $?; [ -t 99 ]; echo $?; [ -t 99999999999 ]; echo $?; [[ -t -1 ]]; echo $?`,
		"2\n2\n1\n1\n1\n",
	},
	{
		`declare -n r1; declare -n r2=x; [[ -R r1 ]]; echo $?; [[ -R r2 ]]; echo $?; [[ -R x ]]; echo $?; unset -n r1 r2`,
		"1\n0\n1\n",
	},
	{
		`set -f; [[ -o noglob ]]; echo $?; [ -o noglob ]; echo $?; set +f; [[ -o noglob ]]; echo $?; [ -o nosuch ]; echo $?`,
		"0\n0\n1\n1\n",
	},
	{
		`s=abc k=b p='a*' q='*'; [[ $s == $p ]]; echo $?; [[ $s == "$p" ]]; echo $?; [[ $s == *"$k"* ]]; echo $?; [[ $s == *$k ]]; echo $?; [[ $s == $k* ]]; echo $?; [[ $s == a$q ]]; echo $?; [[ $s == a"$q" ]]; echo $?; [[ 'a*' == a"$q" ]]; echo $?; [[ $s != $q ]]; echo $?`,
		"0\n1\n0\n1\n1\n0\n1\n0\n1\n",
	},
	{
		`s=xa p='@(a|b)' c='a)'; [[ $s == ?$p ]]; echo $?; [[ $s == ?"$p" ]]; echo $?; [[ '@(a|b)' == "$p" ]]; echo $?; [[ a == "$p" ]]; echo $?; case xa in ?"$p") echo quoted;; *) echo no;; esac`,
		"0\n1\n0\n1\nno\n",
	},
	{
		`b='[ab]' e='\*' t='a\'; [[ a == $b ]]; echo $?; [[ a == "$b" ]]; echo $?; [[ '*' == $e ]]; echo $?; [[ '\*' == "$e" ]]; echo $?; [[ 'a\' == "$t" ]]; echo $?; [[ é == ? && é == $'\u00e9' ]]; echo $?`,
		"0\n1\n0\n0\n0\n0\n",
	},
	{
		`shopt -s nocasematch; x=ABC y=abc; [[ $x == $y ]]; echo $?; [[ $x == a* ]]; echo $?; [[ $x =~ ^a(.) ]]; echo $? ${BASH_REMATCH[1]}; [ $x = $y ]; echo $?; case $x in abc) echo yes;; esac; shopt -u nocasematch; [[ $x =~ ^a(.) ]]; echo $?`,
		"0\n0\n0 B\n1\nyes\n1\n",
	},
	{
		`[[ abcd =~ a|ab|abc ]]; echo ${BASH_REMATCH[0]}; [[ xaaay =~ (a|aa)+ ]]; echo ${BASH_REMATCH[0]}; [[ ab =~ (a)|(b) ]]; echo "${#BASH_REMATCH[@]}|${BASH_REMATCH[2]}"`,
		"abc\naaa\n3|\n",
	},
	{
		`n=$'a\nb'; [[ $n =~ a.b ]]; echo $?; [[ $n =~ ^b ]]; echo $?; [[ $n =~ a$ ]]; echo $?; [[ $n =~ [^x]b ]]; echo $?`,
		"0\n1\n1\n0\n",
	},
	{
		`r='[\]'; [[ 'a\b' =~ $r ]]; echo $? "${BASH_REMATCH[0]}"; r='[\n]'; [[ n =~ $r ]]; echo $?; r='[]x]'; [[ 'a]' =~ $r ]]; echo $?; r='[^]a]'; [[ 'a]b' =~ $r ]]; echo $? ${BASH_REMATCH[0]}; r='[a-]'; [[ - =~ $r ]]; echo $?; r='[[.a.]]'; [[ a =~ $r ]]; echo $?; r='[[=b=]]'; [[ b =~ $r ]]; echo $?`,
		"0 \\\n0\n0\n0 b\n0\n0\n0\n",
	},
	{
		`r='\d'; [[ 5 =~ $r ]]; echo $?; [[ d =~ $r ]]; echo $?; r='\t'; [[ t =~ $r ]]; echo $?; r='\x61'; [[ a =~ $r ]]; echo $?; r='\A'; [[ A =~ $r ]]; echo $?; r='(?i)a'; [[ A =~ $r ]] 2>/dev/null; echo $?; r='\.'; [[ a =~ $r ]]; echo $?`,
		"1\n0\n0\n1\n0\n2\n1\n",
	},
	{
		`[[ 'a.c' =~ a"."c ]]; echo $?; [[ abc =~ a"."c ]]; echo $?; [[ 'x^' =~ ["^"x]$ ]]; echo $? ${BASH_REMATCH[0]}; k='a.c'; [[ abc =~ $k ]]; echo $?; [[ abc =~ "$k" ]]; echo $?; [[ 'a.c' =~ ^"$k"$ ]]; echo $?; [[ 'a c' =~ a\ c ]]; echo $?; [[ 'x[1]' =~ '[1]' ]]; echo $?`,
		"0\n1\n0 ^\n0\n1\n0\n0\n0\n",
	},
	{
		`[[ é =~ ^[[:alpha:]]$ ]]; echo $?; [[ 5 =~ ^[[:alpha:]]$ ]]; echo $?; [[ é =~ ^.$ ]]; echo $?; [[ 'a_1' =~ ^[[:alnum:]_]+$ ]]; echo $?; [[ ' ' =~ [[:space:]] ]]; echo $?; r='[[:nope:]]'; [[ a =~ $r ]] 2>/dev/null; echo $?`,
		"0\n1\n0\n0\n0\n2\n",
	},
	{
		`bad='('; [[ x =~ $bad ]] 2>/dev/null; echo $?; [[ x =~ $bad || a == a ]] 2>/dev/null; echo $?; [[ ! x =~ $bad ]] 2>/dev/null; echo $?; [[ a == b || x =~ $bad ]] 2>/dev/null; echo $?; [[ a == a && x =~ $bad ]] 2>/dev/null; echo $?`,
		"2\n0\n0\n2\n2\n",
	},
	{
		`[[ aaa =~ a{2} ]]; echo ${BASH_REMATCH[0]}; [[ aaa =~ a{2,} ]]; echo ${BASH_REMATCH[0]}; r='a{'; [[ 'a{' =~ $r ]]; echo $?; r='a{x}'; [[ 'a{x}' =~ $r ]]; echo $?`,
		"aa\naaa\n0\n0\n",
	},
	{
		`touch f; mkdir -p d; ln -sf f l; ln -sf d ld; ln -sf nowhere broken; for x in f f/ d d/ l l/ ld ld/ broken nofile nodir/.. d/.. ''; do for op in -e -f -d -L; do [ $op "$x" ]; echo -n $?; done; echo -n " "; done; echo`,
		"0011 1111 0101 0101 0010 1111 0100 0101 1110 1111 1111 0101 1111 \n",
	},
	{
		`touch f; mkdir -p d; ln -sf f l; ln -sf d ld; ln -sf nowhere broken; for x in f f/ d d/ l l/ ld ld/ broken nofile nodir/.. d/..; do [[ -e $x ]]; echo -n $?; [[ -f $x ]]; echo -n $?; [[ -d $x ]]; echo -n $?; [[ -L $x ]]; echo -n $?; [[ -s $x ]]; echo -n $?; echo -n " "; done; echo`,
		"00111 11111 01010 01010 00101 11111 01000 01010 11101 11111 11111 01010 \n",
	},
	{
		`rm -f f; echo hi >f; chmod 644 f; [ -r f ]; echo $?; [ -w f ]; echo $?; [ -x f ]; echo $?; chmod 755 f; [[ -x f ]]; echo $?; [ -s f ]; echo $?; [ -O f ]; echo $?; [ -k f ]; echo $?; [ -u f ]; echo $?; [ -c /dev/null ]; echo $?; [ -b /dev/null ]; echo $?; [ -S f ]; echo $?`,
		"0\n0\n1\n0\n0\n0\n1\n1\n0\n1\n1\n",
	},
	{
		`touch -t 202001010000 old; touch new; ln -f new hard; [ new -nt old ]; echo $?; [ old -nt new ]; echo $?; [ old -ot new ]; echo $?; [[ new -nt nofile ]]; echo $?; [[ nofile -ot new ]]; echo $?; [[ nofile -nt new ]]; echo $?; [ new -ef hard ]; echo $?; [[ new -ef old ]]; echo $?; [ nofile -ef nofile ]; echo $?`,
		"0\n1\n0\n0\n0\n1\n0\n1\n1\n",
	},
	{
		`echo hi >f; [ -f /dev/stdin ] <f; echo $?; [[ -p /dev/stdin ]] <f; echo $?; echo x | { [ -p /dev/stdin ]; echo $?; [[ -p /dev/fd/0 ]]; echo $?; }; { [[ -f /dev/fd/5 ]]; echo $?; } 5<f; [[ -e /dev/fd/77 ]]; echo $?`,
		"0\n1\n0\n0\n0\n1\n",
	},
	{
		`let x=1; echo "$_"; let "x = 2" x++; echo "$_"; x="a b"; [ "$x" = b ]; echo "$_"; test "$x" = "$x"; echo "$_"; i=1; test 1 -eq $((i++)); echo "$_ $i"; [[ a == b ]]; echo "$_"`,
		"x=1\nx++\n]\na b\n1 2\n1 2\n",
	},
	{
		`x=ab; set -x; [[ ! $x == a* || ! ( -n $x && $x < b ) ]]; ((x == 0 || 1)); set +x`,
		"+ [[ ! ab == a* ]]\n+ [[ -n ab ]]\n+ [[ ab < b ]]\n+ (( x == 0 || 1 ))\n+ set +x\n",
	},
	{
		`[[ abc =~ (a) ]]; y=$([[ xyz =~ (y) ]]; echo ${BASH_REMATCH[1]}; [[ xyz =~ (z) ]]; echo ${BASH_REMATCH[1]}); echo $y ${BASH_REMATCH[1]}`,
		"y z a\n",
	},
	{
		`p='a*' e=é i=1; [[ ab == "$p" ]]; echo $?; [[ 'a*' == "$p" ]]; echo $?; [[ ab == $p ]]; echo $?; [[ é == "$e" && $e == $e && $e != "$p" ]]; echo $?; [[ 1 == $((i++)) ]]; echo $? $i; case 2 in "$((i++))") echo $i;; esac; [[ -1 == $((i++ - 4)) ]]; echo $? $i; shopt -s nocasematch; [[ AB == "${p%?}"b ]]; echo $?; [[ É == "$e" ]]; echo $?; [[ A == "${p%?}" ]]; echo $?; shopt -u nocasematch`,
		"1\n0\n0\n0\n0 2\n3\n0 4\n0\n0\n0\n",
	},
	{
		`x=$'a\xffb' u=; [[ $x == "$x" ]]; echo $?; [[ a == "$x" ]]; echo $?; [[ $u == "$u" ]]; echo $?; [[ a == "$u" ]]; echo $?; p='[ab]' q='+(a)'; [[ b == $p && aa == $q && '[ab]' == "$p" ]]; echo $?; case b in "$p") echo no;; $p) echo yes;; esac`,
		"0\n1\n0\n1\n0\nyes\n",
	},
	// GNU's extensions to regular expressions, which not all systems have.
	{
		`r='\w+\s\W'; [[ 'ab -' =~ $r ]]; echo $? "${BASH_REMATCH[0]}"; r='\<b'; [[ 'ab' =~ $r ]]; echo $?; [[ 'a b' =~ $r ]]; echo $?; r='a\>'; [[ 'a b' =~ $r ]]; echo $?; r='\bb\b'; [[ 'a b' =~ $r ]]; echo $?; r='a\Bb'; [[ ab =~ $r ]]; echo $?`,
		"0 ab -\n1\n0\n0\n0\n0\n",
	},
	{
		`r='(.)\1'; [[ hello =~ $r ]]; echo $? "${BASH_REMATCH[*]}"; [[ abc =~ $r ]]; echo $? ${#BASH_REMATCH[@]}; r='^(a+)(b)\1$'; [[ aabaa =~ $r ]]; echo $? "${BASH_REMATCH[*]}"; r='(a)|b\1'; [[ b =~ $r ]]; echo $?`,
		"0 ll l\n1 0\n0 aabaa aa b\n1\n",
	},
	{
		`r='a**'; [[ aa =~ $r ]]; echo $? ${BASH_REMATCH[0]}; r='x||y'; [[ y =~ $r ]]; echo $?; r=; [[ y =~ $r ]]; echo $?; r='a{,2}$'; [[ aaa =~ $r ]]; echo $? ${BASH_REMATCH[0]}`,
		"0 aa\n0\n0\n0 aa\n",
	},
}

func TestCond(t *testing.T) {
	t.Parallel()
	runRepeated(t, condTests)
}

// Compiled code must use the handlers for files too, if there are any.
func TestCondHandlers(t *testing.T) {
	t.Parallel()
	stats, accesses := 0, 0
	r, err := interp.New(
		interp.Dir(t.TempDir()),
		interp.StatHandler(func(_ context.Context, name string, _ bool) (fs.FileInfo, error) {
			stats++
			if strings.HasSuffix(name, "yes") {
				return os.Lstat(os.TempDir())
			}
			return nil, fs.ErrNotExist
		}),
		interp.AccessHandler(func(_ context.Context, name string, _ interp.AccessMode) error {
			accesses++
			return nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	file := parse(t, nil, `n=0
for _ in {1..9}; do
	[[ -d yes ]] && [ -d yes ] && [ ! -e no ] && [[ yes -nt no ]] && [ no -ot yes ] && [ -r x -a -w x ] && [[ -x x ]] && ((++n))
done
[ $n = 9 ]`)
	if err := r.Run(context.Background(), file); err != nil {
		t.Fatal(err)
	}
	if want := 9 * 7; stats != want {
		t.Errorf("want %d calls of the stat handler, got %d", want, stats)
	}
	if want := 9 * 3; accesses != want {
		t.Errorf("want %d calls of the access handler, got %d", want, accesses)
	}
}
