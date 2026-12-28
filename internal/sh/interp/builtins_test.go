// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/bn4t/bsh/internal/sh/interp"
)

// builtinTests run once and, unless once is set, also many times in a function
// and a loop, which are then compiled. The output is that of Bash 5.3.
var builtinTests = []struct {
	name, in, want string
	once           bool
}{
	{"printf integers", `printf '%d %d %d %d|' 0x1F 010 "'a" -7; printf '%i %u %o %x %X %#x %#o\n' 5 7 8 255 255 255 8; printf '%u %x\n' -1 -2`, `31 8 97 -7|5 7 10 ff FF 0xff 010
18446744073709551615 fffffffffffffffe
`, false},
	{"printf integer flags", `printf '[%5d][%-5d][%05d][%+d][% d][%.3d][%5.3d][%-+5d]\n' 42 42 42 42 42 42 42 42`, `[   42][42   ][00042][+42][ 42][042][  042][+42  ]
`, false},
	{"printf invalid integers", `printf '%d\n' abc 2>&1; echo $?; printf '%d %d\n' 12x 3 2>&1; echo $?; printf '%d\n' '' ; echo $?`, `printf: abc: invalid number
0
1
printf: 12x: invalid number
12 3
1
0
1
`, false},
	{"printf integer overflow", `printf '%d\n' 9223372036854775808 -9223372036854775809 2>/dev/null; echo $?; printf '%u\n' 18446744073709551616 2>&1; echo $?`, `9223372036854775807
-9223372036854775808
1
printf: 18446744073709551616: Result too large
18446744073709551615
1
`, false},
	{"printf floats", `printf '%f %.2f %e %E %g %G|%10.3f|%-10.1f|%+.1f|%05.1f\n' 1.5 2.345 12345.678 0.00012 0.0001 1e20 3.14159 2.5 1 2; printf '%a\n' 1 0.5`, `1.500000 2.35 1.234568e+04 1.200000E-04 0.0001 1E+20|     3.142|2.5       |+1.0|002.0
0x1p+0
0x1p-1
`, false},
	{"printf special floats", `printf '%f %F %e %g|%5.1f|%-6f|\n' inf -inf nan INF nan inf; printf '%.0f %.0f %.0f\n' 0.5 1.5 2.5; printf '%f\n' abc 2>&1; echo $?`, `inf -INF nan inf|  nan|inf   |
0 2 2
printf: abc: invalid number
0.000000
1
`, false},
	{"printf characters", `printf '%c%c%c|%3c|%-3c|%s\n' abc '' xyz a b end`, "a\x00x|  a|b  |end\n", false},
	{"printf strings", `printf '[%5s][%-5s][%.2s][%5.1s][%s]\n' ab cd efg hij; printf '%s\n'; printf 'a%sb%sc\n' 1 2 3`, `[   ab][cd   ][ef][    h][]

a1b2c
a3bc
`, false},
	{"printf star", `printf '[%*d][%-*s][%.*f][%*s]\n' 5 42 6 ab 2 3.14159 -4 x; printf '[%*s]\n' x y 2>&1; echo $?`, `[   42][ab    ][3.14][x   ]
printf: x: invalid number
[y]
1
`, false},
	{"printf escapes", `printf 'a\tb\\n\x41\101\u20ac\U1F600\e[0m\n' | od -An -tx1 | tr -d ' \n'; echo; printf '\1012 \0101 \x4142\n'`, "6109625c6e4141e282acf09f98801b5b306d0a\nA2 \x081 A42\n", false},
	{"printf %b", `printf '%b|' 'a\tb' '\0101' '\101' 'x\cy' z; echo; printf '%b\n' 'a\cb' c; printf '[%5b][%-4b][%.1b]\n' 'a\n' b cd`, `a	b|A|A|x
a[   a
][b   ][c]
`, false},
	{"printf %q", `printf '%q\n' 'a b' "it's" '' 'a"b$c' $'x\ny' 'é' '~x' 'a~' '#a' 'a#' '{a,b}' 'a=b' '!x' $'\e\001\177'; printf '[%6q][%-6q]\n' 'a b' c`, `a\ b
it\'s
''
a\"b\$c
$'x\ny'
é
\~x
a~
\#a
a#
\{a\,b\}
a=b
\!x
$'\E\001\177'
[  a\ b][c     ]
`, false},
	{"printf %Q", `printf '[%Q][%.3Q][%.2q]\n' 'a b' 'a bcd' 'a bcd'`, `[a\ b][a\ b][a\]
`, false},
	{"printf unknown conversions", `printf 'a%zb\n' 1 2>&1; echo $?; printf 'x%y' 1 2>&1; echo $?; printf 'abc%' 2>&1; echo $?; printf '%-5' 2>&1; echo $?`, "a1\n0\nprintf: `y': invalid format character\nx1\nprintf: `%': missing format character\nabc1\nprintf: `%-5': missing format character\n1\n", false},
	{"printf %n", `printf 'abc%n def\n' n; echo $n; printf '%s%n%s\n' éa n b; echo $n`, `abc def
3
éab
3
`, false},
	{"printf length modifiers", `printf '%ld %hd %lld %jd %zd %lx %Lf\n' 1 2 3 4 5 255 1.5`, `1 2 3 4 5 ff 1.500000
`, false},
	{"printf dates", `TZ=UTC printf '%(%Y-%m-%d %H:%M:%S)T|%(%j %a %b %e %y %C %u %w %p %I)T|%()T|%(%%)T\n' 0 86399 0 0; TZ=UTC0 printf '%10(%Y)T|%-6(%Y)T|\n' 0 0`, `1970-01-01 00:00:00|001 Thu Jan  1 70 19 4 4 PM 11|00:00:00|%
      1970|1970  |
`, false},
	{"printf dates in time zones", `export TZ=America/New_York; printf '%(%F %T %z %Z)T\n' 1000000000; TZ=Asia/Kolkata; printf '%(%F %T %z %Z)T\n' 1000000000; TZ=XYZ-3; printf '%(%T %z %Z)T\n' 0`, `2001-09-08 21:46:40 -0400 EDT
2001-09-09 07:16:40 +0530 IST
03:00:00 +0300 XYZ
`, false},
	{"printf -v", `printf -v x '%05d' 42; echo $x; printf -v 'a[2]' '%s' b; echo "${a[2]} ${#a[@]}"; declare -A m; printf -v 'm[k y]' v; echo "${m[k y]}"; printf -v x; echo $?; printf -v 1a x 2>&1; echo $?; unset a m x`, "00042\nb 1\nv\n2\nprintf: `1a': not a valid identifier\n2\n", false},
	{"printf -v keeps attributes", "declare -i n; printf -v n '%s' 3+4; echo $n; declare -u u; printf -v u abc; echo $u; a=(1 2); printf -v a x; declare -p a; unset n u a", `7
ABC
declare -a a=([0]="x" [1]="2")
`, false},
	{"printf without a format", `printf 2>&1; echo $?; printf -- '-%s\n' x; printf -x 2>&1; echo $?; printf -v 2>&1; echo $?`, `printf: usage: printf [-v var] format [arguments]
2
-x
printf: -x: invalid option
printf: usage: printf [-v var] format [arguments]
2
printf: -v: option requires an argument
printf: usage: printf [-v var] format [arguments]
2
`, false},
	{"printf with many arguments", `a=({1..5000}); printf '%s-%s\n' "${a[@]}" | tail -1; printf '%5d\n' "${a[@]}" | cksum; printf -v x '%q ' "${a[@]}"; echo ${#x}`, `4999-5000
3183965385 30000
23893
`, true},
	{"echo flags", `echo -n a; echo -e 'b\tc\x41\u00e9\0101'; echo -E 'a\tb'; echo -ne 'x\n'; echo -nE 'y\n'; echo; echo -nx z; echo - a; echo -- b; echo -e 'a\cb' c; echo; echo -e 'a\' '\z' '\1'`, `ab	cAéA
a\tb
x
y\n
-nx z
- a
-- b
a
a\ \z \1
`, false},
	{"echo with xpg_echo", `shopt -s xpg_echo; echo 'a\tb'; echo -E 'a\tb'; echo -n 'c\n'; shopt -u xpg_echo; echo 'a\tb'`, `a	b
a\tb
c
a\tb
`, false},
	{"output errors", "exec 3>&1; echo x >&- 2>/dev/null; echo $?; printf x >&- 2>/dev/null; echo $?; { pwd; echo $? >&3; } >&- 2>/dev/null; exec 3>&-", `1
1
1
`, false},
	{"quoted octal escapes", `x=$'\400\101\x41z\cA\e'; printf %s "$x" | od -An -tx1 | tr -d ' \n'; echo`, `
`, false},
	{"declare -p", "s='a b'; declare -i i=3; declare -r -x rx=1; a=(1 'b c' [5]=d); declare -A m=(['k k']=v); n=$'a\\nb\\'c'; declare e; q='$x `y` \"z\" \\'; declare -p s i rx a m n e q; echo $?", "declare -- s=\"a b\"\ndeclare -i i=\"3\"\ndeclare -rx rx=\"1\"\ndeclare -a a=([0]=\"1\" [1]=\"b c\" [5]=\"d\")\ndeclare -A m=([\"k k\"]=\"v\" )\ndeclare -- n=$'a\\nb\\'c'\ndeclare -- e\ndeclare -- q=\"\\$x \\`y\\` \\\"z\\\" \\\\\"\n0\n", false},
	{"declare -p missing", "declare -p nosuch 2>&1; echo $?; f() { :; }; declare -p f 2>&1; echo $?", `declare: nosuch: not found
1
declare: f: not found
1
`, true},
	{"declare without arguments", "zz='a b' zy=(1 2); declare | grep '^z'; set | grep '^z'; f() { echo hi; }; declare | sed -n '/^f ()/,/^}/p'", `zy=([0]="1" [1]="2")
zz='a b'
zy=([0]="1" [1]="2")
zz='a b'
f () 
{ 
    echo hi
}
`, true},
	{"declare lists by attribute", `declare -i vi=1; declare -r vr=2; declare -u vu=x; va=(1); declare -A vm=([a]=1); for o in -i -r -u -a -A -x -ir; do echo "$o"; declare $o | grep ' v'; done; declare -pi | grep vi`, `-i
declare -i vi="1"
-r
declare -r vr="2"
-u
declare -u vu="X"
-a
declare -a va=([0]="1")
-A
declare -A vm=([a]="1" )
-x
-ir
declare -i vi="1"
declare -r vr="2"
declare -i vi="1"
`, true},
	{"declare from strings", `declare -a 'a=(1 "2 3")'; echo "${#a[@]} ${a[1]}"; v='b=(x y)'; declare -a "$v"; echo ${b[1]}; declare -A 'm=([k]=v)'; echo ${m[k]}; declare "c=(1 2)"; echo "$c"; declare "d[2]=z"; echo ${d[2]}; unset a b c d m`, `2 2 3
y
v
(1 2)
z
`, false},
	{"declare keeps values", `x=5; declare -i x; echo $x; x+=2; echo $x; declare +i x; x+=2; echo $x; declare -a x; echo "${x[0]}"; unset x`, `5
7
72
72
`, true},
	{"declare -A key value pairs", "declare -A m=(a 1 b 2); echo ${m[a]} ${m[b]}; declare -A m=([c]=3); echo ${#m[@]}", `1 2
1
`, false},
	{"declare unsets attributes", "declare -x x=1; declare +x x; declare -p x; declare -r r=1; (declare +r r) 2>/dev/null; echo $?; a=(1); (declare +a a) 2>/dev/null; echo $?; declare -l l=ABC; echo $l; declare +l l; l=ABC; echo $l; unset x a l", `declare -- x="1"
1
1
abc
ABC
`, true},
	{"declare invalid", "declare -z 2>/dev/null; echo $?; declare 1a=2 2>/dev/null; echo $?; declare 'a b=1' 2>/dev/null; echo $?; export -z 2>/dev/null; echo $?; readonly -x 2>/dev/null; echo $?; local x 2>/dev/null; echo $?", `2
1
1
2
2
1
`, true},
	{"declare in functions", `x=0; g() { declare x=1 y=2; declare -g z=3; echo $x; h; }; h() { echo "$x $y"; x=9; }; g; echo "$x [$y] $z"`, `1
1 2
0 [] 3
`, true},
	{"declare -I", "declare -i x=5; f() { local -I x; declare -p x; x=2+2; echo $x; local y; declare -p y; }; y=3; f; echo $x", `declare -i x="5"
4
declare -- y
5
`, true},
	{"namerefs", `t=1; declare -n r=t; r=2; echo $t; declare -p r; echo ${!r}; declare +n r; echo $r; unset -n r; echo "[$r]"; unset r t`, `2
declare -n r="t"
t
t
[t]
`, false},
	{"nameref to an array", `f() { local -n a=$1; a+=(x); a[0]=y; echo ${#a[@]}; }; v=(1 2); f v; echo "${v[@]}"`, `3
y 2 x
`, true},
	{"local -", `f() { local -; set -f -u; echo $-; }; a=$-; f | grep -c f; f >/dev/null; [ "$a" = "$-" ]; echo $?; g() { local - x=1; set -o pipefail; }; g; shopt -o pipefail`, `1
0
pipefail            	off
exit status 1`, true},
	{"local lists variables", "f() { local a=1 b; local -i c=2; local; }; f", `declare -- a="1"
declare -- b
declare -i c="2"
`, true},
	{"declaration values are expanded first", `a=0; f() { local a=1 b=$a c=$((a+1)); echo "$a $b $c"; }; f; f; f; f; f; f; f; declare a=5 d=$a; echo $d; export a=6 e=$a; echo $e; g() { local i=$((i+1)) j=$i; echo $i $j; }; i=3; g; unset i a`, `1 0 1
1 0 1
1 0 1
1 0 1
1 0 1
1 0 1
1 0 1
0
5
4 3
`, true},
	{"declaration arrays are assigned in order", `f() { local -a l=(1 2) m=("${l[@]}" 3); echo "${m[@]}"; local n=${#m[@]}; echo $n; }; l=(x); f; f; f; f; f; f`, `1 2 3
3
1 2 3
3
1 2 3
3
1 2 3
3
1 2 3
3
1 2 3
3
`, true},
	{"declaration expansion errors", `f() { local a=1 b=${nope?msg}; echo no; }; (f) 2>/dev/null; echo $?; (declare x=1 y=${nope?msg}; echo "[$x]") 2>/dev/null`, `1
exit status 1`, true},
	{"local declared twice", "f() { local a=1 a=2; echo $a; local a=3$a b=$a; echo $a $b; }; f; f; f; f; f; f", `2
32 2
2
32 2
2
32 2
2
32 2
2
32 2
2
32 2
`, true},
	{"readonly errors", "readonly r=1; readonly r=2 2>&1; echo $?; declare r=2 2>&1; echo $?; export r=2 2>&1; echo $?; unset r 2>&1; echo $?; printf -v r x 2>/dev/null; echo $?", `r: readonly variable
1
declare: r: readonly variable
1
r: readonly variable
1
unset: r: cannot unset: readonly variable
1
1
`, true},
	{"readonly and export listings", "export zx='a b' zy; readonly zr=1; export -p | grep ' z'; readonly | grep zr; readonly -p | grep zr; export -n zx; export -p | grep -c ' zx'", `declare -x zx="a b"
declare -x zy
declare -r zr="1"
declare -r zr="1"
0
exit status 1`, true},
	{"export -f", `f() { echo "in f $1"; }; export -f f; bash -c 'f x'; export -nf f; bash -c 'type -t f' 2>/dev/null | grep function; echo $?; export -f nosuch 2>&1; echo $?`, `in f x
1
export: nosuch: not a function
1
`, true},
	{"readonly functions", "f() { echo 1; }; readonly -f f; f() { echo 2; } 2>/dev/null; f; unset -f f 2>/dev/null; echo $?; f; declare -pF f", `1
1
1
declare -fr f
`, true},
	{"declare -f", `g() { echo a; echo "b  c"; }; h() ( echo sub ); declare -f nosuch; echo $?; declare -F g; echo $?; declare -f g | sed -e 1,2d -e '$d' | tr -d ';'; declare -f g h | grep -c '^[{}]'; type g | head -3`, `1
g
0
    echo a
    echo "b  c"
4
g is a function
g () 
{ 
`, false},
	{"unset", `a=(1 2 3); unset 'a[1]'; echo "${!a[@]}"; unset 'a[-1]'; echo "${a[@]}"; unset a; echo ${#a[@]}; x=1; fn() { :; }; unset x; unset fn; type -t fn; echo $?; unset nosuch; echo $?; unset -f nosuch; echo $?; unset 1a 2>/dev/null; echo $?`, `0 2
1
0
1
0
0
0
`, true},
	{"unset keys", `declare -A m=([a b]=1 [c]=2 [f]=4 [g]=5); k='a b'; unset 'm[$k]'; unset "m[c]"; unset 'm["f"]'; echo "${!m[@]}"; [[ -v m[g] ]] && echo set; k=g; test -v 'm[$k]'; echo $?; unset m`, `g
set
0
`, false},
	{"unset -v and -f", "x=1; x() { :; }; unset -f x; echo $x; x() { :; }; unset -v x; type -t x; unset -fv x 2>/dev/null; echo $?; unset -x y 2>/dev/null; echo $?", `1
function
1
2
`, true},
	{"unset 'a[@]'", "a=(1 2); unset 'a[@]'; echo ${#a[@]}; declare -p a; declare -A m=([x]=1); unset 'm[@]'; echo ${#m[@]}; unset a m", `0
declare -a a=()
1
`, false},
	{"set", "set -- a b; echo $#; set c; echo $1; set --; echo $#; set -e +e; set - x y; echo $2; set -- -a; echo $1; set -o nosuch 2>/dev/null; echo $?; set -eZ 2>/dev/null; echo $? $-", `2
c
0
y
-a
2
2 hB
`, true},
	{"set -o listings", "set -o | grep -E '^(errexit|noglob|pipefail)'; set +o | grep -E 'errexit|braceexpand'; set -f; set +o | grep noglob; shopt -po noglob; shopt -qo noglob; echo $?", `errexit        	off
noglob         	off
pipefail       	off
set -o braceexpand
set +o errexit
set -o noglob
set -o noglob
0
`, true},
	{"shopt", "shopt nullglob; echo $?; shopt -s nullglob extglob; shopt nullglob; shopt -p nullglob; shopt -q nullglob nosuch 2>/dev/null; echo $?; shopt -u nullglob; shopt -q nullglob; echo $?; shopt -su x 2>/dev/null; echo $?; shopt -x 2>/dev/null; echo $?; shopt -s nosuch 2>&1; echo $?", `nullglob            	off
1
nullglob            	on
shopt -s nullglob
1
1
1
2
shopt: nosuch: invalid shell option name
1
`, true},
	{"pushd and popd", "cd /; pushd /usr; pushd /bin; dirs; pushd; pushd +2; pushd -0; dirs -p; dirs -v; popd +1; popd -0; popd; popd 2>&1; echo $?; dirs", `/usr /
/bin /usr /
/bin /usr /
/usr /bin /
/ /usr /bin
/bin / /usr
/bin
/
/usr
 0  /bin
 1  /
 2  /usr
/bin /usr
/bin
popd: directory stack empty
1
/bin
`, false},
	{"pushd -n", "cd /; pushd -n /usr; pwd; dirs; popd -n; dirs; pushd /usr >/dev/null; pushd /bin >/dev/null; popd -n +1; pwd; dirs -c; dirs", `/ /usr
/
/ /usr
/
/
/bin /
/bin
/bin
`, true},
	{"dirs options", `HOME=/usr; cd /usr/bin; pushd / >/dev/null; dirs; dirs -l; dirs +1; dirs -0; dirs -l +1; dirs +5 2>/dev/null; echo $?; dirs -v -l; echo "${DIRSTACK[@]}"`, `/ ~/bin
/ /usr/bin
~/bin
~/bin
/usr/bin
1
 0  /
 1  /usr/bin
/ /usr/bin
`, true},
	{"pushd errors", "cd /; pushd 2>&1; echo $?; pushd nosuch 2>&1; echo $?; pushd +3 2>&1; echo $?; popd +3 2>&1; echo $?; pushd a b 2>&1; echo $?; dirs", `pushd: no other directory
1
pushd: nosuch: No such file or directory
1
pushd: directory stack empty
1
popd: directory stack empty
1
pushd: too many arguments
1
/
`, true},
	{"cd options", "mkdir -p a/b; ln -s a/b l; cd l; pwd | sed 's|.*/||'; cd ..; ls -d a; cd -P l; pwd | sed 's|.*/||'; cd ..; pwd | sed 's|.*/||'; cd b; cd -L ..; pwd | sed 's|.*/||'; cd -Pe .; echo $?; cd -x 2>/dev/null; echo $?", `l
a
b
a
a
0
2
`, true},
	{"cd arguments", "cd /usr /bin 2>&1; echo $?; cd '' 2>&1; echo $?; cd nosuch 2>&1; echo $?; touch f; cd f 2>&1; echo $?; cd -- /usr; pwd; cd - ; cd -; unset OLDPWD; cd - 2>&1; echo $?; unset HOME; cd 2>&1; echo $?; HOME=/usr; cd; pwd", `cd: too many arguments
2
cd: null directory
1
cd: nosuch: No such file or directory
1
cd: f: Not a directory
1
/usr
DIR
/usr
cd: OLDPWD not set
1
cd: HOME not set
1
/usr
`, true},
	{"CDPATH", "mkdir -p p/x p/y x; CDPATH=p; cd x | sed 's|.*/p/|p/|'; cd ./x; pwd | sed 's|.*/||'; CDPATH=:/usr; cd bin; cd /; CDPATH=/usr cd lib; CDPATH=/nosuch; cd bin; pwd", `p/x
x
/usr/bin
/usr/lib
/usr/lib
`, true},
	{"cd to a parent", "mkdir a; cd nosuch/.. 2>/dev/null; echo $?; cd a/..; ls; cd a/../a; pwd | sed 's|.*/||'", `1
a
a
`, true},
	{"cd sets the variables", "cd /; cd usr; echo $PWD $OLDPWD; cd .; echo $PWD $OLDPWD; f() { local PWD=x; cd bin; echo $PWD; }; f; pwd", `/usr /
/usr /usr
/usr/bin
/usr/bin
`, true},
	{"cd in a removed directory", "mkdir gone; cd gone; rmdir ../gone; pwd >/dev/null; echo $?; pwd -P 2>/dev/null; echo $?; cd ..; ls", `0
1
`, true},
	{"pwd options", "mkdir a; ln -s a l; cd l; pwd -L | sed 's|.*/||'; pwd -P | sed 's|.*/||'; pwd -LP | sed 's|.*/||'; pwd x | sed 's|.*/||'; pwd -x 2>/dev/null; echo $?; set -P; cd ../l; set +P; pwd | sed 's|.*/||'", `l
a
a
l
2
a
`, true},
	{"umask modes", "umask 022; umask; umask -S; umask -p; umask -p -S; umask u=rwx,g=rx,o=; umask; umask g+w; umask; umask a-x; umask; umask u=g; umask; umask o=u,u+x; umask; umask =r; umask; umask +X 2>/dev/null; umask u+r-w; umask; umask -S 027; umask 08 2>/dev/null; echo $?; umask u=z 2>/dev/null; echo $?", `0022
u=rwx,g=rx,o=rx
umask 0022
umask -S u=rwx,g=rx,o=rx
0027
0007
0117
0117
0011
0333
0333
u=rwx,g=rx,o=
1
1
`, true},
	{"umask of programs", "umask 077; mkdir d; ls -ld d | cut -c1-10; >f; ls -l f | cut -c1-10; (umask 0; mkdir e; ls -ld e | cut -c1-10); mkdir g; ls -ld g | cut -c1-10; sh -c umask; umask 0; sh -c umask; umask 077 | cat; sh -c umask", `drwx------
-rw-------
drwxrwxrwx
drwx------
0077
0000
0000
`, true},
	{"getopts", `f() { local OPTIND o; while getopts ab:c o; do echo "$o $OPTARG $OPTIND"; done; shift $((OPTIND-1)); echo "$# $*"; }; f -a -b x -c y; f -abx -c; f -acb x -- -a; f a -b`, `a  2
b x 4
c  5
1 y
a  1
b x 2
c  3
0 
a  1
c  1
b x 3
1 -a
2 a -b
`, false},
	{"getopts errors", `f() { local OPTIND o; while getopts $1 o -x -b; do echo "$o [$OPTARG]"; done 2>/dev/null; }; f ab:; f :ab:; OPTERR=0; local OPTIND=1; getopts a o -x 2>&1; echo "$o"; unset OPTERR o`, `? []
? []
? [x]
: [b]
?
`, false},
	{"getopts without local", "OPTIND=1; while getopts ab o -ab -b; do echo $o $OPTIND; done; echo $? $o $OPTIND; OPTIND=1; getopts ab o -ab; getopts ab o -ab; echo $o; OPTIND=1; getopts ab o -ab; echo $o; OPTIND=1; getopts ab o -ab; echo $o; OPTIND=2; getopts ab o -a -b; echo $o; OPTIND=1", `a 1
b 2
b 3
0 ? 3
b
a
a
b
`, false},
	{"nested getopts", `inner() { local OPTIND o; while getopts xy o; do echo " $o"; done; }; outer() { local OPTIND o; while getopts abc o; do echo $o; for i in 1 2 3 4 5 6 7 8 9; do inner -yx -x; done | tail -1; inner -xy; for i in 1 2 3 4 5 6 7 8 9; do inner -xy z; inner -x -y z; done >/dev/null; done; echo $OPTIND; }; outer -abc -a z`, `a
 x
 x
 y
b
 x
 x
 y
c
 x
 x
 y
a
 x
 x
 y
3
`, false},
	{"getopts starts over", `f() { OPTIND=1; while getopts abc o; do echo $o; return; done; }; for i in 1 2 3 4 5 6 7 8 9; do f -abc; done; g() { while getopts ab o; do echo $o $OPTIND; (getopts ab p; echo "sub $p"); done; }; OPTIND=1; g -ab; g -ab; unset OPTIND; g -ab`, `a
a
a
a
a
a
a
a
a
a 1
sub b
b 2
sub ?
a 1
sub b
b 2
sub ?
`, true},
	{"getopts arguments", "getopts 2>/dev/null; echo $?; getopts a 2>/dev/null; echo $?; getopts -a a 2>/dev/null; echo $?; getopts a 1x -a 2>/dev/null; echo $?; getopts -- a o -a; echo $? $o; OPTIND=9; getopts a o -a; echo $? $o $OPTIND", `2
2
2
1
1 ?
1 ? 2
`, true},
	{"break and continue arguments", "for i in 1 2; do for j in 1 2; do echo $i$j; break 5; done; done; for i in 1 2; do (break 0) 2>/dev/null; echo $?; done; for i in 1 2 3; do break 0 2>/dev/null; echo no; done; echo $?; for i in 1 2; do break -- 1; done; echo $i; for i in 1 2; do for j in 1 2; do continue 2; echo no; done; done; echo $i$j", `11
0
0
1
1
21
`, true},
	{"exit arguments", "(exit 256); echo $?; (exit -1); echo $?; (exit 300); echo $?; (exit ' 7 '); echo $?; (exit -- 3); echo $?; (exit abc) 2>&1; echo $?; (exit 1x; echo yes) 2>/dev/null; (false; exit); echo $?", `0
255
44
7
3
exit: abc: numeric argument required
2
yes
1
`, true},
	{"return arguments", "f() { return $1; }; f 256; echo $?; f -1; echo $?; f abc 2>&1; echo $?; g() { return -- 4; }; g; echo $?; h() { return 1 2; echo no; }; (h; echo no) 2>/dev/null; k() { false; return; }; k; echo $?", `0
255
return: abc: numeric argument required
2
4
1
`, false},
	{"return outside of a function", "return 2>&1; echo $?; return 3 2>/dev/null; echo $?; echo 'return 5; echo no' > s; . ./s; echo $?", "return: can only `return' from a function or sourced script\n2\n2\n5\n", true},
	{"shift", "set -- a b c d; shift; echo $1; shift 2; echo $1; shift 5; echo $? $1; shift -1 2>/dev/null; echo $? $1; shift 0; echo $1; shift x 2>/dev/null; echo $?; shopt -s shift_verbose; shift 5 2>&1; shopt -u shift_verbose; set --; shift; echo $?", `b
d
1 d
1 d
d
2
shift: 5: shift count out of range
1
`, false},
	{"eval", `eval; echo $?; eval ''; echo $?; false; eval; echo $?; eval -- 'echo a' b; eval 'x=1;' 'echo $x'; eval 'echo a
echo b'; eval 'for i in 1 2; do echo $i; done | tail -1'; eval -x 2>/dev/null; echo $?; eval 'if' 2>/dev/null; echo $?; eval 'eval "echo \$x"'; eval '(exit 3)'; echo $?`, `0
0
0
a b
1
a
b
2
2
2
1
3
`, false},
	{"eval of the same code", `for i in 1 2 3 4 5 6 7 8 9; do eval 'echo $i $((i+1))'; done | tail -2; for i in 1 2 3; do eval "f$i() { echo f$i; }"; f$i; done; for i in 1 2; do eval 'g() { echo $1; }; g a$i'; done`, `8 9
9 10
f1
f2
f3
a1
a2
`, false},
	{"eval with aliases", `shopt -s expand_aliases; eval 'alias e="echo 1"'; eval 'e x'; eval 'alias e="echo 2"'; eval 'e x'; unalias e; alias e 2>/dev/null; echo $?`, `1 x
2 x
1
`, true},
	{"source", `echo 'echo "$# $1 $x"; x=2; return 4; echo no' > s; x=1; set -- p; . ./s a b; echo $? $# $x; source ./s; echo $?; . ./nosuch 2>/dev/null; echo $?; . 2>/dev/null; echo $?; . -x 2>/dev/null; echo $?; . -- ./s; echo $?; echo if > bad; . ./bad 2>/dev/null; echo $?; mkdir d; . ./d 2>/dev/null; echo $?`, `2 a 1
4 1 2
1 p 2
4
1
2
2
1 p 2
4
2
1
`, true},
	{"source finds files", "mkdir d; echo 'echo in d' > d/s; echo 'echo here' > s; PATH=$PWD/d:$PATH; . s; shopt -u sourcepath; . s; shopt -s sourcepath; cd d; rm s; cd ..; . s; echo 'echo $0 set $1; set -- q' > t; set -- a; . ./t b | cut -d' ' -f2-; . ./t >/dev/null; echo $1", `in d
here
here
set b
q
`, true},
	{"source reads the standard input", `echo 'echo hi; x=5' > s; . /dev/stdin < s; echo $x; echo 'echo piped' | . /dev/stdin; . /dev/fd/3 3< s; . /dev/stdin <<< 'echo a; echo b'; echo 'read y; echo "<$y>"' | . /dev/stdin`, `hi
5
piped
hi
a
b
<>
`, true},
	{"trap listings", `trap 'echo x' INT; trap "echo 'q'" TERM; trap '' HUP; trap 'echo err' ERR; trap; trap -p INT; trap -P INT; trap -p; trap - INT; trap -p INT; trap INT TERM 2>/dev/null; trap -p TERM; trap - HUP TERM ERR; trap`, `trap -- '' SIGHUP
trap -- 'echo x' SIGINT
trap -- 'echo '\''q'\''' SIGTERM
trap -- 'echo err' ERR
trap -- 'echo x' SIGINT
echo x
trap -- '' SIGHUP
trap -- 'echo x' SIGINT
trap -- 'echo '\''q'\''' SIGTERM
trap -- 'echo err' ERR
trap -- 'INT' SIGTERM
`, true},
	{"trap names", "trap 'echo x' int; trap -p SIGINT; trap - 2; trap -p; trap 'echo y' sigusr1; trap -p USR1; trap 'x' NOSUCH 2>&1; echo $?; trap -x 2>/dev/null; echo $?; trap 'echo bye' 0; trap -p EXIT; trap '' EXIT; trap 'echo only' EXIT", `trap -- 'echo x' SIGINT
trap -- 'echo y' SIGUSR1
trap: NOSUCH: invalid signal specification
1
2
trap -- 'echo bye' EXIT
only
`, true},
	{"trap -l", "trap -l | head -1", ` 1) SIGHUP	 2) SIGINT	 3) SIGQUIT	 4) SIGILL	 5) SIGTRAP
`, false},
	{"type", "fn() { :; }; type -t fn cd if ls nosuch; echo $?; type -a cd | head -1; type cd if fn | sed '/^[{}]/,$d'; type -p cd; type -P ls | sed 's|.*/||'; type -P nosuch; echo $?; type -f fn 2>/dev/null; echo $?; type nosuch 2>&1; type -x 2>/dev/null; echo $?; type; echo $?", `function
builtin
keyword
file
1
cd is a shell builtin
cd is a shell builtin
if is a shell keyword
fn is a function
fn () 
ls
1
1
type: nosuch: not found
2
0
`, false},
	{"command", "command -v cd ls if | sed 's|.*/||'; command -v nosuch; echo $?; command -V cd; command -V nosuch 2>&1; echo $?; cd() { echo mine; }; command cd /usr; pwd; unset -f cd; command -p ls /etc/hosts; command; echo $?; command -x 2>/dev/null; echo $?; command -- echo a; command nosuch 2>/dev/null; echo $?", `cd
ls
if
1
cd is a shell builtin
command: nosuch: not found
1
/usr
/etc/hosts
0
2
a
127
`, false},
	{"builtin and command with declarations", `f() { builtin local x=1; command local y=2; builtin declare z=3; echo $x $y $z; }; f; builtin export A=1; sh -c 'echo $A'; command export B='x y'; sh -c 'echo "$B"'; v='c=1 d=2'; builtin declare $v; echo $c $d; builtin readonly R=1; (R=2) 2>/dev/null; echo $?; echo [$x]`, `1 2 3
1
x y
1 2
1
[]
`, true},
	{"builtin", `builtin; echo $?; builtin echo a; builtin nosuch 2>/dev/null; echo $?; builtin ls 2>/dev/null; echo $?; builtin -- echo b; echo() { printf 'mine\n'; }; builtin echo c; echo d`, `0
a
1
1
b
c
mine
`, true},
	{"enable", "enable -n echo pwd; enable -n; type -t echo; enable echo pwd; type -t echo; enable -n; enable nosuch 2>/dev/null; echo $?; enable -x 2>/dev/null; echo $?; enable -s | head -3; enable -p | grep -c . | sed 's/[0-9]*/n/'", `enable -n echo
enable -n pwd
file
builtin
1
2
enable .
enable :
enable break
n
`, true},
	{"hash", `hash; hash -r; hash ls; hash -t ls | sed 's|.*/||'; type ls | sed 's|(.*/|(|'; hash -d ls; hash -t ls 2>/dev/null; echo $?; mkdir d; printf '#!/bin/sh\necho mine\n' > d/prog; chmod +x d/prog; hash -p $PWD/d/prog foo; foo; hash -t foo; hash -l | grep foo; type -t foo; hash nosuch 2>/dev/null; echo $?; hash -p /x 2>/dev/null; echo $?; hash -x 2>/dev/null; echo $?`, `hash: hash table empty
ls
ls is hashed (ls)
1
mine
DIR/d/prog
builtin hash -p DIR/d/prog foo
file
1
2
2
`, true},
	{"hash forgets when PATH changes", `mkdir a b; for d in a b; do printf "#!/bin/sh\necho $d\n" > $d/prog; chmod +x $d/prog; done; PATH=$PWD/a:$PATH; prog; prog; PATH=$PWD/b:$PATH; prog; type prog | sed 's|.*/\(.*/prog\)|\1|'; (PATH=/nosuch; type prog 2>/dev/null; echo $?); prog`, `a
a
b
b/prog)
1
b
`, true},
	{"exec options", `(exec -a name sh -c 'echo $0'); (exec -l sh -c 'echo $0'); export X=1; (exec -c /bin/sh -c 'echo "[$X]"'); (exec -ca n /bin/sh -c 'echo $0 "[$X]"'); (exec nosuch; echo no) 2>/dev/null; echo $?; shopt -s execfail; exec nosuch 2>/dev/null; echo $?; (exec nosuch; echo no) 2>/dev/null; echo $?; exec -x 2>/dev/null; echo $?; (exec -a x) ; echo $?; exec 3>f; echo a >&3; cat f`, `name
-sh
[]
n []
127
127
127
2
0
a
`, true},
	{"aliases with more than a command", `shopt -s expand_aliases
alias p='echo a | cat'
p -n
alias q='X=1 env'
q | grep ^X=
alias r='echo x >f'
r y; cat f
alias s='echo 1; echo 2'
s 3
alias t='! true'
t; echo $?
alias w='if true; then echo yes; fi'
w
alias c='echo a # b'
c d`, `     1	a
X=1
x y
1
2 3
1
yes
a
`, true},
	{"nested aliases", `shopt -s expand_aliases
alias a1='a2 x' a2='echo'
a1 y
alias ls='echo ls -F'
ls z
alias l='ls ' w='W '
l w w
alias zzsudo='echo '
zzsudo ls ls
alias e=''
e echo empty
'ls' /etc/hosts; \ls /etc/hosts`, `x y
ls -F z
ls -F W W
echo ls -F ls
empty
/etc/hosts
/etc/hosts
`, true},
	{"alias listings", `shopt -s expand_aliases; alias b="it's" a='x y'; alias; alias b; alias -p; alias nosuch 2>/dev/null; echo $?; unalias a; alias; unalias nosuch 2>/dev/null; echo $?; unalias 2>/dev/null; echo $?; unalias -a; alias; echo $?; alias 'x$y=1' 2>/dev/null; echo $?; alias -x 2>/dev/null; echo $?`, `alias a='x y'
alias b='it'\''s'
alias b='it'\''s'
alias a='x y'
alias b='it'\''s'
1
alias b='it'\''s'
1
2
0
1
2
`, true},
	{"let", "let; echo $?; let 0; echo $?; let 1; echo $?; let 'x = 3' y=x*2 z=y-6; echo $? $x $y $z; let x++ x+=2; echo $x; let '1 +' 2>/dev/null; echo $?; let -- 5; echo $?", `1
1
0
1 3 6 0
6
1
0
`, false},
	{"test integers", "[ 1 -eq a ] 2>/dev/null; echo $?; [ '' -eq 0 ] 2>/dev/null; echo $?; [ ' 3 ' -gt -2 ]; echo $?; [ +5 -eq 5 ]; echo $?; [ 99999999999999999999 -gt 1 ] 2>/dev/null; echo $?; [ -t x ] 2>/dev/null; echo $?; [[ '' -eq 0 ]]; echo $?; test 1 -eq 1 -a '' -lt 1 2>/dev/null; echo $?", `2
2
0
0
2
2
0
2
`, false},
	{"help", "help nosuch 2>/dev/null; echo $?; help -s cd; help -d cd; help -x 2>/dev/null; echo $?", `1
cd: cd [-L|[-P [-e]]] [-@] [dir]
cd - Change the shell working directory.
2
`, true},
	{"times", "times | wc -l | tr -d ' '; times | grep -c '^[0-9]*m[0-9.]*s [0-9]*m[0-9.]*s$'", `2
2
`, true},
	{"logout and caller", "logout 2>/dev/null; echo $?; suspend 2>/dev/null; echo $?; echo 'f() { caller 0; caller; caller 1; echo $?; caller x 2>/dev/null; echo $?; }; f' > s; bash=1; . ./s | sed 's/ main / x /'", `1
1
1 source ./s
1 ./s
1 x main
0
2
`, true},
	{"too many arguments", `(exit 1 2) 2>&1
exit 1 2 2>/dev/null; echo no
echo $?
f() { return 1 2; echo no; }
f 2>/dev/null; echo no
echo $?
for i in 1 2; do break 1 2; echo no; done 2>/dev/null; echo no
echo $? $i
shift 1 2 2>/dev/null; echo no
echo $?`, `exit: too many arguments
2
2
2 1
2
`, true},
	{"exec fails", "(shopt -s execfail; exec nosuch 2>/dev/null; echo no); echo $?", `127
`, true},
	{"arguments with effects are evaluated once", `i=0; printf '%s %d\n' $((i++)) 0x10; echo "$i $_"; printf '%s-%s\n' $((i++)) $nope; echo $i; echo $((i++)) ${nope[@]} "$i"; echo -e $((i++)) 'a\tb'; echo -$((i++)) "$i"; declare -A m=([k]=v); echo $((i++)) ${m[@]}; echo $i`, `0 16
1 0x10
1-
2
2 3
3 a	b
-4 5
5 v
6
`, false},
	{"-v with keys which hold quotes", `declare -A m; m["it's"]=1; k="it's"; [[ -v m["it's"] ]]; echo $?; [[ -v m[$k] ]]; echo $?; [ -v 'm[$k]' ]; echo $?; [[ -v m['$k'] ]]; echo $?; unset 'm[$k]'; echo ${#m[@]}`, `0
0
0
1
0
`, false},
	{"-v with @ is a key of an associative array", `declare -A m=([x]=1); [[ -v m[@] ]]; echo $?; [ -v 'm[*]' ]; echo $?; m[@]=2; [[ -v m[@] ]]; echo $?; a=(1); [[ -v a[@] ]]; echo $?`, `1
1
0
0
`, false},
	{"declarations are expanded before their redirections", `echo 1 2 >f; declare -a a=($(cat f)) >f; echo ${#a[@]}; { declare -Z x=$(echo hi >&2) 2>/dev/null; } 2>&1; echo $?; f() { local y=1 z=$(echo err >&2; echo z) 2>/dev/null; echo $y $z; }; { f; } 2>&1`, `2
hi
2
err
1 z
`, false},
	{"declare with an element", `export d[1] 2>/dev/null; echo $?; readonly 'e[1]' 2>/dev/null; echo $?; declare a[1] 'b[1]'; declare -p a b; declare -A m; k=x; declare m[$k]=1 'm[$k]+=2'; declare -p m`, `1
1
declare -a a
declare -a b
declare -A m=([x]="12" )
`, false},
	{"declare with a read-only variable", `f() { local -r r=1; g; echo $r; }; g() { local r=2; echo "$r $?"; }; f; h() { local -r s=1; declare -i s; echo $?; declare +r s; echo $?; declare -x s; echo $?; declare -p s; } 2>/dev/null; h`, `2 0
1
1
1
0
declare -rx s="1"
`, false},
	{"namerefs to elements with an expansion", `declare -A m=([a]=1); f() { declare -n r='m[$k]'; k=a; echo $r; r=5; k=b; r+=x; }; f; echo "${m[a]} ${m[b]}"`, `1
5 x
`, false},
	{"getopts with invalid arguments", `OPTIND=1; getopts a x-y -a -a 2>/dev/null; echo $? $OPTIND; getopts a o -a -a; echo $? $o $OPTIND; OPTIND=1; getopts é o -é; [ "$o" = $'\303' ]; echo $? $OPTIND; OPTIND=1; getopts -- a o -a; echo $? $o; getopts -x a o 2>/dev/null; echo $?; getopts a 2>/dev/null; echo $?`, `1 2
0 a 3
0 1
0 a
2
2
`, false},
	{"exit within a function of a subshell", `f() { local x=1; exit 3; }; (trap 'echo "bye $x $?"' EXIT; f); echo $?; y=$(trap 'echo "cs $x"' EXIT; f); echo "$y $?"; { trap 'echo "pipe $x"' EXIT; f; } | cat; (trap 'echo "bg $x"' EXIT; f) & wait $!; echo $?`, `bye 1 3
3
cs 1 3
pipe 1
bg 1
3
`, false},
	{"PIPESTATUS with redirections", `false >/dev/null; echo "${PIPESTATUS[@]}"; x=$(exit 4) >/dev/null; echo "${PIPESTATUS[@]}"; { false | true; } >/dev/null; echo "${PIPESTATUS[@]}"; { cat </nonexist; } 2>/dev/null; echo "${PIPESTATUS[@]}"; (exit 5) >/dev/null; echo "${PIPESTATUS[@]}"; declare y=$(false) >/dev/null; echo "${PIPESTATUS[@]}"`, `1
4
1 0
1
5
0
`, false},
	{"aliases for several commands with redirections", `shopt -s expand_aliases
alias zza='echo $LINENO; echo' zzif='if true; then echo y; fi'
zza a
zza b >f
cat f
zzif >f; cat f`, `3
a
4
b
y
`, true},
	{"aliases in substitutions on the same line", `shopt -s expand_aliases; alias e=echo; echo $(e a) "$(e b $(e c))" ` + "`e d`" + ` ${ e f; } $(( $(e 1) + 1 )); cat <(e g)
f() { echo $(e h) ` + "`e i`" + `; }; unalias e; f 2>/dev/null; alias e='echo 2'; f`, `a b c d f 2
g

2 h 2 i
`, true},
	{"aliases are expanded once in substitutions", `shopt -s expand_aliases
alias ls='echo ls' b='for i in 1 2; do' p='echo $(q)' q='echo Q' w='echo ' q2=two l='echo $LINENO'
echo $(ls) ` + "`ls` `b echo $i; done`" + ` $(p) $(w q2)
echo $(l
l)
echo $(alias n=echo
n b)`, `ls ls 1 2 Q two
4 5
b
`, true},
	{"unused operands aren't expanded", `unset y; x=1 i=0 a=(1); : ${x:-$((i++))} ${x-$((i++))} ${y+$((i++))} ${y:+$((i++))} ${x:?$((i++))} ${x:=$((i++))} ${a[@]:?$((i++))} "${a[@]=$((i++))}"; echo $i; unset y; : ${y:-$((i++))} ${y=$((i++))} ${x+$((i++))}; echo $i $y`, `0
3 1
`, false},
	{"an alias with itself in a substitution", `shopt -s expand_aliases
alias p='echo $(p)'
p >/dev/null 2>&1; echo $?`, `1
`, true},
}

func TestBuiltins(t *testing.T) {
	t.Parallel()
	run := func(t *testing.T, in, want string) {
		t.Helper()
		skipIfUnsupported(t, in)
		var stdout, stderr concBuffer
		dir := t.TempDir()
		r, err := interp.New(interp.Dir(dir), interp.StdIO(nil, &stdout, &stderr))
		if err != nil {
			t.Fatal(err)
		}
		if err := r.RunScript(context.Background(), strings.NewReader(in), "", func(err error) { t.Error(err) }); err != nil {
			fmt.Fprint(&stdout, err)
		}
		if got := strings.ReplaceAll(stdout.String(), dir, "DIR"); got != want {
			t.Errorf("wrong output in %q:\nwant: %q\ngot:  %q\nstderr: %s", in, want, got, &stderr)
		}
	}
	for _, test := range builtinTests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			run(t, test.in, test.want)
			if !test.once {
				const n = 8
				run(t, "w_() {\n"+test.in+"\n}\nfor i_ in {1.."+fmt.Sprint(n)+"}; do w_; done", strings.Repeat(test.want, n))
			}
		})
	}
}
