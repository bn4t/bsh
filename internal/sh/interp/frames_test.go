// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package interp_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bn4t/bsh/internal/sh/interp"
	"github.com/bn4t/bsh/internal/sh/syntax"
)

// TestBashSource checks BASH_SOURCE, FUNCNAME and BASH_LINENO across a
// script, a file it sources, and functions defined in each, against what
// bash 5 prints for the same files.
func TestBashSource(t *testing.T) {
	dir := t.TempDir()
	lib := "echo \"lib: ${BASH_SOURCE[*]} | ${FUNCNAME[*]-none} | ${BASH_LINENO[*]}\"\n" +
		"libf() { echo \"libf: ${BASH_SOURCE[*]} | ${FUNCNAME[*]} | ${BASH_LINENO[*]}\"; }\n"
	if err := os.WriteFile(filepath.Join(dir, "lib.sh"), []byte(lib), 0o644); err != nil {
		t.Fatal(err)
	}
	main := "echo \"main: ${BASH_SOURCE[*]} | ${FUNCNAME[*]-none}\"\n" +
		"source ./lib.sh\n" +
		"f() { libf; }\n" +
		"f\n" +
		"g() { source ./lib.sh; }\n" +
		"g\n"
	file, err := syntax.NewParser().Parse(strings.NewReader(main), "main.sh")
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	r, err := interp.New(interp.StdIO(nil, &out, &out), interp.Dir(dir))
	if err != nil {
		t.Fatal(err)
	}
	r.SetMainFile("main.sh")
	if err := r.Run(context.Background(), file); err != nil {
		t.Fatal(err)
	}
	want := "main: main.sh | none\n" +
		"lib: ./lib.sh main.sh | none | 2 0\n" +
		"libf: ./lib.sh main.sh main.sh | libf f main | 3 4 0\n" +
		"lib: ./lib.sh main.sh main.sh | source g main | 5 6 0\n"
	if got := out.String(); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}
