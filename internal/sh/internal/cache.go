package internal

import (
	"regexp"
	"sync"
)

// Cache remembers the results of a function whose results don't change,
// such as compiling a pattern, as loops tend to use the same few over and
// over. It may be used concurrently.
type Cache[K comparable, V any] struct {
	mu sync.Mutex
	m  map[K]V
}

const (
	// maxCacheEntries is how many entries a [Cache] holds. Once full it
	// starts over, as a loop building a new pattern each time gains nothing
	// from keeping them.
	maxCacheEntries = 128

	// MaxCacheKey is the longest string worth caching the result of,
	// so that a cache doesn't hold onto much memory.
	MaxCacheKey = 1 << 10
)

// Get returns the value for key, calling fn if it isn't cached.
func (c *Cache[K, V]) Get(key K, fn func() V) V {
	c.mu.Lock()
	v, ok := c.m[key]
	c.mu.Unlock()
	if ok {
		return v
	}
	v = fn()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil || len(c.m) >= maxCacheEntries {
		c.m = make(map[K]V)
	}
	c.m[key] = v
	return v
}

type regexpResult struct {
	rx  *regexp.Regexp
	err error
}

var regexps Cache[string, regexpResult]

// CompileRegexp is [regexp.Compile], remembering recent results.
func CompileRegexp(expr string) (*regexp.Regexp, error) {
	if len(expr) > MaxCacheKey {
		return regexp.Compile(expr)
	}
	res := regexps.Get(expr, func() regexpResult {
		rx, err := regexp.Compile(expr)
		return regexpResult{rx, err}
	})
	return res.rx, res.err
}
