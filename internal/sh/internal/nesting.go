// Copyright (c) 2026, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

package internal

import "io"

// NestingWriter is implemented by the writer which package expand passes to
// its Config.CmdSubst, reporting how deeply the command substitution is nested
// within the expansion, such as in arithmetic expressions or parameter
// expansions. Package interp counts these levels towards its limit of nested
// statements, as they are on the same Go stack.
type NestingWriter interface {
	io.Writer
	Nesting() int
}

// IntVars is implemented by the environment which package interp passes to
// package expand, for arithmetic on plain variables holding numbers.
type IntVars interface {
	// IntVar returns the value of a variable which holds a number.
	IntVar(name string) (int64, bool)
	// SetIntVar sets an existing plain variable to a number. It reports
	// false, changing nothing, if the variable must be set another way.
	SetIntVar(name string, val int64) bool
}

// ElemSetter is implemented by the environment which package interp passes
// to package expand, so that setting an element of an array does not take
// copying all of the others.
type ElemSetter interface {
	// SetElem sets an element of an existing variable: at key if assoc is
	// set, for an associative array, and at index otherwise. It reports
	// false, changing nothing, if the whole variable must be set instead.
	SetElem(name string, assoc bool, index int, key, val string) bool
}
