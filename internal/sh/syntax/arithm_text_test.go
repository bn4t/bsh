// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package syntax

import (
	"errors"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestArithmTexts(t *testing.T) {
	t.Parallel()
	pad := strings.Repeat("x ", 700) // more than fits in the read buffer
	tests := []struct{ in, want string }{
		{"echo $((1 $x))", "echo $((1 $x))"},
		{"echo $((  ))", "echo $(())"},
		{"((1 +)); echo b", "((1 +))\necho b"},
		{"((x=1))", "((x = 1))"},
		{"echo $[1 $x] b", "echo $((1 $x)) b"},
		{"echo ${x:1 +} ${x: 1 $n:2 +} ${x: }", "echo ${x: 1 +} ${x: 1 $n:2 +} ${x: }"},
		{"echo ${x:1?2 +:3:4 +}", "echo ${x: 1?2 +:3:4 +}"},
		{"for ((i=0 1; i <; i++ )); do b; done", "for ((i=0 1; i <; i++)); do b; done"},
		{"for ((;1 2;)); do b; done", "for (( ; 1 2; )); do b; done"},
		{"let 1 + 2; b", "let 1 + 2\nb"},
		{"let x=1 y+=$z", "let x=1 y+=$z"},
		{"let $x >f", "let $x >f"},
		{"let; b", "let\nb"},
		{"echo $((a); (b)) c", "echo $(\n\t(a)\n\t(b)\n) c"},
		{"((a); (b)); c", "(\n\t(a)\n\t(b)\n)\nc"},
		{"(((1 + 2)) )", "( ((1 + 2)) )"},
		{"echo $((1 \")\" ')' + ))", "echo $((1 \")\" ')' + ))"},
		{"echo $((" + pad + "$(b <<E\nfoo\nE\n)" + pad + "))", "echo $((" + pad + "$(b <<E\nfoo\nE\n)" + pad + "))"},
		{"echo $((" + pad + "); b) # c", "echo $(\n\t(" + strings.TrimSpace(pad) + ")\n\tb\n)"},
		{"echo $(($((1 +)) $((2 +)) +))", "echo $(($((1 +)) $((2 +)) +))"},
		{"echo `echo \\$((1 $x)) \\`b\\``", "echo $(echo $((1 $x)) $(b))"},
	}
	parser := NewParser(ArithmTexts(true))
	for _, test := range tests {
		for _, small := range []bool{false, true} {
			var f *File
			var err error
			if small {
				f, err = parser.Parse(iotest.OneByteReader(strings.NewReader(test.in)), "")
			} else {
				f, err = parser.Parse(strings.NewReader(test.in), "")
			}
			if err != nil {
				t.Errorf("%.100q: %v", test.in, err)
				continue
			}
			var sb strings.Builder
			if err := NewPrinter().Print(&sb, f); err != nil {
				t.Fatal(err)
			}
			if got := strings.TrimSuffix(sb.String(), "\n"); got != test.want {
				t.Errorf("wrong result for %.100q:\nwant: %s\ngot:  %s", test.in, test.want, got)
			}
		}
	}
}

func TestArithmTextsIncomplete(t *testing.T) {
	t.Parallel()
	parser := NewParser(ArithmTexts(true))
	for _, in := range []string{
		"echo $((1 +", "echo $((1 + (2))", "((1 $x\n", "echo ${x:1 +", "for ((1 2;",
		"echo $((a); b", "((a); b", "echo $[1 $x",
	} {
		_, err := parser.Parse(strings.NewReader(in), "")
		if err == nil || !IsIncomplete(err) {
			t.Errorf("%q: want an incomplete error, got %v", in, err)
		}
	}
	// Errors other than those of syntax aren't retried.
	want := errors.New("read failed")
	_, err := parser.Parse(iotest.TimeoutReader(iotest.OneByteReader(strings.NewReader("((1 $x"))), "")
	if err == nil {
		t.Errorf("want an error like %q", want)
	}
}

// Whatever is nested must not be parsed again and again.
func TestArithmTextsNested(t *testing.T) {
	t.Parallel()
	start := time.Now()
	parser := NewParser(ArithmTexts(true))
	for _, test := range []struct{ open, mid, close string }{
		{"$((", "1", " +))"}, {"$((1 ", "a", "))"}, {"$((", "a", ") )"}, {"((", "a", ") )"},
		{"$((", "a", ""}, {"((", "a", ""}, {"$[1 ", "a", "]"}, {"${x:1 ", "a", "}"},
		{"((a) $((", "a", "); b)"},
	} {
		src := "echo; " + strings.Repeat(test.open, 60) + test.mid + strings.Repeat(test.close, 60)
		parser.Parse(strings.NewReader(src), "")
		if time.Since(start) > 10*time.Second {
			t.Fatalf("%q took too long", test.open)
		}
	}
}
