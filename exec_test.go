//go:build unix

package main

import (
	"context"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// waitFor makes scripts wait for another process without relying on timing.
const waitFor = `waitfor() { until [ -e $1 ]; do sleep 0.01; done; }; `

// execTests run programs, jobs and signals in a shell of its own. $SH is the
// shell. The output is that of Bash 5.3, followed by how the shell ended if it
// wasn't with success.
var execTests = []struct {
	name, in, want string
	// loop runs the script in a loop too, which is then compiled.
	loop bool
}{
	{"a CHLD trap runs before wait is done", `trap 'echo chld' CHLD; sleep 0.02 & wait; echo a; sleep 0.02 & wait $!; echo b`, "chld\na\nchld\nb\n", false},
	// Programs which can't be run.
	{"directory", `./d; echo $?; exec 2>&1; /tmp; echo $?`, "s.sh: line 1: ./d: No such file or directory\n127\ns.sh: line 1: /tmp: Is a directory\n126\n", false},
	{"not executable", `echo 'echo hi' >f; chmod -x f; ./f; echo $?; chmod +x f; ./f; echo $?`, "s.sh: line 1: ./f: Permission denied\n126\nhi\n0\n", true},
	{"not executable in PATH", `mkdir p; echo 'echo p' >p/foo; PATH=p:$PATH; foo; echo $?`, "s.sh: line 1: p/foo: Permission denied\n126\n", false},
	{"directory in PATH", `mkdir -p p/foo q; printf '#!/bin/sh\necho q\n' >q/foo; chmod +x q/foo; PATH=p:q:$PATH; foo; echo $?`, "q\n0\n", false},
	{"binary", `printf '\177ELF\0\0\0' >f; chmod +x f; ./f; echo $?`, "s.sh: line 1: ./f: cannot execute binary file: Exec format error\n126\n", true},
	{"file as directory", `/etc/passwd/x; echo $?`, "s.sh: line 1: /etc/passwd/x: Not a directory\n126\n", true},
	{"long name", `f=$(printf 'x%.0s' {1..300}); ./$f 2>/dev/null; echo $?; $f 2>/dev/null; echo $?`, "126\n127\n", true},
	{"link loop", `ln -s loop loop; ./loop 2>/dev/null; echo $?`, "126\n", false},
	{"bad interpreter", `printf '#!/nonexistent/sh\n' >f; chmod +x f; ./f 2>err; echo $?; grep -c 'bad interpreter' err`, "126\n1\n", true},
	{"arguments too long", `x=$(printf '%*s' 5000000 ''); /bin/echo "$x" 2>/dev/null; echo $?`, "126\n", false},
	{"no shebang", `echo 'echo "$X-$Y"; f' >f; chmod +x f; f() { echo func; }; X=1; export Y=2; ./f; echo $?`, "-2\n./f: line 1: f: command not found\n127\n", true},
	{"no shebang, with a umask and limits", `printf 'umask; ulimit -Sn; ulimit -Sn 100; sh -c "ulimit -Sn"; umask 000' >f; chmod +x f; umask 077; (ulimit -Sn 200; ./f); umask; [ $(ulimit -Sn) = 100 ] && echo leaked; umask 022`, "0077\n200\n100\n0077\n", true},
	{"deleted directory", `mkdir d; cd d; rmdir ../d; /bin/echo hi; echo $?; x=$(/bin/echo y | cat); echo $x`, "hi\n0\ny\n", false},
	{"started in deleted directory", `mkdir d; cd d; rmdir ../d; "$SH" -c '/bin/echo hi' 2>/dev/null`, "hi\n", false},

	// How programs are found and run.
	{"tilde in PATH", `mkdir bin; printf '#!/bin/sh\necho here\n' >bin/foo; chmod +x bin/foo; PATH='~/bin:/usr/bin:/bin'; foo; type -p foo | sed "s|$HOME||"`, "here\n/bin/foo\n", false},
	{"type of a path", `mkdir -p p; >p/foo; chmod +x p/foo; type ./p/foo /bin/ls; command -v ./p/foo; type -P p/foo; type ./nosuch 2>/dev/null; echo $?`, "./p/foo is ./p/foo\n/bin/ls is /bin/ls\n./p/foo\np/foo\n1\n", true},
	{"argv0", `mkdir p; printf '#!/bin/sh\necho "$0"\n' >p/foo; chmod +x p/foo; cd p; ./foo; ../p/foo; PATH=.:$PATH; foo`, "./foo\n../p/foo\n./foo\n", false},
	{"command -p", `ls() { echo func; }; PATH=/nonexistent; command -p ls /dev/null; echo $?; command -p nosuch 2>/dev/null; echo $?; PATH=; command -p ls /dev/null`, "/dev/null\n0\n127\n/dev/null\n", false},
	{"_ in the environment", `env | grep -c '^_=/.*/env$'; sh -c 'echo $_' | grep -c '^/'`, "1\n1\n", true},
	{"umask of programs", `umask 027; sh -c umask; (umask 002; sh -c umask); sh -c umask; umask 077; touch f; ls -l f | cut -c1-10; rm f`, "0027\n0002\n0027\n-rw-------\n", true},
	{"umask of the shell", `umask 077; "$SH" -c 'umask; >x; touch y; ls -l x y | cut -c1-10'; umask 000; >z; ls -l z | cut -c1-10`, "0077\n-rw-------\n-rw-------\n-rw-rw-rw-\n", false},
	{"umask of parallel subshells", `for i in 1 2 3 4 5 6 7 8; do (umask 07$((i%8)); touch f$i; >g$i) & done; wait; ls -l f1 g1 f2 g2 f4 g4 f7 g7 | cut -c1-10`, "-rw----rw-\n-rw----r--\n-rw-----w-\n-rw-------\n-rw----rw-\n-rw----r--\n-rw-----w-\n-rw-------\n", false},
	{"inherited descriptors", `echo data >f; "$SH" -c 'cat <&5; read x; echo "$x"; echo hi >&9; sh -c "echo hi >&9"; exec 9>&-; sh -c "echo no >&9" 2>/dev/null' 5<f 9>g < <(echo in); cat g`, "data\nin\nhi\nhi\n", false},
	{"closed output", `/bin/echo x >&- 2>/dev/null; echo $?; x=$(/bin/echo x >&- 2>/dev/null); echo "$? [$x]"; sh -c 'echo err >&2' 2>&-; echo $?`, "1\n1 []\n1\n", true},
	{"limits", `ulimit -Sn 250; "$SH" -c 'ulimit -n; sh -c "ulimit -n"; ulimit -Sn 300; ulimit -n; sh -c "ulimit -n"'; (ulimit -Sn 60; sh -c 'ulimit -n'); ulimit -n; sh -c 'ulimit -n'`, "250\n250\n300\n300\n60\n250\n250\n", false},
	{"many files under a low limit", `ulimit -Sn 256; "$SH" -c 'for i in {1..150}; do { read x; echo "$x"; cat; } < <(sleep 0.2; echo $i) | { read y; /bin/echo $y; } & done | sort -n | tail -1' 2>&1`, "150\n", false},
	{"hard limit in subshell", `(ulimit -t 1000; ulimit -t); ulimit -t`, "1000\nunlimited\n", false},
	{"process limit", `"$SH" -c 'trap "echo bye" EXIT; ulimit -Su 1; /usr/bin/true; echo after' 2>/dev/null; echo $?`, "bye\n254\n", false},
	{"process limit in $(…)", `"$SH" -c 'ulimit -Su 1; x=$(/bin/echo x); echo after' 2>/dev/null; echo $?`, "254\n", false},

	// The exec builtin.
	{"exec -a", `(exec -a foo sh -c 'echo $0'); (exec -l sh -c 'echo $0'); (exec -l -a foo sh -c 'echo $0'); (exec -- sh -c 'echo $0')`, "foo\n-sh\n-foo\nsh\n", true},
	{"exec -c", `export X=1; (exec -c /usr/bin/env); echo $?`, "0\n", true},
	{"exec -z", `exec -z foo 2>/dev/null; echo $?`, "2\n", false},
	{"exec of no program", `(exec nosuch; echo after); echo $?; exec /tmp; echo after`, "s.sh: line 1: exec: nosuch: not found\n127\ns.sh: line 1: /tmp: Is a directory\nexit status 126", false},
	{"execfail", `shopt -s execfail; exec nosuch 2>/dev/null; echo $?; exec /tmp 2>/dev/null; echo $?`, "127\n126\n", true},
	{"exec keeps the process", `echo $$ >a; exec sh -c 'echo $$ >b; cmp a b && echo same'`, "same\n", false},
	{"exec without the EXIT trap", `trap 'echo bye' EXIT; exec sh -c 'echo hi'`, "hi\n", false},
	{"exec with signals", `trap '' USR1; trap 'echo x' USR2; exec sh -c 'kill -USR1 $$; echo ok; kill -TERM $$'`, "ok\nsignal: terminated", false},
	{"exec with files", `echo in >f; exec 3<f 4>g; umask 077; exec sh -c 'cat <&3 >&4; umask; cat g'`, "0077\nin\n", false},
	{"last command of -c", `"$SH" -c 'echo $$ >a; sh -c "echo \$\$ >b"'; cmp a b && echo same`, "same\n", false},
	{"exec closes files", `mkfifo ff; cat ff & exec 3>ff 4>&3; echo a >&4; exec 3>&-; echo b >&4; exec 4>/dev/null; wait; echo ok`, "a\nb\nok\n", false},
	{"exec with process substitution", `exec 3>&1 > >(sed 's/^/x /'); echo a; exec >&3; wait; echo b`, "x a\nb\n", false},

	// Exported functions.
	{"export -f", "f() {\n  if [ \"$1\" ]; then\n    cat <<E\nhere $1\nE\n  fi\n}\nexport -f f; \"$SH\" -c 'f x; g() { f y; }; g'; echo a | xargs \"$SH\" -c 'f $0'; env | grep -c '^BASH_FUNC_f%%=() {'", "here x\nhere y\nhere a\n1\n", false},
	{"export -f of a new definition", `f() { echo 1; }; export -f f; f() { echo 2; }; "$SH" -c f; unset -f f; "$SH" -c f 2>/dev/null; echo $?`, "2\n127\n", true},
	{"declare -fx", `f() { echo 1; }; declare -fx f; "$SH" -c f; declare -F f; declare -F; export -nf f; "$SH" -c f 2>/dev/null; echo $?`, "1\nf\ndeclare -fx f\n127\n", false},
	{"export -f in a subshell", `f() { echo 1; }; (export -f f; "$SH" -c f); "$SH" -c f 2>/dev/null; echo $?`, "1\n127\n", true},
	{"export -f to a script without a shebang", `f() { echo "f $X"; }; export -f f; X=5; printf 'f; X=1; f' >i; chmod +x i; ./i`, "f \nf 1\n", true},

	// The hash table.
	{"hash -p", `hash -p /bin/echo foo; foo hi; type foo; command -v foo; type -t foo; hash -t foo; hash -d foo; foo 2>/dev/null; echo $?`, "hi\nfoo is hashed (/bin/echo)\n/bin/echo\nfile\n/bin/echo\n127\n", true},
	{"hash remembers", `mkdir p q; mk() { printf '#!/bin/sh\necho '$1'\n' >$1/foo; chmod +x $1/foo; }; mk q; PATH=$PWD/p:$PWD/q:$PATH; foo; mk p; foo; hash -r; foo; rm p/foo; foo`, "q\nq\np\nq\n #Bash doesn't look for a removed program again", false},
	{"hash of subshells", `(cat /dev/null); hash; x=$(cat /dev/null); hash; cat /dev/null | cat; hash`, "hash: hash table empty\nhash: hash table empty\nhash: hash table empty\n", false},
	{"set +h", `set +h; cat /dev/null; hash 2>/dev/null; echo $?; hash cat 2>/dev/null; echo $?`, "1\n1\n", false},

	// Process substitutions.
	{"output of >(…) in $(…)", `x=$(echo hi > >(cat)); echo "[$x]"; x=$(/bin/echo hi > >(tr a-z A-Z)); echo "[$x]"`, "[hi]\n[HI]\n", true},
	{"process substitution read twice", `f() { cat $1; cat $1; }; f <(echo a); cat <(echo b) <(cat <(echo c))`, "a\nb\nc\n", true},
	{"process substitution and descriptors", `echo f >f; exec 63<f; cat <(echo a) <(echo b); cat <&63`, "a\nb\nf\n", false},
	{"process substitution before redirections", `echo a | tee >(sed 's/^/x /') >/dev/null`, "x a\n", true},
	{"process substitution at the end", `exec > >(sed 's/^/x /'); echo a; echo b`, "x a\nx b\n", false},
	{"process substitution with commands at the end", `exec > >(while read x; do sleep 0.01; echo "got $x"; done; echo end); echo a; echo b`, "got a\ngot b\nend\n", false},
	{"process substitution without end", `while read x; do echo $x; break; done < <(echo a; exec sleep 3 2>/dev/null)`, "a\n", false},
	{"substitutions before redirections", `exec 3>&1; true $(echo a >&2) 2>/dev/null; echo in | true $(cat >&3) </dev/null; x=$(echo b >&3) 3>/dev/null; declare y=$(echo c >&2) 2>/dev/null; y=$(echo d >&2) true 2>/dev/null`, "a\nin\nb\nc\nd\n", true},

	// Command substitutions wait for all writers.
	{"background job in $(…)", `x=$( (sleep 0.1; echo late) & echo hi); echo $x; x=$(sh -c '(sleep 0.1; echo late) & echo hi'); echo $x`, "hi late\nhi late\n", false},

	// PIPESTATUS.
	{"PIPESTATUS", `s() { echo "$? ${PIPESTATUS[*]}"; }; (exit 4); s; false | true; [[ a = b ]]; s; false | true; ((0)); s; false | true; declare y=1; s; false | true; let 0; s; false | true; { true; }; s; false | true; >/dev/null; s; false | true; 2>/dev/null </nonexistent; s; ! false; s`, "4 4\n1 1\n1 1\n0 0\n1 1\n0 0\n0 0\n1 1\n0 1\n", false},
	{"PIPESTATUS in a loop", `false | true; a="${PIPESTATUS[*]}"; [[ a = b ]]; b="${PIPESTATUS[*]}"; ((0)); c="${PIPESTATUS[*]}"; (exit 3); echo "$a $b $c ${PIPESTATUS[*]}"`, "1 0 1 1 3\n", true},
	{"PIPESTATUS after a trap", `trap 'true | true | true' USR1; sh -c "kill -USR1 $$" | (sleep 0.1; exit 3); echo "${PIPESTATUS[*]}"`, "0 3\n", true},

	// Process IDs.
	{"$! is a process ID", `f() { :; }; f & echo $! | grep -c '[^0-9]'; : | : & echo $! | grep -c '[^0-9]'; wait $!; echo $?`, "0\n0\n0\n", true},
	{"$! of a program", `sh -c 'echo $$ >f' >/dev/null 2>&1 & p=$!; wait $p; [ $(cat f) = $p ] && echo same`, "same\n", true},
	{"BASHPID", `[ $BASHPID = $$ ] && echo same; { echo $BASHPID >f; } & p=$!; wait; [ $(cat f) = $p ] && echo same; for i in 1 2 3; do (echo $BASHPID); done | sort -u | wc -l | tr -d ' '; [ $(echo $BASHPID) = $BASHPID ] || echo differs`, "same\nsame\n3\ndiffers\n", true},
	{"BASH_SUBSHELL of jobs", `(echo $BASH_SUBSHELL) & wait; { echo $BASH_SUBSHELL; } & wait; (echo $BASH_SUBSHELL) | cat; (trap 'echo t' EXIT; echo $BASH_SUBSHELL) >f | cat; cat f; (trap 'echo t' EXIT; echo $BASH_SUBSHELL) >f & wait; cat f`, "1\n1\n1\n1\nt\n1\nt\n", true},

	// wait.
	{"wait for unknown processes", `(exit 3) & wait 99999 $! 2>/dev/null; echo $?; wait $! 99999; echo $?; wait foo 2>/dev/null; echo $?`, "3\ns.sh: line 1: wait: pid 99999 is not a child of this shell\n127\n1\n", false},
	{"wait after wait", `(exit 3) & p=$!; wait $p; echo $?; wait $p; echo $?; wait; wait $p 2>/dev/null; echo $?`, "3\n3\n127\n", false},
	{"wait -n with IDs", waitFor + `(waitfor go; exit 3) & a=$!; (exit 4) & b=$!; wait -n $b; echo $?; >go; wait -n $a; echo $?; wait -n $a $b; echo $?; wait -n 99999 2>/dev/null; echo $?`, "4\n3\n3\n127\n", false},
	{"wait -n -p", waitFor + `(waitfor go; exit 3) & a=$!; (exit 4) & b=$!; wait -n -p v; echo $?; [ $v = $b ] && echo ok; >go; wait -n -p v; echo $?; [ $v = $a ] && echo ok; wait -n -p v; echo "$? ${v-unset}"`, "4\nok\n3\nok\n127 unset\n", false},
	{"wait -p", `v=1; (exit 4) & wait -p v; echo "$? ${v-unset}"; (exit 5) & wait -p v $!; echo $?; [ $v = $! ] && echo ok`, "0 unset\n5\nok\n", false},

	// jobs, disown and kill.
	{"jobs -r and -s", `sleep 5 & sleep 6 & jobs -r; jobs -s; jobs %1; jobs %3 2>/dev/null; echo $?; kill %1 %?6; wait %1; echo $?; wait %2; echo $?`, "[1]-  Running                    sleep 5 &\n[2]+  Running                    sleep 6 &\n[1]-  Running                    sleep 5 &\n1\n143\n143\n", false},
	{"jobs in subshells", `sleep 5 & sleep 6 & (jobs); jobs -p | wc -l | tr -d ' '; echo "$(jobs | grep -c sleep)"; kill $(jobs -p); wait $!; echo $?`, "2\n2\n143\n", false},
	{"$! after jobs in subshells", `for i in 1 2 3; do sleep 0 & done; x=$(jobs -p | tail -1); jobs -p | cat >/dev/null; [ $x = $! ] && echo same; wait $!; echo $?`, "same\n0\n", true},
	{"disown", `sleep 5 & p=$!; disown -h; jobs -p | grep -c $p; disown -r; jobs; disown 2>/dev/null; echo $?; kill $p`, "1\n1\n", false},
	{"kill -l", `kill -l 9; kill -l TERM; kill -l 143; kill -l SIGHUP; kill -l 0; kill -l 99 2>/dev/null; echo $?; kill -l | grep -c SIGTERM`, "KILL\n15\nTERM\n1\nEXIT\n1\n1\n", true},
	{"kill of a missing process", `kill -0 99999999 2>/dev/null; echo $?; kill abc 2>/dev/null; echo $?; kill 2>/dev/null; echo $?`, "1\n1\n2\n", true},

	// Signals which end the shell.
	{"kill $$", `kill $$; echo no`, "signal: terminated", false},
	{"kill -HUP $$", `trap 'echo bye' EXIT; kill -HUP $$; echo no`, "bye\nsignal: hangup", false},
	{"kill -INT $$", `kill -INT $$; echo no`, "signal: interrupt", false},
	{"kill -ALRM $$", `kill -ALRM $$; echo no`, "signal: alarm clock", false},
	{"kill -KILL $$", `trap 'echo bye' EXIT; kill -9 $$; echo no`, "signal: killed", false},
	{"kill -QUIT $$", `kill -QUIT $$; echo yes`, "yes\n", false},
	{"kill of the shell by a subshell", `f() { echo err; kill -TERM $$; }; x=$(f); echo no`, "signal: terminated", false},
	{"kill of the shell while it waits", `(kill -TERM $$) & sleep 5; echo no`, "signal: terminated", false},
	{"interrupted program", `sh -c "kill -INT $$; kill -INT \$\$; sleep 5"; echo no`, "signal: interrupt", false},
	{"interrupted program which goes on", `sh -c "trap 'echo handled; exit 0' INT; kill -INT $$; sleep 0.1; kill -INT \$\$; sleep 5"; echo next`, "handled\nnext\n", false},
	{"signals ignored at start", `(trap '' INT; exec "$SH" -c 'kill -INT $$; echo survived; sh -c "kill -INT \$\$; echo child"'); echo $?`, "survived\nchild\n0\n", false},
	{"ignored CHLD", `trap '' CHLD; sh -c 'exit 3'; echo $?; (exit 4) & wait $!; echo $?`, "3\n4\n", true},

	// Signals and traps of subshells.
	{"kill $BASHPID", `(trap 'echo sub' TERM; kill $BASHPID; echo after); { (kill $BASHPID; echo no); } 2>/dev/null; echo $?`, "sub\nafter\n143\n", true},
	{"EXIT traps of subshells", `(trap 'echo t' EXIT; echo q; exit 4); echo $?; { trap 'echo t2' EXIT; echo q2; } | cat; { trap 'echo t3' EXIT; } & wait; x=$(trap 'echo t4' EXIT; echo q4); echo $x`, "q\nt\n4\nq2\nt2\nt3\nq4 t4\n", true},
	{"EXIT trap of a killed job", waitFor + `{ trap 'echo t' EXIT; >ready; sleep 5 >/dev/null 2>&1; } & waitfor ready; kill $!; wait $!; echo $?`, "t\n143\n", false},
	{"trap in a job", waitFor + `{ trap 'echo t; exit 5' TERM; >ready; while :; do sleep 0.01; done; } & waitfor ready; kill $!; wait $!; echo $?`, "t\n5\n", false},
	{"trap in a job which waits", waitFor + `(trap 'echo t; exit 7' TERM; sleep 5 >/dev/null 2>&1 & >ready; wait; echo no) & waitfor ready; kill $!; wait $!; echo $?`, "t\n7\n", false},
	{"ignored signal in a job", waitFor + `{ trap '' TERM; >ready; waitfor go; echo survived; } & waitfor ready; kill $!; >go; wait $!; echo $?`, "survived\n0\n", false},
	{"interrupts of background programs", `sh -c 'kill -INT $$; echo survived' & wait; sh -c 'kill -INT $$; echo no'; echo $?`, "survived\n130\n", true},

	// Job control in scripts.
	{"set -m", `set -m; sh -c 'exit 7' & fg %1; echo $?; set +m; sleep 0 & fg 2>/dev/null; echo $?`, "sh -c 'exit 7'\n7\n1\n", false},
	{"kill of process groups", waitFor + `set -m; sh -c 'sleep 5 & >ready; sleep 5' & p=$!; waitfor ready; kill -- -$p; wait $p; echo $?; { >ready2; sleep 5; echo no; } & p=$!; waitfor ready2; kill -- -$p; wait $p; echo $?`, "143\n143\n", false},
	{"process groups", `set -m; sleep 5 & ps -o pgid= -p $! | tr -d ' ' >f; [ $(cat f) = $! ] && echo own; kill $!; set +m; sleep 5 & ps -o pgid= -p $! | tr -d ' ' >f; [ $(cat f) = $! ] || echo shared; kill $!`, "own\nshared\n", false},
	{"programs started at the end", waitFor + `for i in 1 2 3 4 5; do "$SH" -c "sh -c '>a$i' &"; "$SH" -c "(sh -c '>b$i' &)"; done; for i in 1 2 3 4 5; do waitfor a$i; waitfor b$i; done; echo ok`, "ok\n", false},
	{"programs outlive the shell", waitFor + `"$SH" -c 'sh -c "until [ -e go ]; do sleep 0.01; done; echo late >f; >done" & exit 0'; >go; waitfor done; cat f`, "late\n", false},
}

// TestExec runs [execTests]. To see what another shell does, such as Bash, set
// BSH_TEST_SHELL to its path.
func TestExec(t *testing.T) {
	t.Parallel()
	shell := os.Getenv("BSH_TEST_SHELL")
	if shell == "" {
		shell = os.Args[0]
	}
	run := func(t *testing.T, script, want string) {
		t.Parallel()
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "s.sh"), []byte(script), 0o666); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, shell, "s.sh")
		cmd.Dir = dir
		cmd.Env = []string{
			"BSH_TEST_MAIN=1",
			"SH=" + shell,
			"HOME=" + dir,
			"TMPDIR=" + dir,
			"PATH=/usr/bin:/bin:/usr/sbin:/sbin",
			"GOMAXPROCS=2",
		}
		cmd.WaitDelay = time.Second
		out, err := cmd.CombinedOutput()
		got := string(out)
		if err != nil {
			got += err.Error()
		}
		want, _, _ = strings.Cut(want, " #")
		if got != want {
			t.Errorf("wrong output of %s\nwant: %q\ngot:  %q", script, want, got)
		}
	}
	for _, test := range execTests {
		if strings.Contains(test.in, "ulimit -Su") && os.Getuid() == 0 {
			continue // the limit doesn't apply to root
		}
		if strings.Contains(test.in, "kill -INT") && signal.Ignored(os.Interrupt) {
			continue // as when the tests run in the background, so the scripts ignore it too
		}
		t.Run(test.name, func(t *testing.T) { run(t, test.in, test.want) })
		if test.loop {
			t.Run(test.name+" compiled", func(t *testing.T) {
				run(t, "for ((n = 0; n < 8; n++)); do "+test.in+"; done", strings.Repeat(test.want, 8))
			})
		}
	}
}
