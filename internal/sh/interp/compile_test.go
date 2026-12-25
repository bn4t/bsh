// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/bn4t/bsh/internal/sh/interp"
)

// These commands run often enough to be compiled. The output is Bash's.
var compiledTests = []struct{ in, want string }{
	{
		`n=; for i in {1..9}; do (echo $((i+$n))); echo $? $((i+n)) $(($n+i)); done 2>/dev/null | tail -2`,
		"1 8 8\n1 9 9\n",
	},
	{
		`n=; for i in {1..9}; do ((0 && $n)); echo $?; ((i || $n)); echo $?; done 2>/dev/null | tail -2`,
		"1\n1\n",
	},
	{
		`n=; for i in {1..9}; do ((x = i ? 1 : $n)); echo $? [$x]; done 2>/dev/null | tail -1`,
		"1 []\n",
	},
	{
		`f() { ((r = $1 * $2)); echo $? $r; }; for i in {1..9}; do f $i 2; done | tail -1; f 1+1 2; f 3 1+1; f "" 2 2>/dev/null; f 2 "" 2>/dev/null`,
		"0 18\n0 3\n0 4\n1 4\n1 4\n",
	},
	{
		`e=1+2; for i in {1..9}; do x=$(($e*i)); ((y=$i*$e)); done; echo $x $y $((e*i))`,
		"19 11 27\n",
	},
	{
		`a=(1 "" 1+1); for i in 0 1 2 0 1 2 0 1 2; do ((r = 3*a[i])); echo $r; ((r = 3*${a[$i]})); echo $? $r; done 2>/dev/null | tail -6`,
		"3\n0 3\n0\n1 0\n6\n0 4\n",
	},
	{
		`for i in {1..9}; do ((i > 0 || $(echo r >&2; echo 1))); done 2>&1 | wc -l | tr -d " "`,
		"9\n",
	},
	{
		`for i in 1 2 3; do if [ $i = 2 ]; then continue; echo no; fi; echo $i; done`,
		"1\n3\n",
	},
	{
		`for i in {1..20}; do { if ((i==12)); then break; fi; echo no >/dev/null; }; done; echo $i`,
		"12\n",
	},
	{
		`for i in 1 2 3; do for j in 1 2 3; do ((j==2)) && continue 2; ((i==3)) && break 2; echo $i$j; done; done`,
		"11\n21\n",
	},
	{
		`f() { break; echo in; }; for i in 1 2; do f 2>/dev/null; echo $i; done`,
		"in\n1\nin\n2\n",
	},
	{
		`i=0; while ((i<20)); do ((i++)); (exit 3); done; echo $?`,
		"3\n",
	},
	{
		`i=0; until ((i==20)); do ((i++)); false; done; echo $?`,
		"1\n",
	},
	{
		`set -e; if true; then false && true; fi; for i in {1..10}; do false && true; done; { false || true; }; echo ok`,
		"ok\n",
	},
	{
		`set -e; f() { [ $1 -lt 12 ]; }; for ((i=0;i<20;i++)); do f $i; last=$i; echo $last; done | tail -1`,
		"11\n",
	},
	{
		`trap "echo err" ERR; if true; then false; fi; for i in 1 2; do false; done`,
		"err\nerr\nerr\nexit status 1",
	},
	{
		`while :; do echo y; done | head -2`,
		"y\ny\n",
	},
	{
		`for ((i=0;;i++)); do echo $i; done | head -3 | tail -1; echo ${PIPESTATUS[@]}`,
		"2\n141 0 0\n",
	},
	{
		`f() { for i in 1 2 3; do return 4; done; }; for k in {1..9}; do f; done; echo $? $i`,
		"4 1\n",
	},
	{
		`f() { for ((i=0;i<3;i++)); do return; done; }; for k in {1..9}; do f; done; echo $i`,
		"0\n",
	},
	{
		`for i in {1..10}; do case $i in 3) continue;; 8) break;; [45]) echo r;;& 5) echo five;; *) echo $i;; esac; done`,
		"1\n2\nr\n4\nr\nfive\n6\n7\n",
	},
	{
		`for i in {1..10}; do n=$((i*2)); x=$n; n+=1; ((x++)); done; echo $n $x`,
		"201 21\n",
	},
	{
		`for i in {1..10}; do n=0$i; m=$((n+1)); done 2>/dev/null; echo $n $m`,
		"exit status 1",
	},
	{
		`n=5; for i in {1..10}; do ((n+=i)); (n=0; ((n++))); export n; done; echo $n; sh -c "echo \$n"`,
		"60\n60\n",
	},
	{
		`declare -i n; for i in {1..10}; do n=i*2; done; echo $n; readonly r=1; for i in {1..10}; do r=2; done 2>/dev/null; echo $r`,
		"20\nexit status 1",
	},
	{
		`n=9223372036854775807; for i in {1..10}; do ((n++)); done; echo $n`,
		"-9223372036854775799\n",
	},
	{
		`a=(1 2 3); for i in {1..10}; do a[i%3]=$i; a+=($i "x y"); ((a[0]+=2)); done; echo "${a[*]}" ${#a[@]}`,
		"13 10 8 1 x y 2 x y 3 x y 4 x y 5 x y 6 x y 7 x y 8 x y 9 x y 10 x y 23\n",
	},
	{
		`declare -A m; for i in {1..10}; do m[k$((i%3))]+=$i; done; echo ${m[k0]} ${m[k1]} ${m[k2]}`,
		"369 14710 258\n",
	},
	{
		`a=(1 2); b=("${a[@]}"); for i in {1..10}; do a[0]=$i; done; echo ${a[0]} ${b[0]}`,
		"10 1\n",
	},
	{
		`for i in {1..10}; do x=" a  b "; echo $x "$x" ${x# } "${#x}" "${x:1:2}" "${x//a/c}"; done | tail -1`,
		"a b  a  b  a b 6 a   c  b \n",
	},
	{
		`IFS=:; for i in {1..10}; do x=a:b; echo $x "$x"; done | tail -1`,
		"a b a:b\n",
	},
	{
		`x="*"; cd /; for i in {1..10}; do [ "$x" = "*" ] && [[ $x == "*" && ab == a* ]] && echo ok; done | tail -1`,
		"ok\n",
	},
	{
		`for i in {1..10}; do [[ a$i =~ ^a([0-9]+)$ ]] && x=${BASH_REMATCH[1]}; done; echo $x`,
		"10\n",
	},
	{
		`for i in {1..10}; do printf -v x "%s-%05d|%%" a $i; done; echo "$x"; for i in {1..10}; do printf "%d %x\n" $i 255; done | tail -1`,
		"a-00010|%\n10 ff\n",
	},
	{
		`f() { local x=$1 y; x+=b; y=$x; r=$y; }; x=g; for i in {1..10}; do f a$i; done; echo $x $r`,
		"g a10b\n",
	},
	{
		`f() { local n=$1; if ((n<2)); then r=$n; return; fi; f $((n-1)); local a=$r; f $((n-2)); r=$((r+a)); }; f 15; echo $r`,
		"610\n",
	},
	{
		`f() { local v=$1; (sleep 0; echo $v) & wait; v=2; }; for i in {1..8}; do f $i; done | tail -1`,
		"8\n",
	},
	{
		`f() { echo old; }; for i in {1..9}; do f; ((i==7)) && f() { echo new; }; ((i==8)) && { unset -f f; f() { echo newer; }; }; done | tail -3`,
		"old\nnew\nnewer\n",
	},
	{
		`for i in {1..9}; do ((i==8)) && echo() { printf "f:%s\n" "$*"; }; echo $i; done | tail -2`,
		"f:8\nf:9\n",
	},
	{
		`shopt -s expand_aliases; for i in {1..9}; do x=$(echo $i; exit 3); done; echo $x $?`,
		"9 3\n",
	},
	{
		`for i in {1..10}; do printf "100%%\t%%d %s%%\n" $i; done | tail -1`,
		"100%	%d 10%\n",
	},
	{
		`for i in {1..10}; do printf "\045d\n"; printf "%%\n"; done | tail -2`,
		"%d\n%\n",
	},
	{
		`printf "a b\nc:d\n\\e f\ng" | { while read x y; do echo "[$x|$y]"; done; echo "$x"; }`,
		"[a|b]\n[c:d|]\n[|f]\ng\n",
	},
	{
		`printf "a b\nc:d\n\\e f\ng" | while IFS=: read -r x y; do echo "[$x|$y]"; done`,
		"[a b|]\n[c|d]\n[ f|]\n",
	},
	{
		`seq 1 50 | { while read x; do ((x==20)) && break; done; cat; } | head -1`,
		"21\n",
	},
	{
		`seq 1 50 | while read x; do read y; echo $x $y; done | tail -1`,
		"49 50\n",
	},
	{
		`f() { read q; echo $q; }; seq 1 50 | while read x; do f; done | tail -1`,
		"50\n",
	},
	{
		`seq 1 20 | while read x; do cat; done | head -1`,
		"2\n",
	},
	{
		`while read x; do echo "<$x>"; done <<< $'1\n2'; while read x; do cat; done < <(seq 5) | tail -1`,
		"<1>\n<2>\n5\n",
	},
	{
		`for i in {1..20}; do echo o$i; echo e$i >&2; ((i%5)) || sh -c "echo s"; done 2>&1 | sed -n "28,32p"`,
		"e13\no14\ne14\no15\ne15\n",
	},
	{
		`for i in {1..20}; do echo $i; ((i==15)) && exit 2; done; echo no`,
		"1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n11\n12\n13\n14\n15\nexit status 2",
	},
}

func TestCompiled(t *testing.T) {
	t.Parallel()
	for i, test := range compiledTests {
		t.Run(fmt.Sprintf("#%d", i), func(t *testing.T) {
			skipIfUnsupported(t, test.in)
			t.Parallel()
			file := parse(t, nil, test.in)
			var stdout, stderr concBuffer
			r, err := interp.New(interp.Dir(t.TempDir()), interp.StdIO(nil, &stdout, &stderr))
			if err != nil {
				t.Fatal(err)
			}
			if err := r.Run(context.Background(), file); err != nil {
				fmt.Fprint(&stdout, err)
			}
			if got := stdout.String(); got != test.want {
				t.Errorf("wrong output in %q:\nwant: %q\ngot:  %q\nstderr: %s", test.in, test.want, got, &stderr)
			}
		})
	}
}
