// Copyright (c) 2017, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

package expand

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/bn4t/bsh/internal/sh/syntax"
)

func oneIf(b bool) int {
	if b {
		return 1
	}
	return 0
}

// parseArithmNum parses a number in an arithmetic expression according to
// Bash's rules, such as 12, -0x1f, 010 in octal, or 2#101 in binary.
// Like in Bash, a number too large for 64 bits wraps around.
// ok is false when s is not a valid number.
func parseArithmNum(s string) (n int64, ok bool) {
	// The common case of a small decimal number.
	if len(s) > 0 && len(s) <= 18 && (s[0] != '0' || len(s) == 1) {
		for i := range len(s) {
			d := s[i] - '0'
			if d > 9 {
				n = -1
				break
			}
			n = n*10 + int64(d)
		}
		if n >= 0 {
			return n, true
		}
		n = 0
	}
	neg := false
	switch {
	case strings.HasPrefix(s, "+"):
		s = s[1:]
	case strings.HasPrefix(s, "-"):
		neg = true
		s = s[1:]
	}
	base := uint64(10)
	switch {
	case strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X"):
		base = 16
		s = s[2:]
	case strings.HasPrefix(s, "0") && len(s) > 1:
		base = 8
		s = s[1:]
	default:
		baseStr, intStr, hasSep := strings.Cut(s, "#")
		if hasSep {
			b, err := strconv.ParseUint(baseStr, 10, 8)
			if err != nil || b < 2 || b > 64 {
				return 0, false
			}
			base = b
			s = intStr
		}
	}
	if s == "" {
		return 0, false
	}
	var u uint64
	for i := range len(s) {
		d, ok := arithmDigit(s[i], base)
		if !ok {
			return 0, false
		}
		u = u*base + d
	}
	n = int64(u)
	if neg {
		n = -n
	}
	return n, true
}

// ParseArithmNum parses a number like in an arithmetic expression, such as 12
// or 0x1f. ok is false when s is anything else.
func ParseArithmNum(s string) (n int64, ok bool) { return parseArithmNum(s) }

// arithmDigit returns the value of a digit in the given base, using Bash's
// digit set: 0-9, a-z, A-Z, "@", and "_". Up to base 36, letters are
// case-insensitive; above it, uppercase letters follow lowercase ones.
func arithmDigit(c byte, base uint64) (uint64, bool) {
	var d uint64
	switch {
	case c >= '0' && c <= '9':
		d = uint64(c - '0')
	case c >= 'a' && c <= 'z':
		d = uint64(c-'a') + 10
	case c >= 'A' && c <= 'Z':
		d = uint64(c-'A') + 10
		if base > 36 {
			d += 26
		}
	case c == '@':
		d = 62
	case c == '_':
		d = 63
	default:
		return 0, false
	}
	return d, d < base
}

func assgnBinOp(op syntax.BinAritOperator) syntax.BinAritOperator {
	switch op {
	case syntax.AddAssgn:
		return syntax.Add
	case syntax.SubAssgn:
		return syntax.Sub
	case syntax.MulAssgn:
		return syntax.Mul
	case syntax.QuoAssgn:
		return syntax.Quo
	case syntax.RemAssgn:
		return syntax.Rem
	case syntax.AndAssgn:
		return syntax.And
	case syntax.OrAssgn:
		return syntax.Or
	case syntax.XorAssgn:
		return syntax.Xor
	case syntax.ShlAssgn:
		return syntax.Shl
	case syntax.ShrAssgn:
		return syntax.Shr
	}
	panic(fmt.Sprintf("unexpected assignment operator: %q", op))
}

var errDivisionByZero = errors.New("division by 0")

func intPow(a, b int64) int64 {
	p := int64(1)
	for b > 0 {
		if b&1 != 0 {
			p *= a
		}
		b >>= 1
		a *= a
	}
	return p
}

// BinArit evaluates a binary operator other than && and ||, reporting false
// if it fails.
func BinArit(op syntax.BinAritOperator, x, y int64) (int64, bool) {
	n, err := binArit(op, x, y)
	return n, err == nil
}

// binArit evaluates a binary operator in int64, as assignments store
// the full result even where int is 32 bits wide.
func binArit(op syntax.BinAritOperator, x, y int64) (int64, error) {
	switch op {
	case syntax.Add:
		return x + y, nil
	case syntax.Sub:
		return x - y, nil
	case syntax.Mul:
		return x * y, nil
	case syntax.Quo:
		if y == 0 {
			return 0, errDivisionByZero
		}
		return x / y, nil
	case syntax.Rem:
		if y == 0 {
			return 0, errDivisionByZero
		}
		return x % y, nil
	case syntax.Pow:
		if y < 0 {
			return 0, fmt.Errorf("exponent less than 0")
		}
		return intPow(x, y), nil
	case syntax.Eql:
		return int64(oneIf(x == y)), nil
	case syntax.Gtr:
		return int64(oneIf(x > y)), nil
	case syntax.Lss:
		return int64(oneIf(x < y)), nil
	case syntax.Neq:
		return int64(oneIf(x != y)), nil
	case syntax.Leq:
		return int64(oneIf(x <= y)), nil
	case syntax.Geq:
		return int64(oneIf(x >= y)), nil
	case syntax.And:
		return x & y, nil
	case syntax.Or:
		return x | y, nil
	case syntax.Xor:
		return x ^ y, nil
	case syntax.Shr:
		return x >> (uint(y) & 63), nil // like Bash on most systems
	case syntax.Shl:
		return x << (uint(y) & 63), nil
	case syntax.Comma:
		// x is executed but its result discarded
		return y, nil
	default:
		return 0, fmt.Errorf("unsupported binary arithmetic operator: %q", op)
	}
}
