// Copyright (c) 2026, the bsh authors.
// See LICENSE for licensing information

//go:build !unix

package interp

import (
	"context"
	"errors"
	"os"
	"syscall"
	"time"
)

var (
	errJobStopped     = errors.New("job stopped")
	errJobInterrupted = errors.New("job interrupted")
)

const stopStatus = 148

type jobControl struct{}

func newJobControl(*os.File) (*jobControl, error) {
	return nil, errors.New("job control is not supported on this platform")
}

func (jc *jobControl) newGroup(bool) *jobGroup { return nil }
func (jc *jobControl) reclaim()                {}

type jobGroup struct {
	cancel  context.CancelCauseFunc
	detach  bool
	onStart func(int)
}

func withJobGroup(ctx context.Context, _ *jobGroup) context.Context { return ctx }
func jobGroupFrom(context.Context) *jobGroup                        { return nil }

func (g *jobGroup) isStopped() bool             { return false }
func (g *jobGroup) signal(syscall.Signal) error { return nil }
func (g *jobGroup) foreground()                 {}
func (g *jobGroup) background()                 {}
func (g *jobGroup) done() bool                  { return true }
func (g *jobGroup) status() uint8               { return 0 }
func (g *jobGroup) stoppedInForeground() bool   { return false }
func (g *jobGroup) changedCh() <-chan struct{}  { return nil }
func (g *jobGroup) hasPgid() bool               { return false }

func runJobProcess(context.Context, *jobGroup, HandlerContext, time.Duration, string, []string) error {
	return errors.New("job control is not supported on this platform")
}

func signalByName(string) (syscall.Signal, bool) { return 0, false }
func signalName(sig syscall.Signal) string       { return "" }
func allSignals() []syscall.Signal               { return nil }
func sendSignal(int, syscall.Signal) error       { return errors.New("not supported") }
