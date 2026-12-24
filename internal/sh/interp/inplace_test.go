package interp_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bn4t/bsh/internal/sh/interp"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

func runScript(t testing.TB, dir, src string) string {
	t.Helper()
	file, err := syntax.NewParser().Parse(strings.NewReader(src), "")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	r, err := interp.New(interp.StdIO(nil, &out, &out), interp.Dir(dir))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background(), file); err != nil {
		out.WriteString(err.Error())
	}
	return out.String()
}

// TestAssignInPlace checks that modifying a variable in place never shows
// through a copy of it, such as that of a subshell.
func TestAssignInPlace(t *testing.T) {
	t.Parallel()
	long := `s=$(printf '%200s' x); `
	for _, tc := range []struct{ name, src, want string }{
		{"Copy", `a=(1 2); a+=(3); b=("${a[@]}"); a[0]=x; b[1]=y; a+=(4); echo "${a[@]} ${b[@]}"`, "x 2 3 4 1 y 3\n"},
		{"Subshell", `a=(1); a+=(2); (a[0]=x; a+=(3); echo "${a[@]}"); a+=(4); echo "${a[@]}"`, "x 2 3\n1 2 4\n"},
		{"SubshellAssoc", `declare -A m; m[a]=1; (m[a]=2; m[b]=3; echo "${m[@]}"); echo "${m[@]}"`, "2 3\n1\n"},
		{"NestedSubshell", `a=(1); a+=(2); (a+=(3); (a[0]=x; a+=(4); echo "${a[@]}"); a+=(5); echo "${a[@]}"); a+=(6); echo "${a[@]}"`, "x 2 3 4\n1 2 3 5\n1 2 6\n"},
		{"Function", `f() { local a=(9); a+=(8); g; echo "${a[@]}"; }; g() { a[0]=x; b+=(2); }; a=(1); b=(1); f; echo "${a[@]} ${b[@]}"`, "x 8\n1 1 2\n"},
		{"Global", `f() { local -a a=(1 2); declare -ga a; a[0]=x; echo "${a[@]}"; }; a=(5); f; a+=(6); echo "${a[@]}"`, "x 2\n1 2 6\n"},
		{"Sparse", `a=(1); a[5]=x; a[3]=y; a+=(z); a[1]=b; a[2]=c; a[4]=d; echo "${!a[@]}: ${a[@]}"`, "0 1 2 3 4 5 6: 1 b c y d x z\n"},
		{"ReadOnly", `a=(1 2); a+=(3); readonly a; (a[0]=x); echo "${a[@]}"`, "a: readonly variable\n1 2 3\n"},
		{"String", long + `t=$s; s+=a; u=$s; (s+=b; echo "${s: -2}"); s+=c; echo "${t: -1} ${u: -2} ${s: -3}"`, "ab\nx xa xac\n"},
		{"StringSelf", long + `s+=$s; s+=$s; echo ${#s}`, "800\n"},
		{"ForLoopStatus", `for ((i = 0; i < 3; i++)); do false; done; echo "$? $i"`, "1 3\n"},
		{"ForLoopArithm", `s=0; a=(0 1 2); for ((i = 0; i < 3; i++)); do ((s += a[i])); done; echo $s`, "3\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := runScript(t, t.TempDir(), tc.src)
			if got != tc.want {
				t.Errorf("%s\ngot:  %q\nwant: %q", tc.src, got, tc.want)
			}
		})
	}
}

// TestAssignInPlaceBackground runs a job which reads arrays while the shell
// modifies them, for the race detector.
func TestAssignInPlaceBackground(t *testing.T) {
	t.Parallel()
	got := runScript(t, t.TempDir(), `
declare -A m; a=(); s=
for i in {1..200}; do a+=($i); m[$i]=$i; s+=x; done
for j in 1 2 3; do
	{ t=0; for i in "${a[@]}"; do ((t += i)); done; a[0]=x; m[1]=y; s+=y; echo "$t ${#m[@]} ${#s}"; } &
	for i in {0..199}; do a[$i]=0; done
	for i in {1..200}; do m[k$i]=0; s+=z; done
	wait
	for i in {0..199}; do a[$i]=$((i + 1)); unset "m[k$((i + 1))]"; done
done
`)
	if want := "20100 200 201\n20100 200 401\n20100 200 601\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestReadAhead checks that read leaves everything after a line to others
// using the same file.
func TestReadAhead(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	long := strings.Repeat("0123456789", 500)
	data := "one two\nthree\\\nfour\n" + long + "\nab\ncd\nlast"
	if err := os.WriteFile(filepath.Join(dir, "in"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, src, want string }{
		{"Lines", `while read x y; do echo "${#x} $y"; done; echo "${#x}"`, "3 two\n9 \n5000 \n2 \n2 \n4\n"},
		{"Raw", `read -r x; read -r x; read -r y; echo "$x|$y"`, "three\\|four\n"},
		{"Chars", `read -n 2 x; read -d t y; read z; echo "$x|$y|$z"`, "on|e|wo\n"},
		{"Program", `read x; read y; read z; head -c 3; read x; echo "[$x]"`, "ab\n[cd]\n"},
		{"Subshell", `read x; (read y; echo "$y"); read z; echo "${#z}"`, "threefour\n5000\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := runScript(t, dir, "{ "+tc.src+"; } <in"); got != tc.want {
				t.Errorf("%s\ngot:  %q\nwant: %q", tc.src, got, tc.want)
			}
		})
	}
}

// BenchmarkScripts runs loops over what scripts do the most.
func BenchmarkScripts(b *testing.B) {
	for _, bc := range []struct{ name, src string }{
		{"Arithm", `for ((i = 0; i < 1000; i++)); do ((n += i)); done`},
		{"Test", `i=0; while [ $i -lt 1000 ]; do i=$((i + 1)); done`},
		{"Assign", `for i in {1..1000}; do x="a$i"; y=${x#a}; done`},
		{"Func", `f() { local a=$1; r=$((a + 1)); }; for i in {1..1000}; do f $i; done`},
		{"Match", `for i in {1..1000}; do case $i in a*) ;; *9) ;; esac; [[ $i =~ ^[0-9]+$ ]]; done`},
		{"Array", `for i in {1..1000}; do a+=($i); a[i / 2]=x; done`},
		{"Assoc", `declare -A m; for i in {1..1000}; do m[$i]=$i; done`},
		{"Append", `for i in {1..1000}; do s+=0123456789; done`},
		{"Read", `for i in {1..1000}; do echo "line $i"; done >in; while read -r x y; do :; done <in`},
	} {
		b.Run(bc.name, func(b *testing.B) {
			dir := b.TempDir()
			for b.Loop() {
				if out := runScript(b, dir, bc.src); out != "" {
					b.Fatal(out)
				}
			}
		})
	}
}
