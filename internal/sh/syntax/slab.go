// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

package syntax

import "unsafe"

// slab hands out values and short slices from arrays allocated in one go,
// as a large script consists of hundreds of thousands of small nodes.
// The arrays start small, so that parsing a short command stays cheap.
type slab[T any] struct {
	free []T
	size int // of the last array
}

const (
	maxSlabSize    = 64
	firstSlabBytes = 128
)

// new returns a new zero value.
func (s *slab[T]) new() *T {
	if len(s.free) == 0 {
		s.grow()
	}
	v := &s.free[0]
	s.free = s.free[1:]
	return v
}

func (s *slab[T]) grow() {
	if s.size == 0 {
		var v T
		s.size = max(firstSlabBytes/int(unsafe.Sizeof(v)), 1)
	} else {
		s.size = min(2*s.size, maxSlabSize)
	}
	if s.size < maxSlabSize {
		s.free = make([]T, s.size)
	} else {
		// Unlike make, append uses all of the memory which it gets,
		// whose size is rounded up. It's slower for the small ones.
		s.free = append([]T(nil), make([]T, maxSlabSize)...)
		s.free = s.free[:cap(s.free)]
	}
}

// slice returns a copy of vals which can't grow in place, or nil if empty.
func (s *slab[T]) slice(vals ...T) []T {
	n := len(vals)
	switch {
	case n == 0:
		return nil
	case n > maxSlabSize/4:
		return append(make([]T, 0, n), vals...)
	case n > len(s.free):
		if s.grow(); n > s.size {
			s.size = maxSlabSize / 4
			s.free = make([]T, s.size)
		}
	}
	res := s.free[:n:n]
	s.free = s.free[n:]
	copy(res, vals)
	return res
}
