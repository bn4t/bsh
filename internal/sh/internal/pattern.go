// Copyright (c) 2026, Daniel Martí <mvdan@mvdan.cc>
// See LICENSE for licensing information

package internal

import "github.com/bn4t/bsh/internal/sh/pattern"

// ExtendedPatternMatcher returns a function which reports whether a pattern
// matches an entire string. The only error is [ErrPatternTooLarge].
func ExtendedPatternMatcher(pat string, mode pattern.Mode) (func(string) bool, error) {
	if len(pat) > MaxPatternSize {
		return nil, ErrPatternTooLarge
	}
	if mode&(pattern.Filenames|pattern.NoGlobCase) == 0 {
		if simple, ok := pattern.ParseSimple(pat); ok {
			return simple.Match, nil
		}
	}
	return CompilePattern(pat, mode).Match, nil
}

type patternKey struct {
	pat  string
	mode pattern.Mode
}

var patterns Cache[patternKey, *pattern.Pattern]

// CompilePattern is [pattern.Compile], remembering recent results.
func CompilePattern(pat string, mode pattern.Mode) *pattern.Pattern {
	if len(pat) > MaxCacheKey {
		return pattern.Compile(pat, mode)
	}
	return patterns.Get(patternKey{pat, mode}, func() *pattern.Pattern {
		return pattern.Compile(pat, mode)
	})
}
