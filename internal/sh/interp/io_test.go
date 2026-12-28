// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp_test

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bn4t/bsh/internal/sh/interp"
)

// ioTests are about redirections, here-documents, and the builtins which read
// and write. The output, which includes errors, is that of Bash 5.3.
var ioTests = []struct{ in, want string }{
	// The words of a command are expanded before its redirections.
	{`echo a >f; echo "$(cat f)b" >f; cat f`, "ab\n"},
	{`i=0; echo $((i++)) >f$i; cat f1`, "0\n"},
	{`x=$(echo e >&2) 2>/dev/null; echo "[$(echo e2 >&2)]" 2>/dev/null; export z=$(echo e3 >&2) 2>/dev/null`, "e\ne2\n[]\ne3\n"},
	{`{ echo "$(cat)" </dev/null; } <<<outer`, "outer\n"},
	{`rm -f zz*; echo zz* >zzout; cat zzout`, "zz*\n"},
	{`x=5; x=6 </nope/f; echo "$? $x"; x=$(echo 7) >f; echo "$? $x"`, "/nope/f: No such file or directory\n1 6\n0 7\n"},
	{`rm -f g; (echo ${nope?unset} >g); [ -e g ]; echo $?`, "nope: unset\n1\n"},
	{`(set -x; echo a 2>/dev/null; x=1 2>/dev/null)`, "+ echo a\na\n+ x=1\n"},

	// Closed descriptors.
	{`echo a >&-; echo $?; printf 'a\n' >&-; echo $?; echo -n >&-; echo $?; printf '' >&-; echo $?`, "echo: write error: Bad file descriptor\n1\nprintf: write error: Bad file descriptor\n1\n0\n0\n"},
	{`v=1; declare -p v >&-; echo $?; type cd >&-; echo $?; umask >&-; echo $?`, "declare: write error: Bad file descriptor\n1\ntype: write error: Bad file descriptor\n1\numask: write error: Bad file descriptor\n1\n"},
	{`cat <&- 2>/dev/null; echo $?; /bin/echo a >&- 2>/dev/null; echo $?; { cat; } <&- 2>/dev/null; echo $?`, "1\n1\n1\n"},
	{`(set -e; echo a >&-; echo no); echo $?`, "echo: write error: Bad file descriptor\n1\n"},
	{`x=old; read x <&-; echo "$? $x"; read x <.; echo "$? $x"; read -t 1 x <&-; echo $?`, "read: 0: read error: Bad file descriptor\n1 old\nread: 0: read error: Is a directory\n1 old\nread: 0: read error: Bad file descriptor\n1\n"},
	{`f() { echo a; echo $? >&2; }; f >&-; echo $?`, "echo: write error: Bad file descriptor\n1\n0\n"},
	{`for i in 1 2; do echo $i; done >&-; echo $?`, "echo: write error: Bad file descriptor\necho: write error: Bad file descriptor\n1\n"},
	{`echo a >f; exec 3<f; for i in 1 2 3 4 5 6 7 8; do echo $i >&3 || echo failed; done; exec 3<&-; cat f`, "echo: write error: Bad file descriptor\nfailed\necho: write error: Bad file descriptor\nfailed\necho: write error: Bad file descriptor\nfailed\necho: write error: Bad file descriptor\nfailed\necho: write error: Bad file descriptor\nfailed\necho: write error: Bad file descriptor\nfailed\necho: write error: Bad file descriptor\nfailed\necho: write error: Bad file descriptor\nfailed\na\n"},
	{`echo a >f; for i in 1 2 3 4 5 6 7 8; do echo $i || echo failed >&2; done 3<f >&3; cat f`, "echo: write error: Bad file descriptor\nfailed\necho: write error: Bad file descriptor\nfailed\necho: write error: Bad file descriptor\nfailed\necho: write error: Bad file descriptor\nfailed\necho: write error: Bad file descriptor\nfailed\necho: write error: Bad file descriptor\nfailed\necho: write error: Bad file descriptor\nfailed\necho: write error: Bad file descriptor\nfailed\na\n"},
	{`echo a >&3 3</dev/null; echo $?; read x <&3 3>/dev/null; echo $?`, "3: Bad file descriptor\n1\n3: Bad file descriptor\n1\n"},

	// What a redirection refers to.
	{`echo a >&f; cat f; g=f2; { echo o; echo e >&2; } >&$g; cat f2; echo x 2>&f; echo $?`, "a\no\ne\nf: ambiguous redirect\n1\n"},
	{`x='a b'; echo 1 >$x; echo $?; e=; echo 1 >$e; echo $?; echo 2 >"$x"; cat 'a b'; echo 3 >{x,y}; echo $?`, "$x: ambiguous redirect\n1\n$e: ambiguous redirect\n1\n2\n{x,y}: ambiguous redirect\n1\n"},
	{`: >one1; echo g >on*1; cat one1; : >one2; echo h >on*; echo $?; cat one*`, "g\non*: ambiguous redirect\n1\ng\n"},
	{`exec 3>f; echo a 4>&3 1<&4; exec 3>&-; cat f; echo b >&3 3<f; echo $?`, "a\n3: Bad file descriptor\n1\n"},
	{`read x </dev/stdin <<<a; echo $x; . /dev/fd/3 3<<<'echo sourced'; echo o >/dev/stdout; { echo b >/dev/fd/1; } >f; cat f`, "a\nsourced\no\nb\n"},
	{`[ -p /dev/stdin ] <<<x; echo $?; [ -f /dev/fd/3 ] 3<f; echo $?; [ -e /dev/fd/9 ]; echo $?; { x=$(</dev/stdin); echo $x; } <<<doc`, "0\nf: No such file or directory\n1\n1\ndoc\n"},
	{`echo a </nope; echo a >.; echo a >&9; : 7<&8; echo $?`, "/nope: No such file or directory\n.: Is a directory\n9: Bad file descriptor\n8: Bad file descriptor\n1\n"},
	{`echo a >f; x=$(<nofile); echo $?; echo "[$(<nofile)]" $?; x=$(3<f); echo "[$x]"; x=$(<f); echo "[$x]"`, "nofile: No such file or directory\n1\nnofile: No such file or directory\n[] 1\n[]\n[a]\n"},
	{`rm -f l t; ln -s t l; set -C; echo a >l; echo $?; [ -e t ]; echo $?; echo b >f; echo c >f; echo $?; echo d >|f; echo e >/dev/null; cat f; set +C; rm f`, "l: cannot overwrite existing file\n1\n1\nf: cannot overwrite existing file\n1\nd\n"},

	// What a redirection affects.
	{`{ exec 3>f; } 2>/dev/null; echo a >&3; echo $?; exec 3>&-; cat f`, "0\na\n"},
	{`{ exec 3>&-; echo in >&3; } 3>f; echo out >&3; echo $?; { exec 4>g; } 4>f; echo out >&4; echo $?`, "3: Bad file descriptor\n3: Bad file descriptor\n1\n4: Bad file descriptor\n1\n"},
	{`echo a {v}>f; echo b >&$v; cat f; exec {v}>&-; (exec 2>/dev/null; echo c >&$v); echo $?; v=old; : {v}</nope; echo $v`, "a\nb\n1\n/nope: No such file or directory\nold\n"},
	{`shopt -s varredir_close; : {v}>f; (exec 2>/dev/null; echo b >&$v) || echo closed; shopt -u varredir_close`, "closed\n"},
	{`rm -f ff; mkfifo ff; { cat ff; echo eof; } & exec 3>ff; echo hi >&3; exec 3>&-; wait`, "hi\neof\n"},
	{`coproc cat; exec 4>&${COPROC[1]}-; echo hi >&4; exec 4>&-; read x <&${COPROC[0]}; echo "$x"; wait`, "hi\n"},
	{`/bin/sleep 0 >/dev/null & case $! in *[!0-9]*) echo fake;; *) echo real;; esac; wait`, "real\n"},
	{`{ echo 1; echo 2 >&2; /bin/echo 3; echo 4; } >f 2>&1; cat f; { echo o; echo e >&2; } 3>&1 1>&2 2>&3 3>&-`, "1\n2\n3\n4\no\ne\n"},
	{`echo a 1>&2 2>f; { echo b; { echo c; } >g; echo d; } >f; cat f g; echo e >f >g; cat f g`, "a\nb\nd\nc\ne\n"},
	{`for i in 1 2 3; do { echo $i; [ $i = 2 ] && break; } >f$i; done; echo $i; cat f1 f2; f() { { echo in; return 3; } >f; echo no; }; f; echo $? $(cat f)`, "2\n1\n2\n3 in\n"},
	{`v=1; printf -v v 2 >/nope/f; echo "$? $v"; for i in 1 2; do break </nope; echo $i; done`, "/nope/f: No such file or directory\n1 1\n/nope: No such file or directory\n1\n/nope: No such file or directory\n2\n"},
	{`true </nope && echo no; ! echo a </nope; echo $?; { echo a; } >/nope/f || echo or; if echo a >/nope/f; then echo no; else echo else; fi`, "/nope: No such file or directory\n/nope: No such file or directory\n0\n/nope/f: No such file or directory\nor\n/nope/f: No such file or directory\nelse\n"},
	{`f() { echo ran; }; f >/nope/f; echo $?; while :; do break; done </nope; echo $?; ((1)) </nope; echo $?; [[ a ]] </nope; echo $?`, "/nope/f: No such file or directory\n1\n/nope: No such file or directory\n1\n/nope: No such file or directory\n1\n/nope: No such file or directory\n1\n"},
	{`(set -e; { echo b; } >/nope/x; echo no); echo $?; (set -e; ! { echo b; } >/nope/x; if echo c >/nope/x; then :; fi; echo yes); echo $?`, "/nope/x: No such file or directory\n1\n/nope/x: No such file or directory\n/nope/x: No such file or directory\nyes\n0\n"},
	{`for i in 1 2 3 4 5 6 7 8; do echo a$i; /bin/echo b$i; done >f; cat f; for i in 1 2 3 4 5 6 7 8; do echo o$i; echo e$i >&2; done >f 2>&1; cat f`, "a1\nb1\na2\nb2\na3\nb3\na4\nb4\na5\nb5\na6\nb6\na7\nb7\na8\nb8\no1\ne1\no2\ne2\no3\ne3\no4\ne4\no5\ne5\no6\ne6\no7\ne7\no8\ne8\n"},
	{`false >f | true; echo "${PIPESTATUS[@]}"; false >f; echo "${PIPESTATUS[@]}"; { false; } >f; echo $?`, "1 0\n1\n1\n"},
	{`f() { while [ $# -gt 0 ]; do echo $1 >>f; shift; done; }; >f; f a b c; cat f; >f; f x 2>/dev/null; cat f; >f >g; echo $?`, "a\nb\nc\nx\n0\n"},
	{`echo a >/dev/null; { echo b; echo c >&2; } >/dev/null 2>&1; cat /nope >/dev/null 2>&1; echo $?; read x </dev/null; echo "$? [$x]"; cat </dev/null`, "1\n1 []\n"},
	{`exec 3>f 4>>f; for i in {1..9}; do echo a$i >&3; [ $i = 8 ] && /bin/echo b >&3; echo c$i >&3; done; echo d >&4; exec 3>&- 4>&-; cat f`, "a1\nc1\na2\nc2\na3\nc3\na4\nc4\na5\nc5\na6\nc6\na7\nc7\na8\nb\nc8\na9\nc9\nd\n"},
	{`exec 3>f; exec 4>&3; for i in {1..9}; do echo a$i >&3; echo b$i >&4; echo c$i; echo d$i >&2; { echo e$i; } >&3; done >g 2>&1; exec 3>&- 4>&-; cat f g`, "a1\nb1\ne1\na2\nb2\ne2\na3\nb3\ne3\na4\nb4\ne4\na5\nb5\ne5\na6\nb6\ne6\na7\nb7\ne7\na8\nb8\ne8\na9\nb9\ne9\nc1\nd1\nc2\nd2\nc3\nd3\nc4\nd4\nc5\nd5\nc6\nd6\nc7\nd7\nc8\nd8\nc9\nd9\n"},
	{`exec 3>f; f() { echo "$1" >&3; }; for i in {1..9}; do f $i; done; x=$(cat f); echo $x; for i in {1..9}; do f $i; [ $i = 9 ] && exec 3>&-; done; cat f`, "1 2 3 4 5 6 7 8 9\n1\n2\n3\n4\n5\n6\n7\n8\n9\n1\n2\n3\n4\n5\n6\n7\n8\n9\n"},

	// Here-documents, of which the shell only makes files if needed.
	{`while read x; do echo "r$x"; cat; done <<<$'1\n2\n3'`, "r1\n2\n3\n"},
	{`for i in 1 2; do { read a; read -u 3 b; echo $a$b; cat; } <<A 3<<B; done
a$i
rest
A
b$i
B`, "a1b1\nrest\na2b2\nrest\n"},
	{`for i in 1 2; do cat <<-A; done
		a$i $((i+1)) \$i $(echo s) \\
	 b
	A`, "a1 2 $i s \\\n b\na2 3 $i s \\\n b\n"},
	{"for i in 1 2; do read -r x <<'A'; echo \"$x\"; done\n$i `x` \\\\ \"q\"\nA", "$i `x` \\\\ \"q\"\n$i `x` \\\\ \"q\"\n"},
	{`x=$(printf '%070000d' 0); while read -r l; do echo ${#l}; done <<<"$x"; cat <<<"$x$x" | wc -c | tr -d ' '; /usr/bin/true <<<"$x$x"; echo $?; : <<<"$x$x"; echo $?`, "70000\n140001\n0\n0\n"},
	{`(read a; echo "s$a"; cat) <<<$'1\n2'; { read a; x=$(cat); echo "$a $x"; } <<<$'1\n2'; { read a; (read b; echo $b); read c; echo $a$c; } <<<$'1\n2\n3'`, "s1\n2\n1 2\n2\n13\n"},
	{`printf 'a\nb\nc\n' >f; { read x; (read y; echo $y); y=$(read y; echo $y); echo $x$y; } <f; { read x; mapfile -t a; echo $x ${a[1]}; } <f; exec 3<f; read x <&3; read y <&3; echo $x$y; exec 3<&-`, "b\nac\na c\nab\n"},
	{`printf 'a\nb\n' >f; while read -u 3 x; do read y; echo $x$y; done 3<f <<<$'1\n2'; x='a  b'; read p q <<<$x; echo "$p|$q"; cat <<<$x; cat <<<a{1,2}`, "a1\nb2\na|b\na  b\na{1,2}\n"},
	{`f=/dev/stdin; while read x; do read y <$f; read z <&0; echo $x$y$z; done <<<$'1\n2\n3\n4\n5\n6'; while read x; do echo $x "$(<$f)"; done <<<$'1\n2\n3'`, "123\n456\n1 2\n3\n"},

	// The read builtin.
	{`x=1; read -t 0 x <<<a; echo "$? $x"; read -t 1e1 x <<<a; echo $?; read -t .5 x <<<a; echo "$? $x"; read -t -1 x <<<a; echo $?`, "0 1\nread: 1e1: invalid timeout specification\n1\n0 a\nread: -1: invalid timeout specification\n1\n"},
	{`rm -f ff; mkfifo ff; exec 3<>ff; read -t 0.05 x <&3; echo $?; read -t 0 <&3; echo $?; echo ab >&3; read -t 0; echo $?; read -t 5 x <&3; echo $x; exec 3>&-`, "142\n1\n0\nab\n"},
	{`read -t 0.05 x </dev/zero; echo "$? [$x]"`, "142 []\n"},
	{`rm -f ff; mkfifo ff; exec 3<>ff; TMOUT=0.05; printf ab >&3; read x <&3; echo "$? $x"; unset TMOUT; exec 3>&-`, "142 ab\n"},
	{`echo ab:cd | { read -N 4 -d : x; echo "$x"; }; read -N 1 -n 3 x <<<$'a\nbc'; echo "$x"; read -i def x <<<a; echo "$? $x"; read -E x <<<b; echo "$? $x"`, "ab:c\na\nb\n0 a\n0 b\n"},
	{`printf 'a\0b\nc' | { read x; echo "$? $x"; read x; echo "$? $x"; }; printf 'a\0bcd' | { read -n 3 x; echo "$x"; cat; }; echo`, "0 ab\n1 c\nabc\nd\n"},
	{`unset as; declare -A as=([k]=v); read -a as <<<'1 2'; echo "$? ${!as[@]}"; mapfile as <<<a; echo $?; unset as`, "read: as: not an indexed array\n1 k\nmapfile: as: not an indexed array\n1\n"},
	{`unset i u ia; declare -i i ia; declare -u u; read i u <<<'3+4 abc'; echo $i $u; read -a ia <<<'1+1 2+2'; echo ${ia[@]}; mapfile -t ia <<<5+5; echo ${ia[@]}; printf -v i 2*4; echo $i; unset i u ia`, "7 ABC\n2 4\n10\n8\n"},
	{`a=(1 2); read a <<<x; echo ${a[@]}; printf -v a y; echo ${a[@]}; unset a`, "x 2\ny 2\n"},
	{`unset a b; read a 1x b <<<'2 3 4'; echo "$? $a [$b]"; read 1x <<<a; echo $?; read -n x a; echo $?; read -u 7 x; echo $?; read -u a x; echo $?`, "read: `1x': not a valid identifier\n1 2 []\nread: `1x': not a valid identifier\n1\nread: x: invalid number\n1\nread: 7: invalid file descriptor: Bad file descriptor\n1\nread: a: invalid file descriptor specification\n1\n"},
	{`(readonly r=1; read a r b <<<'1 2 3'; echo "$? $a [$b]"; read a r <<<'4 5'; echo "$? $a"; read -a r <<<x; echo $?)`, "r: readonly variable\n2 1 []\nr: readonly variable\n1 4\nr: readonly variable\n1\n"},

	// The mapfile builtin.
	{`printf '%s\n' 1 2 3 4 5 >f; mapfile -t -s 1 -n 2 a <f; declare -p a; a=(x y z w); mapfile -t -O 1 -n 2 a <f; declare -p a; unset a; mapfile -O 2 -t a <<<b; declare -p a`, "declare -a a=([0]=\"2\" [1]=\"3\")\ndeclare -a a=([0]=\"x\" [1]=\"1\" [2]=\"2\" [3]=\"w\")\ndeclare -a a=([2]=\"b\")\n"},
	{`printf '%s\n' 1 2 3 4 5 >f; mapfile -t -C 'echo cb' -c 2 a <f; echo ${#a[@]}; cb() { echo "$# <$1> <$2> ${#a[@]}"; }; mapfile -t -C cb -c 1 -n 3 a <f; echo $? ${a[@]}; mapfile -t -u 3 a b c 3<f; echo $? ${a[@]}`, "cb 1 2\ncb 3 4\n5\n2 <0> <1> 0\n2 <1> <2> 1\n2 <2> <3> 2\n0 1 2 3\n0 1 2 3 4 5\n"},
	{`printf '%s\n' 1 2 3 | { mapfile -t -n 1 a; echo ${a[@]}; cat; }; printf '%s\n' 1 2 3 >f; { mapfile -t -n 1 a; echo ${a[@]}; cat; } <f`, "1\n2\n3\n1\n2\n3\n"},
	{`mapfile -t a < <(printf '%s\n' 1 2 3); echo ${#a[@]}; while read x; do echo $x; done < <(printf '1\n2'); { read x; cat; } < <(printf '%s\n' 1 2 3); read -t 0.05 x < <(sleep 0.2); echo $?`, "3\n1\n2\n3\n142\n"},
	{`x=$(printf '%070000d' 0); mapfile -t a <<<$x$'\nb'; echo ${#a[@]} ${#a[0]} ${a[1]}; mapfile a <<<$x$'\nb'; echo ${#a[@]} ${#a[0]}`, "2 70000 b\n2 70001\n"},
	{`printf 'a\0b\nc\n' | { mapfile -t a; echo ${a[@]}; }; printf 'a\0b\0c' | { mapfile -d '' a; echo ${#a[@]} ${a[@]}; }; mapfile -t -d : a <<<a:b; echo ${a[0]}`, "a c\n3 a b c\na\n"},
	{`for f in '-n x' '-n -1' '-s x' '-O x' '-c 0' '-u x' '-u 9' 1x; do mapfile $f a; echo $?; done; mapfile -t '' <<<a; echo $?; mapfile a <&-; echo $? ${#a[@]}`, "mapfile: x: invalid line count\n1\nmapfile: -1: invalid line count\n1\nmapfile: x: invalid line count\n1\nmapfile: x: invalid array origin\n1\nmapfile: 0: invalid callback quantum\n1\nmapfile: x: invalid file descriptor specification\n1\nmapfile: 9: invalid file descriptor: Bad file descriptor\n1\nmapfile: `1x': not a valid identifier\n1\nmapfile: empty array variable name\n2\n0 0\n"},
	{`true; echo $(exit 3) $?; false; x=$(true)$?; echo $x; false; echo "$(echo $?)" $?; x=$(exit 4) y=$?; echo $y`, "3\n0\n1 0\n4\n"},

	// The echo builtin.
	{`echo -e '\0101\101\1\x41\x4\e[\E\a\b\f\v\q\\\"\?' '\x' '\xg' 'a\' '\08' '\0777' '\u' '\u00e9\U1F600'; echo -ne 'x\n'; echo -e 'a\cb' c; echo`, "A\\101\\1A\x04\x1b[\x1b\x07\x08\x0c\x0b\\q\\\\\"\\? \\x \\xg a\\ \x008 \xff \\u é😀\nx\na\n"},
	{`shopt -s xpg_echo; echo 'a\tb\0101'; echo -n x; echo -E 'a\tb'; echo 'a\cb' c; echo; set -o posix; echo -n x; echo -e 'a\nb'; set +o posix; shopt -u xpg_echo; echo 'a\tb'`, "a\tbA\nxa\\tb\na\n-n x\n-e a\nb\na\\tb\n"},
	{`select x in a b; do echo $x; done <<<2 2>/dev/null; echo "[$?]"`, "b\n\n[1]\n"},
}

// TestIO runs each script on its own, and often enough to be compiled as the
// body of a loop and of a function, which must not make a difference.
func TestIO(t *testing.T) {
	t.Parallel()
	for i, test := range ioTests {
		for _, mode := range []struct {
			name, format string
			times        int
		}{
			{"plain", "%s\n", 1},
			{"loop", "for _n in {1..8}; do\n%s\ndone\n", 8},
			{"func", "_f() {\n%s\n}\n" + strings.Repeat("_f\n", 6), 6},
		} {
			t.Run(fmt.Sprintf("#%d/%s", i, mode.name), func(t *testing.T) {
				if runtime.GOOS != "darwin" { // where the end of a FIFO is special
					skipIfUnsupported(t, test.in)
				}
				t.Parallel()
				src := fmt.Sprintf(mode.format, test.in)
				want := strings.Repeat(test.want, mode.times)
				if got := runToFile(t, src); got != want {
					t.Errorf("wrong output in %q:\nwant: %q\ngot:  %q", src, want, got)
				}
			})
		}
	}
}

// TestEchoBrokenPipe isn't parallel, as the trap affects the programs which
// other tests run.
func TestEchoBrokenPipe(t *testing.T) {
	const in = `(trap '' PIPE; { sleep 0.05; echo a; echo $? >&2; } | true); (trap '' PIPE; { sleep 0.05; for i in {1..9}; do echo $i; done; echo $? >&2; } | true) 2>&1 | tail -n 2`
	skipIfUnsupported(t, in)
	defer func() { // stop ignoring the signal
		c := make(chan os.Signal, 1)
		signal.Notify(c, syscall.SIGPIPE)
		signal.Stop(c)
	}()
	const want = "echo: write error: Broken pipe\n1\necho: write error: Broken pipe\n1\n"
	if got := runToFile(t, in); got != want {
		t.Errorf("wrong output in %q:\nwant: %q\ngot:  %q", in, want, got)
	}
}

// runToFile runs a script with both its standard output and its standard error
// going to a file, returning what ended up there.
func runToFile(t *testing.T, src string) string {
	t.Helper()
	out, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	r, err := interp.New(interp.Dir(t.TempDir()), interp.StdIO(nil, out, out))
	if err != nil {
		t.Fatal(err)
	}
	r.Run(t.Context(), parse(t, nil, src)) // the scripts print what matters
	r.WaitBackground()                     // it uses the file too
	got, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(got)
}

// TestRedirectsClosed checks that no redirection leaves its file open, except
// for those which are meant to.
func TestRedirectsClosed(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		in   string
		open int64
	}{
		{"for i in {1..9}; do echo a >f; echo b >>f; read x <f; { echo c; echo d; } >f 2>&1; done", 0},
		{"for i in {1..9}; do echo a >f </nope/f; { echo a; } >f 2>/nope/f; x=1 >f; >f; done", 0},
		{"f() { while read x; do return; done; }; for i in {1..9}; do echo a >f; f <f; done", 0},
		{"for i in {1..9}; do exec 3>f; echo a >&3; done", 1},
		{"for i in {1..9}; do exec 3>f; exec 4>&3; exec 3>&-; exec 4>&-; done", 0},
		{"for i in {1..9}; do echo a {v}>f; exec {v}>&-; done", 0},
		{"exec 3>f; { exec 3>&-; } 4>&3; { :; } 3>g", 0},
		{"exec 3>f; { exec 3>g; } 3>h; (exec 3>&-)", 1},
	} {
		t.Run(test.in, func(t *testing.T) {
			skipIfUnsupported(t, test.in)
			t.Parallel()
			var open atomic.Int64
			r, err := interp.New(interp.Dir(t.TempDir()), interp.OpenHandler(countOpen(&open)), interp.StdIO(nil, io.Discard, io.Discard))
			if err != nil {
				t.Fatal(err)
			}
			for _, st := range parse(t, nil, test.in).Stmts { // unlike a file, these don't exit
				r.Run(t.Context(), st)
			}
			if got := open.Load(); got != test.open {
				t.Errorf("%d files are open, want %d", got, test.open)
			}
		})
	}
}

// TestReadInterrupted checks that the read builtin stops waiting once its
// context is done, for files which Go supports deadlines for and for others.
func TestReadInterrupted(t *testing.T) {
	t.Parallel()
	for _, in := range []string{
		"mkfifo f; read x <>f",
		"mkfifo f; mapfile x <>f",
		"mkfifo f; exec 3<>f; printf a >&3; read x <&3",
		"mkfifo f; for i in 1 2 3 4 5 6 7 8 9; do read x || break; done <>f",
		"cat | read x",
		"read x",
		"cat <&0 >/dev/null & read x", // a program has the file too
		"while read x; do :; done </dev/zero",
	} {
		t.Run(in, func(t *testing.T) {
			skipIfUnsupported(t, in)
			t.Parallel()
			stdin, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer stdin.Close()
			r, err := interp.New(interp.Dir(t.TempDir()), interp.StdIO(stdin, io.Discard, io.Discard))
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			start := time.Now()
			done := make(chan struct{})
			go func() {
				defer close(done)
				r.Run(ctx, parse(t, nil, in))
			}()
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				t.Fatal("still reading")
			}
			took := time.Since(start)
			w.Close()
			r.WaitBackground() // it uses stdin too
			if took < 100*time.Millisecond {
				t.Fatal("did not wait for any input")
			}
		})
	}
}
