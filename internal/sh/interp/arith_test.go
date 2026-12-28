// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp_test

import "testing"

// Tests of arithmetic whose operands have effects, which must happen once and
// in order even if compiled code finds that the interpreter has to run it.
var effectTests = []repeatTest{
	{
		`a=1 b=5; ((a++, b--)); echo $? $a $b; ((a=b=3)); echo $a $b; ((a = b++ + ++b)); echo $a $b; ((a += b -= 2)); echo $a $b; ((b = (a = 2) * a)); echo $a $b`,
		"0 2 4\n3 3\n8 5\n11 3\n2 4\n",
	},
	{
		`i=0; echo $((i++)) $i $((i++ + i++)) "$i" $((i--)) $i; x=$((i++))$((i++)); echo $x $i; : $((i = 9)); echo $i`,
		"0 1 3 3 3 2\n23 4\n9\n",
	},
	{
		`a=(1 2 3) i=0; ((a[i++] = 5)); echo ${a[*]} $i; ((a[i++]++, a[i]--)); echo ${a[*]} $i; ((a[0] += a[1] += 2)); echo ${a[*]}; echo ${a[--i]} $i $((a[i--])) $i`,
		"5 2 3 1\n5 3 2 2\n10 5 2\n5 1 5 0\n",
	},
	{
		`a=() i=0; a[i++]=x$i; a[$((i++))]=y$i; a[$((i++))]=$((i++)); echo "${a[*]}" "${!a[*]}" $i; a+=($((i++)) $((i++))); echo ${a[*]} $i`,
		"x0 y1 2 0 1 3 4\nx0 y1 2 4 5 6\n",
	},
	{
		`a=(1 2 3); ((a[a[0]] = 9, a[a[0]]++)); echo ${a[*]}; ((a[5] = a[6] = 4)); echo ${a[*]} ${!a[*]}; ((a[-1]++, a[-2]--)); echo ${a[*]}`,
		"1 10 3\n1 10 3 4 4 0 1 2 5 6\n1 10 3 3 5\n",
	},
	{
		`declare -A m=(); k=x; ((m[$k]++, m[y] += 2, m[$k]++)); echo ${m[x]} ${m[y]}; ((r = m[x]-- + m[y]--)); echo $r ${m[x]} ${m[y]}; m[$((r++))]=$((r++)); echo ${m[4]} $r; unset m`,
		"2 2\n4 1 1\n6\n",
	},
	{
		`i=1; ((x = $i + i++)); echo $x $i; ((x = i++ + $i)); echo $x $i; ((i = $((i + 1)) * 2)); echo $i; ((x = i++ ? i : $i)); echo $x $i; ((i++ > 0 && i++)); echo $i; ((0 && i++)); echo $i; ((0 && $((i++)))); echo $i`,
		"2 2\n4 3\n8\n9 9\n11\n11\n12\n",
	},
	{
		`z=0 i=1 b=2; ((i++, b += 1/z)) 2>/dev/null; echo $? $i $b; ((x = i++ / z)) 2>/dev/null; echo $? $i; let "i++, 1/z" 2>/dev/null; echo $? $i; ((i++ + 08)) 2>/dev/null; echo $? $i`,
		"1 2 2\n1 3\n1 4\n1 5\n",
	},
	{
		`a=(1 2 3) z=0; ((a[1]++, a[7]++, 1/z)) 2>/dev/null; echo $? ${a[*]} ${!a[*]}; declare -A m=([x]=1); ((m[x]++, m[new]++, 1/z)) 2>/dev/null; echo $? ${m[x]} ${m[new]} ${#m[@]}; unset m`,
		"1 1 3 3 1 0 1 2 7\n1 2 1 2\n",
	},
	{
		`i=1 s=; [ $((i++)) -eq 1 -a -z "$s" ]; echo $? $i; [ $((i++)) = 2 ]; echo $? $i; [[ $((i++)) == 3 && $((i++)) -eq 4 ]]; echo $? $i; [ $((i++)) -eq x ] 2>/dev/null; echo $? $i; [[ $((i++)) == 6 && 1 -eq 08 ]] 2>/dev/null; echo $? $i`,
		"0 2\n0 3\n0 5\n2 6\n1 7\n",
	},
	{
		`f() { echo "$#:$*"; }; i=1; f $((i++)) $((i++)); s='a b'; f $((i++)) $s $((i++)); echo $i; f $((i++)) * >/dev/null; echo $i`,
		"2:1 2\n4:3 a b 4\n5\n6\n",
	},
	{
		`x=1; x+=$((x = 5)); echo $x; x=1; x+=$((x++))$x; echo $x; a=(1 2); a[0]+=$((a[0] = 9)); echo ${a[*]}; declare -A m=([k]=1); m[k]+=$((m[k] = 7)); echo ${m[k]}; unset m`,
		"55\n212\n99 2\n77\n",
	},
	{
		`a=(3 4 5); a[-1]=$((a[7]++)); echo ${a[*]} ${!a[*]}; a[0]=$((a[1] = 9)); echo ${a[*]}`,
		"3 4 5 0 0 1 2 7\n9 9 5 0\n",
	},
	{
		`let i=0; let i++; echo $? $i; let "i = i + 2"; echo $? $i; let 'i -= 3'; echo $? $i; let "a = 3, b = a * 2"; echo $a $b; let "i == 0"; echo $?; let i=5 i--; echo $i; let ""; echo $?`,
		"1 1\n0 3\n1 0\n3 6\n0\n4\n1\n",
	},
	{
		`h=ff z8=08 b=2 n=11; echo $((16#$h)) $((0x$h)) $((10#$z8)); echo $((2#$n$n)) $((1$n)) $((16#ff)) $((36#Zz)) $((64#_))`,
		"255 255 8\n15 111 255 1295 63\n",
	},
	{
		`a=3; echo $((a**2)) $((2**a**2)) $(((-a)**3)) $((-a**2)) $((a**0)); echo $[a+1] $[a**2]`,
		"9 512 -27 9 1\n4 9\n",
	},
	{
		`x=5; ((r = x > 3 ? x * 2 : 0)); echo $r; echo $((x, x+1)) $((!x)) $((~x)) $((-x)) $((x%3)) $((x<<2)) $((x>>1)) $((x&1|2^7)); echo $((x==5&&x!=4||0))`,
		"10\n6 0 -6 -5 2 20 2 5\n1\n",
	},
	{
		`unset u; x=; s=v; echo "${u-d}" "${x-d}" "${s-d}" "${u+a}" "${x+a}" "${s+a}" "${u:+a}" "${x:+a}" "${s:+a}" "${u:-d}" "${x:-d}"; a=(1 '' 3); echo "${a[1]-d}" "${a[1]:-d}" "${a[5]-d}" "${a[5]+a}" "${a[1]+a}"; declare -A m=([k]=); echo "${m[k]+a}" "${m[q]+a}" "${m[q]-d}"; unset m`,
		"d  v  a a   a d d\n d d  a\na  d\n",
	},
	{
		`set -- 5 '' 7; ((x = $# + $1 + $3)); echo $x "${2-d}" "${2:-d}" "${4-d}" "${4+a}"; ((RANDOM >= 0 && $RANDOM < 32768)); echo $?; [[ $RANDOM -ge 0 ]]; echo $?; [[ $$ -gt 0 && -n $0 ]]; echo $?`,
		"15  d d \n0\n0\n0\n",
	},
	{
		`RANDOM=42; x=$RANDOM$RANDOM$RANDOM; RANDOM=42; y=$RANDOM$RANDOM$RANDOM; [[ $x == $y ]]; echo $?`,
		"0\n",
	},
	{
		`declare -i n=5; n+=; echo $n; n+=2*3; echo $n; n+=n; echo $n; n=n+1; echo $n; n+=-1; echo $n; declare -i u2=1; u2+=$((u2=5)); echo $u2; declare +i n u2`,
		"5\n11\n22\n23\n22\n10\n",
	},
	{
		`declare -ai a=(1 2+3 4); a[0]+=5; a[1]+=; a+=(1+1); echo ${a[*]}; declare -Ai m=([x]=1+1); m[x]+=3*2; m[y]+=4; echo ${m[x]} ${m[y]}; unset a m`,
		"6 5 4 2\n8 4\n",
	},
	{
		`declare -i n=5; echo $(n+=2 env | grep '^n='); f() { echo $n; }; n+=3 f; echo $n; read n <<< 3+4; echo $n; printf -v n %s 2*5; echo $n; for n in 1+1 2+2; do echo $n; done; declare +i n`,
		"n=7\n8\n5\n7\n10\n2\n4\n",
	},
	{
		`declare -u v; read v <<< abc; echo $v; for v in x y; do echo $v; done; printf -v v abc; echo $v; declare +u v`,
		"ABC\nX\nY\nABC\n",
	},
	{
		`declare -A m=(); a=1 b=2; m[x - y]=1; m[$a + $b]=2; m[(a  )]=3; m[-  a]=4; echo "${m[x - y]}${m[x-y]-none}${m['1 + 2']}${m["$a + $b"]}${m['(a  )']}${m['-  a']}"; ((m[x - y] += 4)); echo ${m['x - y']}; unset 'm[x - y]'; echo ${#m[@]}; unset m`,
		"1none2234\n5\n3\n",
	},
	{
		`x=1; for op in + - '*'; do echo $((6 $op 2)); done; y='1+2'; echo $((y*2)) $(($y*2)); e=; echo $((e+1)); ((x = e)); echo $? $x`,
		"8\n4\n12\n6 5\n1\n1 0\n",
	},
	{
		`f() { local i=$1; ((i > 0)) || return 0; ((i--, t += i)); f $i; }; t=0; f 5; echo $t; f 3; echo $t`,
		"10\n13\n",
	},
	{
		`for ((i = 0, j = 9; i < j; i++, j--)); do ((k = i * j)); done; echo $i $j $k; i=0; while ((i++ < 5)); do :; done; echo $i; until ((--i <= 0)); do :; done; echo $i`,
		"5 4 20\n6\n0\n",
	},
	{
		`[ a \< b ] && echo lt \$x \* a\ b; x=\"; echo $x\'`,
		"lt $x * a b\n\"'\n",
	},
	{
		`a=(1) i=0; (a[$(echo ran >&2; echo -5)]=2) 2>&1 | grep -c '^ran'; (a[i++ - 7]=1; echo no) 2>/dev/null; (a[$((i - 7))]+=1) 2>&1 | grep -c 'a\[$((i - 7))\]: bad'`,
		"1\n1\n",
	},
	{
		`x=1; declare -n r=x; ((y = x++ + $r)); echo $x $y; ((y = r++ + $x, y++)); echo $x $y; ((x++, r++, 1/(x-5))) 2>/dev/null; echo $? $x; unset -n r`,
		"2 2\n3 5\n1 5\n",
	},
	{
		`a=(1 2 3); i=0; declare -n r=a s=i; ((r[s++] = $i)); echo ${a[*]} $i; ((r[i++]++, r[s]--)); echo ${a[*]} $i; r[s++]+=q$i; echo ${a[*]} $i; unset -n r s`,
		"0 2 3 1\n0 3 2 2\n0 3 2q2 3\n",
	},
	{
		`declare -i n=1; ((n++, n += 2)); echo $n; n+=$((n = 5)); echo $n; n+=2*3; echo $n; ((n++, n += 2, 1/(n-19))) 2>/dev/null; echo $? $n; declare +i n`,
		"4\n10\n16\n1 19\n",
	},
	{
		`f() { local -n arr=$1 idx=$2; ((arr[idx++] = $3, arr[idx] += 2)); echo ${arr[*]} $idx; }; A=(9 9 9); I=0; f A I 4; f A I 5; echo ${A[*]} $I`,
		"4 11 9 1\n4 5 11 2\n4 5 11 2\n",
	},
	{
		`i=1; f() { echo "$#:$*"; return 3; }; f $((i++)) $((i++)); echo $? "$_" $i; set -- $((i++)) "x y" z; echo "$_"; shift $((i-3)); echo $# "$1" "$_" $i`,
		"2:1 2\n3 2 3\nz\n2 x y 1 4\n",
	},
	{
		`set -- -a -b; OPTIND=1; i=0; while getopts "ab$((i++))" o; do echo $o $i; done; echo $OPTIND $i; OPTIND=1; set --`,
		"a 1\nb 2\n3 3\n",
	},
	{
		`export E=1; ((E++, E++)); sh -c 'echo $E'; (((E++, E++)); sh -c 'echo $E'); echo $E; unset E`,
		"3\n5\n3\n",
	},
	{
		`a=(1 2 3); y=$(((a[0]++, a[1]++)); echo ${a[*]}; ((a[0]++, a[1]++, 1/(a[0]-3))) 2>/dev/null; echo ${a[*]}); echo $y ${a[*]}`,
		"2 3 3 3 4 3 1 2 3\n",
	},
	{
		`x=7; IFS=1; echo $((x+4)) "$((x+4))" $((x)); set -- $((x+4)) a$((x+3))b; IFS=$' \t\n'; echo "$# <$1> <$2> <$3> <$4>"; IFS=7; for v in $((x)) "$((x))" $((x+10)); do echo "<$v>"; done; [ $((x)) ]; echo "$?"; [ -z $((x)) ]; echo "$?"; a=($((x*11))); echo "${#a[@]}"; y=$((x)); echo "$y"; IFS=$' \t\n'`,
		"  11 7\n4 <> <> <a> <0b>\n<>\n<7>\n<1>\n1\n0\n2\n7\n",
	},
	{
		`declare -A h=([y]=0); i=1; arr=(3 abc 5); arr+=(x$((h[y]+=2)) $((arr[i++]))); echo $i ${h[y]} ${arr[*]}; set -- $((arr[i++])) $((h[y]++)); echo $# $i ${h[y]}; unset h`,
		"2 2 3 abc 5 x2 0\n2 3 3\n",
	},
	{
		`i=1; IFS=1; f() { echo "$#:$*"; }; f $((i += 10)); a=($((i++)) $((i++))); echo "$i ${#a[@]}"; set -- $((i++)) a; echo "$# $i"; IFS=$' \t\n'`,
		"2:1\n13 4\n3 14\n",
	},
	{
		`x=5; IFS=5; [ $((x)) -eq 5 ] 2>/dev/null; echo "$?"; [ "$((x))" -eq 5 ]; echo "$?"; [[ $((x)) -eq 5 ]]; echo "$?"; IFS=$' \t\n'`,
		"2\n0\n0\n",
	},
}

func TestArithEffects(t *testing.T) {
	t.Parallel()
	runRepeated(t, effectTests)
}
