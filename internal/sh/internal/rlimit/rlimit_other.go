// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

//go:build !darwin && !(linux && (amd64 || arm64))

package rlimit

func nofile() uint64 { return 0 }
