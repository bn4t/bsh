// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package qt

import (
	"errors"
	"io"
	"reflect"
	"testing"
)

type node struct {
	pos  pos
	name string
	kids []*node
	val  any
	m    map[string]int
}

type pos struct{ line int }

func TestCheckers(t *testing.T) {
	tree := func() *node {
		return &node{pos{1}, "a", []*node{{pos{2}, "b", nil, 3, map[string]int{"x": 1}}}, "v", nil}
	}
	change := func(fn func(n *node)) *node { n := tree(); fn(n.kids[0]); return n }
	loop := func() *node { n := tree(); n.kids[0].kids = []*node{n}; return n }
	ignore := reflect.TypeFor[pos]()
	for i, tc := range []struct {
		c  Checker
		ok bool
	}{
		{Equals(1, 1), true},
		{Equals(1, 2), false},
		{Equals[any](1, "1"), false},
		{Equals(error(nil), nil), true},
		{IsNil(nil), true},
		{IsNil(io.EOF), false},
		{IsNil((*node)(nil)), true},
		{IsNil([]int(nil)), true},
		{IsNil(tree()), false},
		{IsNotNil(tree()), true},
		{IsNotNil((*node)(nil)), false},
		{HasLen([]int{1}, 1), true},
		{HasLen("abc", 2), false},
		{Not(HasLen("abc", 2)), true},
		{Not(HasLen("abc", 3)), false},
		{StringContains("abc", "bc"), true},
		{StringContains("abc", "cb"), false},
		{ErrorIs(errors.Join(io.EOF), io.EOF), true},
		{ErrorIs(nil, io.EOF), false},
		{ErrorMatches(io.EOF, "E.F"), true},
		{ErrorMatches(io.EOF, "EO"), false},
		{ErrorMatches(nil, ".*"), false},
		{PanicMatches(func() { panic("oops") }, "o+ps"), true},
		{PanicMatches(func() { panic("oops") }, "x"), false},
		{PanicMatches(func() {}, ".*"), false},
		{ContentEquals([]int{1, 2, 2}, []int{2, 1, 2}), true},
		{ContentEquals([]int{1, 2, 2}, []int{2, 1, 1}), false},
		{ContentEquals([]int{1, 2, 2}, []int{2, 1}), false},
		{DeepEquals(tree(), tree()), true},
		{DeepEquals(loop(), loop()), true},
		{DeepEquals(tree(), loop()), false},
		{DeepEquals([]int{}, nil), false},
		{DeepEquals(tree(), change(func(n *node) { n.name = "c" })), false},
		{DeepEquals(tree(), change(func(n *node) { n.val = int8(3) })), false},
		{DeepEquals(tree(), change(func(n *node) { n.m["x"] = 2 })), false},
		{DeepEquals(tree(), change(func(n *node) { n.m = map[string]int{"y": 1} })), false},
		{DeepEquals(tree(), change(func(n *node) { n.pos.line = 9 })), false},
		{DeepEquals(tree(), change(func(n *node) { n.pos.line = 9 }), ignore), true},
		{DeepEquals(tree(), change(func(n *node) { n.name = "c" }), ignore), false},
	} {
		if msg := tc.c(); (msg == "") != tc.ok {
			t.Errorf("case %d: got %q, want success: %v", i, msg, tc.ok)
		}
	}
}
