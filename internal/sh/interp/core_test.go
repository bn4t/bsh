package interp_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/bn4t/bsh/internal/sh/expand"
	"github.com/bn4t/bsh/internal/sh/interp"
)

// coreTests are scripts whose output is that of Bash 5.3. Many repeat their
// commands, as code which runs often is compiled and must behave the same.
var coreTests = []struct{ name, in, want string }{
	{
		"a global stays intact after a subshell used a function's local",
		`x=global; f() { local x=$1; y=$x; z=$(for j in {1..9}; do k=$x; done; echo $k); }; for n in {1..12}; do f $n; echo $x $z; done | tail -1`,
		"global 12\n",
	},
	{
		"unquoted expansions keep empty fields between separators",
		`p() { echo -n "$#:"; printf '<%s>' "$@"; echo; }; IFS=:; a=1:2::3; b=:q:; c=': x : : y'; p $a; p $b; set -- $a; echo $#; for i in {1..8}; do set -- $a; done; echo $#; IFS=': '; p $c`,
		"4:<1><2><><3>\n2:<><q>\n4\n4\n4:<><x><><y>\n",
	},
	{
		"an output file is only truncated after the arguments are expanded",
		`printf 'b\na\n' >f; echo "$(sort f)" >f; cat f; i=0; echo $((i++)) >f$((i++)); ls f?; for i in {1..8}; do echo "$(cat f)$i" >f; done; cat f`,
		"a\nb\nf1\na\nb12345678\n",
	},
	{
		"standard error of a command substitution isn't redirected",
		`{ echo "$(echo err >&2)" 2>/dev/null; } 2>&1`,
		"err\n\n",
	},
	{
		"&& and || within [[ ]] skip the right side",
		`i=0; [[ a == b && $((i++)) -eq 0 ]]; [[ a == a || $((i++)) -eq 0 ]]; echo $i; for j in {1..9}; do [[ $j == x && $((i++)) -eq 0 ]]; done; echo $i`,
		"0\n0\n",
	},
	{
		"local and declare expand all values first",
		`a=0; f() { local a=1 b=$a; echo $a $b; }; for i in {1..6}; do f; done; x=1; declare x=5 y=$x; echo $x $y`,
		"1 0\n1 0\n1 0\n1 0\n1 0\n1 0\n5 1\n",
	},
	{
		"namerefs to array elements",
		`a=(1 2 3); declare -n r=a[1]; echo $r; r=x; echo ${a[@]}; f() { local -n e=$1; e+=y; echo $e; }; f a[1]; f a[1]; echo ${a[1]}`,
		"2\n1 x 3\nxy\nxyy\nxyy\n",
	},
	{
		"-v follows a nameref",
		`declare -n r=nosuch; [[ -v r ]]; echo $?; nosuch=1; [[ -v r ]]; echo $?`,
		"1\n0\n",
	},
	{
		"export -n doesn't create a nameref",
		`x=1; export x; export -n x; x=2; echo $x; declare -p x; sh -c 'echo [$x]'`,
		"2\ndeclare -- x=\"2\"\n[]\n",
	},
	{
		"exported functions",
		`f() { echo "in f: $1"; }; export -f f; env | grep -c '^BASH_FUNC_f%%=() {'; export -nf f; env | grep -c '^BASH_FUNC_f'; export -f f; (unset -f f; env | grep -c '^BASH_FUNC_f'); f() { echo changed; }; env | grep -A2 '^BASH_FUNC_f' | grep -c changed`,
		"1\n0\n0\n1\n",
	},
	{
		"declaring an element of an array",
		`declare "a[2]=x"; declare -p a; declare -a "b=(x y)"; declare -p b`,
		"declare -a a=([2]=\"x\")\ndeclare -a b=([0]=\"x\" [1]=\"y\")\n",
	},
	{
		"flags of readonly variables",
		`declare -r r=1; declare +r r 2>/dev/null; echo $?; declare -x r; declare -p r`,
		"1\ndeclare -rx r=\"1\"\n",
	},
	{
		"attributes convert all kinds of assignments",
		`declare -ia a; a=(1+1); a[0]+=5; echo ${a[@]}; declare -i i; read i <<<1+2; echo $i; printf -v i 2*4; echo $i; for i in 3+3; do echo $i; done; declare -u u; echo ${u:=abc}`,
		"7\n3\n8\n6\nABC\n",
	},
	{
		"read into an array sets its first element",
		`a=(1 2 3); read a <<<x; declare -p a`,
		"declare -a a=([0]=\"x\" [1]=\"2\" [2]=\"3\")\n",
	},
	{
		"a local variable hides a caller's readonly one",
		`g() { local x=2; echo $x; }; f() { local -r x=1; g; echo $x; }; f`,
		"2\n1\n",
	},
	{
		"appending to integer variables",
		`f() { local -i n=1 m; n=5; n+=3; m+=2; echo $n $m; n="2+3"; echo $n; }; for i in {1..6}; do f; done | tail -2; declare -i g=0; for i in {1..9}; do g+=i; g+=1; done; echo $g`,
		"8 2\n5\n54\n",
	},
	{
		"the last argument of the previous command",
		`echo a b; echo $_; x=1; echo "[$_]"; : c; for i in {1..7}; do echo $i >/dev/null; done; echo $_; f() { echo q; }; f arg; echo $_; for i in {1..8}; do echo a $i; declare -g y=$i; z=$_; for j in 1; do continue; done; w=$_; while :; do break 1; done; echo $z $w $_; done | tail -1`,
		"a b\nb\n[]\n7\nq\narg\ny=8 continue 1\n",
	},
	{
		"arguments of break and continue",
		`for i in 1 2; do break 0; echo no; done 2>/dev/null; echo $?; for i in 1 2; do break abc; done 2>/dev/null; echo not reached`,
		"1\nexit status 2",
	},
	{
		"arguments of return",
		`f() { return 1 2; echo no; }; f 2>/dev/null; echo $?; g() { return " 3 "; }; g; echo $?; return 2>/dev/null; echo $?`,
		"exit status 2",
	},
	{
		"FUNCNEST limits recursion",
		`FUNCNEST=5; n=0; f() { ((n++)); f; }
f 2>/dev/null
echo $n`,
		"5\n",
	},
	{
		"deep recursion",
		`f() { (($1 == 0)) && { echo deep; return; }; f $(($1 - 1)); }; f 4000`,
		"deep\n",
	},
	{
		"command substitutions don't inherit errexit",
		`set -e; x=$(false; echo on); echo $x; shopt -s inherit_errexit; y=$(false; echo on) || :; echo "[$y]"; z=$(false; echo on); echo not reached`,
		"on\n[on]\nexit status 1",
	},
	{
		"conditions ignore errexit within subshells and functions",
		`set -e; if (false; echo a); then echo b; fi; g() { false; echo c; }; ! g; ! (false; echo d); (! true; echo e); (g) || echo f; (false; echo g) && echo h`,
		"a\nb\nc\nd\ne\nc\ng\nh\n",
	},
	{
		"PIPESTATUS after compound commands",
		`false | true; [[ a == b ]]; echo ${PIPESTATUS[@]}; false | true; (exit 3); echo ${PIPESTATUS[@]}; false | true; ((0)); echo ${PIPESTATUS[@]}`,
		"1\n3\n1\n",
	},
	{
		"a missing file in $(<file)",
		`x=$(<nosuch) 2>/dev/null; echo $? "[$x]"; { echo "a$(<nosuch)b"; } 2>/dev/null; echo $?`,
		"1 []\nab\n0\n",
	},
	{
		"a syntax error in eval",
		`eval '(' 2>/dev/null; echo $?`,
		"2\n",
	},
	{
		"the DEBUG trap of loops",
		`n=0; trap '((n++))' DEBUG; for ((i = 0; i < 20; i++)); do x=$i; done; trap - DEBUG; echo $n`,
		"63\n",
	},
	{
		"the DEBUG trap in functions",
		`f() { :; }; n=0; trap '((n++))' DEBUG; f; f; trap - DEBUG; echo $n; set -T; n=0; trap '((n++))' DEBUG; f; trap - DEBUG; echo $n`,
		"3\n4\n",
	},
	{
		"extdebug skips commands",
		`shopt -s extdebug; trap '[[ $BASH_COMMAND != "echo skip" ]]' DEBUG; echo a; echo skip; echo b`,
		"a\nb\n",
	},
	{
		"the line number in traps",
		`trap 'echo err $LINENO' ERR
false
f() {
	true
	false
}
f`,
		"err 2\nerr 7\nexit status 1",
	},
	{
		"the RETURN trap after sourcing a file",
		`echo 'echo in' >s; trap 'echo returned' RETURN; . ./s; f() { :; }; f; set -T; f`,
		"in\nreturned\nreturned\n",
	},
	{
		"the EXIT trap of a pipeline element",
		`{ trap 'echo bye' EXIT; echo a; } | cat; (trap 'echo sub' EXIT; echo b) | cat`,
		"a\nbye\nb\nsub\n",
	},
	{
		"arrays in loops and functions",
		`f() { local a=("$@" x) b=() c; a+=("y z"); b=("${a[@]}"); a[0]=q; c=("${b[@]}" "${a[0]}"); echo "${#a[@]} ${#b[@]} ${c[0]} ${c[-1]}"; }; for i in {1..6}; do f 1 "2 3"; done | tail -1; a=("" x); for i in {1..8}; do echo "${a[@]}"; a=("${a[@]}" $i); done | tail -1`,
		"4 4 1 q\n x 1 2 3 4 5 6 7\n",
	},
	{
		"associative arrays in functions",
		`f() { local -A m=([a]=1 ["b c"]=2 [$1]=3); echo "${m[a]} ${m[b c]} ${m[$1]} ${#m[@]}"; m+=([a]=4 [z]=5); echo ${m[a]} ${#m[@]}; m=([n]=1); echo ${#m[@]}; }; for i in {1..6}; do f a; f k; done | tail -6`,
		"3 2 3 2\n4 3\n1\n1 2 3 3\n4 4\n1\n",
	},
	{
		"namerefs in functions",
		`f() { local -n r=$1; r=$2; r+=x; local v=inner; echo $r; }; g() { local -n a=$1; a+=("$2"); echo ${#a[@]} "${a[@]}"; }; v=0; w=5; b=(1); for i in {1..6}; do f v $i; f w $i; g b $i; done | tail -3; f v 9; echo $v $w`,
		"inner\n6x\n7 1 1 2 3 4 5 6\ninner\n9x 5\n",
	},
	{
		"a loop over names with a nameref",
		`f() { local -n r=$1; for r in a b; do echo $r; done; }; a=1 b=2; for i in {1..6}; do f a; done | tail -2; echo $a $b`,
		"1\n2\n1 2\n",
	},
	{
		"set and shift in functions",
		`f() { set -- "$@" x "y z"; echo $# "$4"; shift 2; echo $1; shift $#; echo $#; set -- -a; echo $1; shift 5; echo $? $#; }; for i in {1..6}; do f 1 2; done | tail -5`,
		"4 y z\nx\n0\n-a\n1 1\n",
	},
	{
		"eval runs the same code with other values",
		`for i in {1..9}; do eval 'x=$i; f() { echo $1$x; }'; f a; eval "y$i=$x"; done | tail -1; for i in 1 2 3; do eval 'eval "z=\$((i * 2))"'; done; echo $z`,
		"a9\n6\n",
	},
	{
		"subshells don't modify their parent",
		`a=(1 2 3); declare -A m=([k]=v); s=1; for i in {1..8}; do (a[1]=x; a+=(y); m[k]=w; m[n]=1; s=2; (a[0]=z; unset 's' 'm[k]'; echo ${a[@]} ${#m[@]} ${s-u}); echo ${a[@]} ${m[k]} $s); echo ${a[@]} ${#m[@]} $s; done | tail -3`,
		"z x 3 y 1 u\n1 x 3 y w 2\n1 2 3 1 1\n",
	},
	{
		"the environment of commands in a subshell",
		`export E=1; (E=2; export F=3; sh -c 'echo $E $F'; (unset E; F=4; sh -c 'echo ${E-u} $F'); sh -c 'echo $E $F'); sh -c 'echo $E ${F-u}'`,
		"2 3\nu 4\n2 3\n1 u\n",
	},
	{
		"xtrace",
		`exec 2>&1; PS4='+$i '; i=1; set -x; x=a y="b c"; echo "$y" $(echo sub); [[ $x == a* && -n $y ]]; ((i++)); for ((j = 0; j < 1; j++)); do :; done; declare z=1; w+=2; x=1 true; set +x`,
		"+1 x=a\n+1 y='b c'\n++1 echo sub\n+1 echo 'b c' sub\nb c sub\n+1 [[ a == a* ]]\n+1 [[ -n b c ]]\n+1 (( i++ ))\n+2 (( j = 0 ))\n+2 (( j < 1 ))\n+2 :\n+2 (( j++ ))\n+2 (( j < 1 ))\n+2 declare z=1\n+2 w+=2\n+2 x=1\n+2 true\n+2 set +x\n",
	},
	{
		"xtrace of commands with redirections",
		`exec 2>&1; set -x; echo hidden 2>/dev/null >&2; { set +x; } 2>/dev/null; exec 5>trace; BASH_XTRACEFD=5; set -x; echo a; set +x; cat trace`,
		"+ echo hidden\na\n+ echo a\n+ set +x\n",
	},
	{
		"getopts in functions called repeatedly",
		`f() { local OPTIND o n=0; while getopts "ab:c" o && ((n++ < 9)); do echo -n "$o$OPTARG "; done; shift $((OPTIND - 1)); echo "$@"; }; for i in 1 2 3; do f -a -b x y; f -ab z -- -q; f -bq -ca; f y -a; done`,
		"a bx y\na bz -q\nbq c a \ny -a\na bx y\na bz -q\nbq c a \ny -a\na bx y\na bz -q\nbq c a \ny -a\n",
	},
	{
		"getopts in functions calling others",
		`g() { local OPTIND=1 o; while getopts ab o; do echo -n "<$o>"; done; }; f() { local OPTIND o n=0; while getopts ab o && ((n++ < 9)); do echo -n "$o "; [ $o = b ] && g -ba; done; echo; }; for i in {1..6}; do f -a -b -a; f -ab -a; done | tail -2`,
		"a b <b><a>a \na b <b><a>a \n",
	},
	{
		"assigning OPTIND restarts getopts",
		`set -- -ab; getopts ab o; OPTIND=1; getopts ab o; echo $o; (getopts ab o; echo $o); f() { getopts ab o; echo $o $OPTIND; }; OPTIND=1 f -b; unset OPTIND; f -ab; f -ab; f -ab; echo $?`,
		"a\nb\nb 2\na 1\nb 2\n? 2\n0\n",
	},
	{
		"getopts errors",
		`exec 2>&1; f() { OPTIND=1; getopts "$@"; echo "$? $o [${OPTARG-unset}] $OPTIND"; }; OPTERR=0; f a: o -a; f a o -x; f a o --a; f a o -- x; f a: o -a ""; f :a: o -a; f :a o -x; OPTIND=9; getopts a o -a; echo $OPTIND; readonly ro; OPTIND=1; getopts a ro -a 2>/dev/null; echo $?`,
		"0 ? [unset] 2\n0 ? [unset] 2\n0 ? [unset] 1\n1 ? [unset] 2\n0 a [] 3\n0 : [a] 2\n0 ? [x] 2\n2\n2\n",
	},
	{
		"subshells and command substitutions share compiled code",
		`f() { echo "f$1$v"; }; v=1; for i in {1..9}; do x=$(f() { echo "g$1$v"; }; v=2; f $i); y=$(f $i); z=$(unset -f f; [[ $(type -t f) == function ]]; echo $?); echo $x $y $z $v; [ $i = 7 ] && f() { echo "h$1$v"; }; done | tail -3`,
		"g72 f71 1 1\ng82 h81 1 1\ng92 h91 1 1\n",
	},
	{
		"functions which loop called by command substitutions",
		`f() { local a=$1 s=0 i; for ((i = 0; i <= a; i++)); do ((s += i)); done; echo $s; }; s=out; i=9; for n in {1..9}; do x=$(f $n); y=$(s=sub; i=q; x=$(f $n); echo $x $s $i); done; echo $x $y $s $i`,
		"45 45 sub q out 9\n",
	},
	{
		"subshells in loops ignore break",
		`for i in {1..8}; do (break; echo $i); (exit $i); s=$?; x=$(continue; echo no); done; echo $i $s "[$x]"`,
		"1\n2\n3\n4\n5\n6\n7\n8\n8 8 []\n",
	},
	{
		"errors and exits within compiled subshells",
		`for i in {1..8}; do (set -u; echo $nosuch; echo no) 2>/dev/null; a=$?; (trap 'echo bye' EXIT; exit 3); b=$?; x=$(set -e; false; echo no); c=$?; done | tail -1; for i in {1..8}; do (set -u; echo $nosuch) 2>/dev/null; a=$?; x=$(set -e; false; echo no); done; echo $a $? "[$x]"`,
		"bye\n1 1 []\n",
	},
	{
		"printing arrays changed by subshells",
		`a=(1 2); for i in {1..8}; do x=$(a+=($i); b=(z "${a[@]}"); echo ${#b[@]} ${a[@]}); a[0]=$i; done; echo $x ${#a[@]} ${b-u}`,
		"4 7 2 8 2 u\n",
	},
	{
		"default values of parameters in functions",
		`set -u; p() { printf '<%s>' "$@"; echo; }; f() { local a=${1:-} b=${2-x} c=${3:+y}; p "$a" "$b" "$c" ${1-} "${1-}" ${2:-d} ${2+s} ${3:-$#} "${nosuch:-$a$b}" ${nosuch:-u v}; }; for i in {1..6}; do f; f ""; f 1 2 3; f "a b" ""; done | tail -4`,
		"<><x><><><d><0><x><u><v>\n<><x><><><d><1><x><u><v>\n<1><2><y><1><1><2><s><3><12><u><v>\n<a b><><><a><b><a b><d><s><2><a b><u><v>\n",
	},
	{
		"trimming and changing case in loops",
		`s="  ab c  "; x=hELLO; q='a*b'; for i in {1..8}; do t="${s#"${s%%[![:space:]]*}"}"; t="${t%"${t##*[![:space:]]}"}"; r="[$t] ${x^} ${x,} ${q#$q} ${q%"$q"}."; done; echo "$r"`,
		"[ab c] HELLO hELLO  .\n",
	},
	{
		"loops over the parameters in functions",
		`f() { local n; for n in "$@"; do echo -n "$n,"; [ "$n" = b ] && set -- z; done; echo $#; for n in $1 "$2" x$1 {1..3}; do echo -n "$n,"; done; echo; }; for i in {1..6}; do f a b c; f "a b" ""; done | tail -4`,
		"a,b,c,1\nz,,xz,1,2,3,\na b,,2\na,b,,xa,b,1,2,3,\n",
	},
	{
		"case with a tilde in a pattern",
		`for i in {1..8}; do for c in a '~' Z; do case $c in [a-z.]) echo l;; ["~"]) echo t;; *) echo o;; esac; done; done | tail -3`,
		"l\nt\no\n",
	},
	{
		"the environment of pipelines and background jobs",
		`export E=1 F=2; f() { local E=l; { echo $E ${F-u}; E=3; unset F; sh -c 'echo $E ${F-u}'; } | cat; (sleep 0.01; echo "$E $*") & wait; }; for i in {1..6}; do f $i "a b"; done | tail -3; sh -c 'echo $E $F'`,
		"l 2\n3 u\nl 6 a b\n1 2\n",
	},
	{
		"positional parameters of functions called by compiled code",
		`f() { [ $1 = 0 ] && { echo "$@"; return; }; f $(($1 - 1)) "$@"; echo "$#:$*"; }; g() { shift; f 2 "$@"; set -- z "$@"; f 1 "$@"; for a; do echo -n $a; done; a=("$@"); f 1; echo ${a[@]}; }; for i in {1..6}; do g $i x y; done | tail -9`,
		"z x y\n0 1 2 x y\n4:1 2 x y\n3:2 x y\n0 1 z x y\n4:1 z x y\nzxy0 1\n1:1\nz x y\n",
	},
	{
		"a local variable starts with the value given before the call",
		`k() { local x; echo "k${x-u}"; }; g() { local x; echo "g${x-u}"; k; }; e() { f() { local x; echo "[${x-u}]"; x=5; g; local x; echo $x; }; x=1 f; f; f() { local x+=5; echo $x; }; x=1 f; f() { local -i x; x+=5; echo $x; }; x=1 f; f() { unset x; local x; echo "${x-u}"; }; x=1 f; f() { x=6 eval 'local x; echo $x; g'; echo ${x-u}; }; f; (x=7 g); }; x=0; for i in {1..6}; do e; done | tail -19; echo $x`,
		"g7\nk7\n[1]\ng5\nku\n5\n[u]\ngu\nku\n5\n15\n6\nu\n6\ng6\nku\n0\ng7\nk7\n0\n",
	},
	{
		"the length of a variable declared without a value",
		`f() { local a b=; local -i c; declare -a d; echo ${#a[@]} ${#b[@]} ${#c[*]} ${#d[@]} ${#a}; for ((j=0; j<${#a[@]}; j++)); do echo no; done; a[3]=x; echo ${#a[@]}; }; for i in {1..6}; do f; done | tail -2`,
		"0 1 0 0 0\n1\n",
	},
	{
		"comparisons with constant numbers",
		`for i in 1 08 010 -3 x " 4 " 9223372036854775807 0x10 +5; do for t in '[ "$i" -lt 5 ]' '[[ $i -lt 5 ]]' '[ "$i" -eq 010 ]' '[[ $i -eq 010 ]]' '[ $i -ge -3 ]' '[[ $i -gt "4" ]]' '[ 5 -ne $i ]' '[[ $i -le 0x10 ]]' '[ "$i" -lt x ]' '[[ $i -lt "" ]]'; do eval "f() { $t; }"; for j in {1..6}; do f 2>/dev/null; r=$?; done; echo -n $r; done; echo " $i"; done`,
		"0011010021 1\n1111010121 08\n1100000021 010\n0011010020 -3\n2021212021 x\n0011010021  4 \n1111000121 9223372036854775807\n2121202021 0x10\n1111001021 +5\n",
	},
}

func TestCore(t *testing.T) {
	t.Parallel()
	for _, test := range coreTests {
		t.Run(test.name, func(t *testing.T) {
			skipIfUnsupported(t, test.in)
			t.Parallel()
			dir := t.TempDir()
			var stdout, stderr concBuffer
			r, err := interp.New(interp.Dir(dir), interp.StdIO(nil, &stdout, &stderr))
			if err != nil {
				t.Fatal(err)
			}
			if err := r.Run(context.Background(), parse(t, nil, test.in)); err != nil {
				fmt.Fprint(&stdout, err)
			}
			got := strings.ReplaceAll(stdout.String(), dir, "/dir")
			if got != test.want {
				t.Errorf("wrong output in %q:\nwant: %q\ngot:  %q\nstderr: %s", test.in, test.want, got, &stderr)
			}
		})
	}
}

// TestImportFuncs checks that functions which Bash exported can be called, and
// that others are reported.
func TestImportFuncs(t *testing.T) {
	t.Parallel()
	var out concBuffer
	r, err := interp.New(interp.StdIO(nil, &out, &out), interp.Env(expand.ListEnviron(
		"BASH_FUNC_f%%=() {  echo \"imported $1\"\n}", "BASH_FUNC_bad%%=() { :; }; echo injected", "BASH_FUNC_x y%%=() { :; }")))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background(), parse(t, nil, "f a; f() { echo own; }; f; type bad >/dev/null 2>&1 || echo none")); err != nil {
		t.Fatal(err)
	}
	want := "error importing function definition for `bad'\n" +
		"error importing function definition for `x y'\n" +
		"imported a\nown\nnone\n"
	if got := out.String(); got != want {
		t.Errorf("want %q, got %q", want, got)
	}
}
