// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

// Package qt has assertions for tests, like qt.Assert(t, qt.Equals(got, want)).
package qt

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Checker is a condition to assert. It returns an empty string if the
// condition holds, or else what is wrong.
type Checker func() string

// Commentf returns a comment to show if an assertion fails.
func Commentf(format string, args ...any) fmt.Stringer { return comment{format, args} }

type comment struct {
	format string
	args   []any
}

func (c comment) String() string { return fmt.Sprintf(c.format, c.args...) }

// Check fails the test if the condition doesn't hold, but lets it go on.
func Check(t testing.TB, c Checker, comments ...any) bool {
	t.Helper()
	msg := c()
	if msg == "" {
		return true
	}
	for _, comment := range comments {
		msg += fmt.Sprintf("\ncomment: %v", comment)
	}
	t.Error(msg)
	return false
}

// Assert is like [Check], but ends the test.
func Assert(t testing.TB, c Checker, comments ...any) bool {
	t.Helper()
	if !Check(t, c, comments...) {
		t.FailNow()
	}
	return true
}

func check(ok bool, format string, args ...any) Checker {
	return func() string {
		if ok {
			return ""
		}
		return fmt.Sprintf(format, args...)
	}
}

// show formats a value, putting strings of several lines on lines of their own.
func show(v any) string {
	if s, ok := v.(string); ok && strings.Contains(s, "\n") {
		return fmt.Sprintf("%q\n%s", s, s)
	}
	if err, ok := v.(error); ok {
		return fmt.Sprintf("%T: %v", err, err)
	}
	return fmt.Sprintf("%#v", v)
}

// Not is the opposite of c.
func Not(c Checker) Checker {
	return func() string {
		if c() == "" {
			return "unexpected success of a negated check"
		}
		return ""
	}
}

func Equals[T any](got, want T) Checker {
	return func() string {
		if any(got) == any(want) {
			return ""
		}
		return fmt.Sprintf("values are not equal\ngot:  %s\nwant: %s", show(got), show(want))
	}
}

func IsTrue(got bool) Checker  { return check(got, "got false, want true") }
func IsFalse(got bool) Checker { return check(!got, "got true, want false") }

func isNil(v any) bool {
	if v == nil {
		return true
	}
	switch rv := reflect.ValueOf(v); rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice, reflect.UnsafePointer:
		return rv.IsNil()
	}
	return false
}

func IsNil(got any) Checker {
	return func() string {
		// A nil pointer in an error is still an error.
		if _, isErr := got.(error); got == nil || !isErr && isNil(got) {
			return ""
		}
		return "got a value, want nil\ngot: " + show(got)
	}
}

func IsNotNil(got any) Checker { return check(!isNil(got), "got nil, want a value") }

func HasLen(got any, want int) Checker {
	return func() string {
		if n := reflect.ValueOf(got).Len(); n != want {
			return fmt.Sprintf("unexpected length\ngot:  %d: %s\nwant: %d", n, show(got), want)
		}
		return ""
	}
}

func StringContains(got, want string) Checker {
	return check(strings.Contains(got, want), "string doesn't contain %q\ngot: %s", want, show(got))
}

func ErrorIs(got, want error) Checker {
	return check(errors.Is(got, want), "error is not the wanted one\ngot:  %v\nwant: %v", got, want)
}

func matches(got, pattern string) bool {
	return regexp.MustCompile(`^(?:` + pattern + `)$`).MatchString(got)
}

// ErrorMatches checks that the entire message matches a regular expression.
func ErrorMatches(got error, pattern string) Checker {
	return func() string {
		if got == nil {
			return fmt.Sprintf("got no error, want one matching %q", pattern)
		}
		if !matches(got.Error(), pattern) {
			return fmt.Sprintf("error doesn't match\ngot:  %q\nwant: %q", got, pattern)
		}
		return ""
	}
}

// PanicMatches checks that fn panics with a message matching a regular
// expression.
func PanicMatches(fn func(), pattern string) Checker {
	return func() (msg string) {
		defer func() {
			r := recover()
			if r == nil {
				msg = "function didn't panic"
			} else if got := fmt.Sprint(r); !matches(got, pattern) {
				msg = fmt.Sprintf("panic doesn't match\ngot:  %q\nwant: %q", got, pattern)
			}
		}()
		fn()
		return ""
	}
}

// DeepEquals checks that two values are equal including all they refer to,
// other than values of the ignored types.
func DeepEquals[T any](got, want T, ignore ...reflect.Type) Checker {
	return func() string {
		d := differ{ignore: ignore}
		if diff := d.diff(reflect.ValueOf(got), reflect.ValueOf(want)); diff != "" {
			return fmt.Sprintf("values are not deep equal\nfirst difference: value%s%s\ngot:  %s\nwant: %s",
				strings.Join(d.path, ""), diff, show(got), show(want))
		}
		return ""
	}
}

// ContentEquals is like [DeepEquals] for slices, in any order.
func ContentEquals[T any](got, want []T) Checker {
	return func() string {
		left := slices.Clone(got)
		for _, w := range want {
			i := slices.IndexFunc(left, func(g T) bool { return reflect.DeepEqual(g, w) })
			if i < 0 {
				return fmt.Sprintf("missing element %s\ngot:  %s\nwant: %s", show(w), show(got), show(want))
			}
			left = slices.Delete(left, i, i+1)
		}
		return check(len(left) == 0, "extra elements %s\ngot:  %s\nwant: %s", show(left), show(got), show(want))()
	}
}

// differ finds the first difference between two values. The path leads to it.
type differ struct {
	ignore []reflect.Type
	path   []string
	seen   map[[2]uintptr]bool
}

func (d *differ) in(name string, got, want reflect.Value) string {
	d.path = append(d.path, name)
	diff := d.diff(got, want)
	if diff == "" {
		d.path = d.path[:len(d.path)-1]
	}
	return diff
}

func (d *differ) diff(got, want reflect.Value) string {
	if !got.IsValid() || !want.IsValid() {
		if got.IsValid() != want.IsValid() {
			return fmt.Sprintf(" is %v, want %v", got, want)
		}
		return ""
	}
	if got.Type() != want.Type() {
		return fmt.Sprintf(" is of type %v, want %v", got.Type(), want.Type())
	}
	if slices.Contains(d.ignore, got.Type()) {
		return ""
	}
	switch got.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Slice, reflect.Map:
		if got.IsNil() || want.IsNil() {
			if got.IsNil() != want.IsNil() {
				return fmt.Sprintf(" is nil: %v, want %v", got.IsNil(), want.IsNil())
			}
			return ""
		}
	}
	switch got.Kind() {
	case reflect.Interface:
		return d.diff(got.Elem(), want.Elem())
	case reflect.Pointer:
		pair := [2]uintptr{got.Pointer(), want.Pointer()}
		if pair[0] == pair[1] || d.seen[pair] {
			return ""
		}
		if d.seen == nil {
			d.seen = map[[2]uintptr]bool{}
		}
		d.seen[pair] = true
		return d.diff(got.Elem(), want.Elem())
	case reflect.Struct:
		for i := range got.NumField() {
			if diff := d.in("."+got.Type().Field(i).Name, got.Field(i), want.Field(i)); diff != "" {
				return diff
			}
		}
		return ""
	case reflect.Slice, reflect.Array:
		if got.Len() != want.Len() {
			return fmt.Sprintf(" has length %d, want %d", got.Len(), want.Len())
		}
		for i := range got.Len() {
			if diff := d.in(fmt.Sprintf("[%d]", i), got.Index(i), want.Index(i)); diff != "" {
				return diff
			}
		}
		return ""
	case reflect.Map:
		if got.Len() != want.Len() {
			return fmt.Sprintf(" has length %d, want %d", got.Len(), want.Len())
		}
		for _, key := range want.MapKeys() {
			if diff := d.in(fmt.Sprintf("[%#v]", key), got.MapIndex(key), want.MapIndex(key)); diff != "" {
				return diff
			}
		}
		return ""
	case reflect.Func:
		if got.IsNil() && want.IsNil() {
			return ""
		}
		return " is a function, which can't be compared"
	}
	if !got.Equal(want) {
		return fmt.Sprintf(" is %#v, want %#v", got, want)
	}
	return ""
}
