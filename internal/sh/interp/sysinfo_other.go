// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

//go:build !unix

package interp

import (
	"runtime"
	"time"
)

func osType() string { return runtime.GOOS }

func cpuTimes() (selfUser, selfSys, childUser, childSys time.Duration) { return }
