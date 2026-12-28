// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

// Package rlimit remembers the soft limit on open files which the process
// was started with. Package syscall raises it when it is initialized, but
// programs started by a shell must not see that.
//
// This works as this package is initialized first: Go initializes packages in
// the order of their import paths, other than those they import, which here
// must be none.
package rlimit

// Nofile is the original soft limit, or zero if it isn't known.
var Nofile = nofile()
