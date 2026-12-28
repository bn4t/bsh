package shell

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/bn4t/bsh/internal/history"
)

func histShell(t *testing.T, cmds ...string) *Shell {
	t.Helper()
	sh := newTestShell(t)
	h, err := history.Open(filepath.Join(t.TempDir(), "h.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	sh.hist = h
	sh.runner.SetOption("histexpand", true) // as in interactive shells
	for _, cmd := range cmds {
		if _, err := h.Add(context.Background(), history.Entry{Command: cmd}); err != nil {
			t.Fatal(err)
		}
	}
	return sh
}

// The expected results are bash's.
func TestHistoryExpansion(t *testing.T) {
	sh := histShell(t,
		"echo /usr/lib/foo.tar.gz second",
		`ls "a b" $x > /dev/null 2>&1`,
		"cd",
		"echo one two three",
	)
	for _, tc := range []struct{ in, want string }{
		// Events.
		{"!!", "echo one two three"},
		{"!!!!", "echo one two threeecho one two three"},
		{"!-2", "cd"},
		{"!2", `ls "a b" $x > /dev/null 2>&1`},
		{"!l x", `ls "a b" $x > /dev/null 2>&1 x`},
		{"!?usr", "echo /usr/lib/foo.tar.gz second"},
		{"!?usr? x", "echo /usr/lib/foo.tar.gz second x"},
		{"!?? x", "echo /usr/lib/foo.tar.gz second x"}, // the last search again
		{"echo a b !#:1", "echo a b a"},
		{"echo !#", "echo echo "},
		{"echo <!$", "echo <three"},
		{`echo "a !!"`, `echo "a echo one two three"`},
		{`echo "a !e"`, `echo "a echo one two three"`},

		// Words.
		{"!$", "three"},
		{"!^", "one"},
		{"!*", "one two three"},
		{"!:0", "echo"},
		{"!!$", "three"},
		{"!$!$", "threethree"},
		{"!!-2", "echo one two"},
		{"!!:-", "echo one two"},
		{"!:1-", "one two"},
		{"!:-2", "echo one two"},
		{"!:2*", "two three"},
		{"!!:^-$", "one two three"},
		{"!:$-1", "three-1"},
		{"!cd:* x", " x"},
		{"!l:1", `"a b"`},
		{"!l:*", `"a b" $x > /dev/null 2>&1`},
		{"!?second?:%", "second"},
		{"!?usr?:%", "/usr/lib/foo.tar.gz"},
		{"!?usr?:1", "/usr/lib/foo.tar.gz"},

		// Modifiers.
		{"!1:1:h", "/usr/lib"},
		{"!1:1:h:h:h", ""},
		{"!1:1:t", "foo.tar.gz"},
		{"!1:1:r", "/usr/lib/foo.tar"},
		{"!1:1:e", ".gz"},
		{"!1:1:t:r:r", "foo"},
		{"!cd:e", "cd"},
		{"!!:q", "'echo one two three'"},
		{"!!:x", "'echo' 'one' 'two' 'three'"},
		{"!l:1:q", `'"a b"'`},
		{"!!:s/one/ONE/", "echo ONE two three"},
		{"!!:s/one/ONE", "echo ONE two three"},
		{"!!:s,one,/x/, y", "echo /x/ two three y"},
		{`!!:s/one/c\/d/`, "echo c/d two three"},
		{"!!:s/one/&&/", "echo oneone two three"},
		{`!!:s/one/[\&]/`, "echo [&] two three"},
		{"!!:&", "echo [&] two three"}, // the last substitution again
		{"!!:gs/o/0/", "ech0 0ne tw0 three"},
		{"!!:as/o/0/:s/e/E/", "Ech0 0ne tw0 three"},
		{"!!:Gs/e/E/", "Echo onE two thrEe"},
		{"!!:*:s/one/1/", "1 two three"},
		{"^one^ONE", "echo ONE two three"},
		{"^one^ONE^ more", "echo ONE two three more"},
		{"^one", "echo  two three"},

		// What isn't one.
		{"echo a! b", ""},
		{"echo a!;echo b", ""},
		{"echo a!|cat", ""},
		{"echo a!=b", ""},
		{`echo "a!"`, ""},
		{"echo '!!'", ""},
		{`echo \!!`, ""},
		{`echo "\!!"`, ""},
		{`echo $'a\'!!'`, ""},
		{"echo [!a]* [[!b]*", ""},
		{"echo $! ${!x}", ""},
		{"echo !(b)", ""},
		{"echo # !!", ""},
		{"echo a # !!\n!!", "echo a # !!\necho one two three"},
		{"echo a#!!", "echo a#echo one two three"},
		{"cat <<E\n!!\nE", ""},
		{"cat <<-'E F' <<G; !cd\n!!\n\tE F\n!!\nG\n!cd", "cat <<-'E F' <<G; cd\n!!\n\tE F\n!!\nG\ncd"},
		{"cat <<< x\n!cd", "cat <<< x\ncd"},
		{"echo $((1<<2))\n!cd", "echo $((1<<2))\ncd"},
	} {
		got, err := sh.expandHistory(tc.in)
		if tc.want == "" && tc.in[0] != '!' {
			if err != nil || got.changed || got.line != tc.in {
				t.Errorf("%q expanded to %+v, %v", tc.in, got, err)
			}
			continue
		}
		if err != nil || !got.changed || got.line != tc.want {
			t.Errorf("%q = %q, %v; want %q", tc.in, got.line, err, tc.want)
		}
	}

	if got, err := sh.expandHistory("!!:s/one/ONE/:p"); err != nil || !got.printOnly || got.line != "echo ONE two three" {
		t.Errorf(":p = %+v, %v", got, err)
	}
	for in, want := range map[string]string{
		"!99":             "!99: event not found",
		"!-99":            "!-99: event not found",
		"echo !nosuch:1":  "!nosuch: event not found",
		"!?nosuch?":       "!?nosuch?: event not found",
		`echo !"x"`:       `!"x": event not found`,
		"!{-2}":           "!{: event not found",
		"!!:5":            ":5: bad word specifier",
		"!!:3-9":          ":3-9: bad word specifier",
		"!!:4*":           ":4*: bad word specifier",
		"!!:s/nosuch/x/":  ":s/nosuch/x/: substitution failed",
		"^nosuch^x":       ":s^nosuch^x: substitution failed",
		"!!:z":            "z: unrecognized history modifier",
		"!!:t:":           ": unrecognized history modifier",
		"!!:s/one/x/:&":   ":s/one/x/:&: substitution failed",
		"echo !!:s/one/x": "",
	} {
		_, err := sh.expandHistory(in)
		if want == "" && err != nil || want != "" && (err == nil || err.Error() != want) {
			t.Errorf("%q: error %v, want %s", in, err, want)
		}
	}
	fresh := &histExpander{hist: sh.hist}
	if _, err := fresh.expand("!!:&"); err == nil || err.Error() != ":&: no previous substitution" {
		t.Errorf("!!:& = %v", err)
	}
}

// Commands which other shells run meanwhile aren't what !! is about.
func TestHistoryExpansionOfOwnSession(t *testing.T) {
	sh := histShell(t, "echo old")
	path := sh.hist.Path()
	open := func() *history.Store {
		h, err := history.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { h.Close() })
		return h
	}
	ctx := context.Background()
	h1, h2 := open(), open()
	for _, h := range []*history.Store{h1, h2} {
		if _, err := h.Search(ctx, history.Query{}); err != nil {
			t.Fatal(err)
		}
	}
	h1.Add(ctx, history.Entry{Command: "echo mine"})
	h2.Add(ctx, history.Entry{Command: "echo other"})
	sh.hist = h1
	for in, want := range map[string]string{"!!": "echo mine", "!-2": "echo old", "!3": "echo other"} {
		if got, err := sh.expandHistory(in); err != nil || got.line != want {
			t.Errorf("%s = %q, %v; want %q", in, got.line, err, want)
		}
	}
}
