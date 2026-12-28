package shell

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The output is that of Bash 5.3.
var compgenTests = []struct{ name, in, want string }{
	{"words", `compgen -W 'foo bar baz' b; echo $?; compgen -W 'foo bar' z; echo $?; compgen -W ''; echo $?; compgen -W 'b a b'; compgen -W '-a -b --cc' -- --; compgen -W "$(printf '%s\n' x{1..3})" x`, `bar
baz
0
1
1
b
a
b
--cc
x1
x2
x3
`},
	{"words are expanded", `x='q r'; compgen -W '$x "a b" c'; y=(aa ab b); compgen -W '${y[*]}' a; compgen -W '$(echo foo bar)' f; compgen -W 'a\ b c'; compgen -W "'it''s' \"\$x\""; compgen -W '~ a*' '~'; compgen -W 'a;b (c) #d e&f'; compgen -W "'a b' a'c d'" a`, `q
r
a b
c
aa
ab
foo
a b
c
its
q r
a;b
(c)
#d
e&f
a b
ac d
`},
	{"words are split by IFS", `IFS=:; compgen -W 'a b:c d:e'; IFS=$'\n'; compgen -W $'l 1\nl 2\n\nm 3' l; IFS=; compgen -W 'a b'; unset IFS; compgen -W $'a b\tc\nd'; IFS=,; compgen -W '"x,y",z,$(echo 1,2)'`, `a b
c d
e
l 1
l 2
a b
a
b
c
d
x,y
z
1
2
`},
	{"words with an open quote", `compgen -W "it's a b"; compgen -W "a it's b" i; compgen -W 'x "y z' y; compgen -W "x \"it's z" i`, `its a b
its b
y z
it's z
`},
	{"files", "touch f1 f2 'g h' .hid; mkdir dd; compgen -f | sort; echo; compgen -d; compgen -f f | sort; compgen -f nosuch; echo $?; compgen -f d; compgen -f ./f | sort; compgen -f . | sort; compgen -f dd/; echo $?; touch dd/x; compgen -f dd/; compgen -A file f | sort; compgen -A directory d", `.hid
dd
f1
f2
g h

dd
f1
f2
1
dd
./f1
./f2
.
..
.hid
1
dd/x
f1
f2
dd
`},
	{"functions", "compgen -A function; echo $?; f1() { :; }; f2() { :; }; compgen -A function f; compgen -A function -P x -S y f", `1
f1
f2
xf1y
xf2y
`},
	{"names", "compgen -b ec; compgen -k wh; aa_x=1; compgen -v aa_; compgen -A variable aa_; export aa_y=1; compgen -e aa_; arr=(1); compgen -A arrayvar ar; compgen -A enabled ech; enable -n echo; compgen -A disabled; enable echo; compgen -A setopt err; compgen -A shopt nullg; compgen -A signal SIGINT; compgen -A signal E; compgen -A helptopic ech", `echo
while
aa_x
aa_x
aa_y
arr
echo
echo
errexit
errtrace
nullglob
SIGINT
EXIT
ERR
echo
`},
	{"aliases", "compgen -a; alias zz=1 zy=2; compgen -a z; compgen -a; compgen -abc zz", `zy
zz
zy
zz
zz
zz
`},
	{"invalid options", "compgen; echo $?; compgen x; echo $?; compgen -x 2>&1 | head -1; compgen -x 2>/dev/null; echo $?; compgen -W 2>/dev/null; echo $?; compgen -o nosuch 2>&1; echo $?; compgen -A nosuch 2>&1; echo $?", `0
0
compgen: -x: invalid option
2
2
compgen: nosuch: invalid option name
2
compgen: nosuch: invalid action name
2
`},
	{"filters", `compgen -W 'a.c b.h c.c' -X '*.c'; compgen -W 'a.c b.h c.c' -X '!*.c'; compgen -W 'foo bar' -X '&*' f; echo $?; shopt -s extglob; compgen -W 'a.c b.h c.o' -X '!*.@(c|h)'; compgen -W 'a& ab' -X 'a\&'`, `b.h
a.c
c.c
1
a.c
b.h
ab
`},
	{"globs", "compgen -G '*.c'; echo $?; touch x.c y.c; compgen -G '*.c' | sort; compgen -G 'q*'; echo $?", `1
x.c
y.c
1
`},
	{"functions and commands as generators", `f() { COMPREPLY=(x y "$1" "$2" "$3"); }; compgen -F f z 2>/dev/null; echo $?; compgen -F nosuch z 2>/dev/null; echo $?; compgen -C 'echo a b; echo c' z 2>/dev/null; echo $?`, `x
y
compgen
z

0
1
a b
c compgen z 
0
`},
	{"options for directories", `touch 'a b' "c'd"; compgen -f a; compgen -o filenames -f c; mkdir ab; compgen -o plusdirs -W 'x a1' a; compgen -o dirnames zz; compgen -o dirnames a; compgen -o default a | sort; compgen -o bashdefault a | sort`, `a b
c'd
a1
ab
ab
a b
ab
`},
	{"into an array", `compgen -V arr -W 'a b c' b; echo $?; echo "${#arr[@]} ${arr[0]}"`, `0
1 b
`},
	{"complete lists", "complete; complete -W 'a b' foo; complete; complete -p foo; complete -F f -o nospace -o default bar; complete -p bar; complete -p nosuch 2>&1; echo $?; complete -r foo; complete -p; complete -r nosuch 2>&1; echo $?; complete -r; complete", `complete -W 'a b' foo
complete -W 'a b' foo
complete -o default -o nospace -F f bar
complete: nosuch: no completion specification
1
complete -o default -o nospace -F f bar
complete: nosuch: no completion specification
1
`},
	{"complete quotes", `complete -W "it's" q; complete -p; complete -abc q; complete -p; complete -A function -A arrayvar q; complete -p; complete -X '!*.x' -P a -S b -G '*.c' -C cmd q; complete -p; complete -c -d -e -f -v -b 'a b'; complete -p 'a b'; complete -u -g -s -j -k q; complete -p q`, `complete -W 'it'\''s' q
complete -a -b -c q
complete -A arrayvar -A function q
complete -G '*.c' -P 'a' -S 'b' -X '!*.x' -C 'cmd' q
complete -b -c -d -e -f -v 'a b'
complete -g -j -k -s -u q
`},
	{"complete with invalid arguments", "complete -F f 2>/dev/null; echo $?; complete -x a 2>/dev/null; echo $?; complete -W 'a' 2>/dev/null; echo $?; complete -F 2>/dev/null; echo $?; complete -o nosuch a 2>&1; echo $?; complete -A nosuch a 2>&1; echo $?", `2
2
2
2
complete: nosuch: invalid option name
2
complete: nosuch: invalid action name
2
`},
	{"complete for no command", "complete -D -F f; complete -p -D; complete -E -W x; complete -p -E; complete -I -W z; complete -p -I; complete -r -D; complete -p -D 2>/dev/null; echo $?", `complete -F f -D
complete -W 'x' -E
complete -W 'z' -I
1
`},
	{"compopt", "compopt 2>/dev/null; echo $?; compopt -o nospace x 2>&1; echo $?; complete -W a x; compopt -o nospace x; complete -p x; compopt +o nospace x; complete -p x; compopt x; compopt -o nosuch x 2>/dev/null; echo $?", `1
compopt: x: no completion specification
1
complete -o nospace -W 'a' x
complete -W 'a' x
compopt +o bashdefault +o default +o dirnames +o filenames +o fullquote +o noquote +o nosort +o nospace +o plusdirs x
2
`},
}

func TestCompgen(t *testing.T) {
	for _, test := range compgenTests {
		t.Run(test.name, func(t *testing.T) {
			sh := newTestShell(t)
			out := filepath.Join(t.TempDir(), "out")
			sh.RunString("exec >" + quoteWord(out, 0) + "; cd " + quoteWord(t.TempDir(), 0) + "; " + test.in)
			data, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.ReplaceAll(string(data), "bsh: line 1: ", ""); got != test.want {
				t.Errorf("wrong output in %q:\nwant: %q\ngot:  %q", test.in, test.want, got)
			}
		})
	}
}

func TestCompleteSignals(t *testing.T) {
	sh := newTestShell(t)
	if status := sh.RunString(`[[ " "$(compgen -A signal)" " == *SIGHUP*SIGTERM*RETURN* ]]`); status != 0 {
		t.Errorf("status %d", status)
	}
}
