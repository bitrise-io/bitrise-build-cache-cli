//go:build unit

package xcode

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gatedWaiter blocks wait until release is closed or ctx ends.
type gatedWaiter struct {
	release <-chan struct{}
	calls   atomic.Int32
}

func (g *gatedWaiter) wait(ctx context.Context) bool {
	g.calls.Add(1)

	select {
	case <-g.release:
		return true
	case <-ctx.Done():
		return false
	}
}

func runAwaitProxyShutdown(sweepDone <-chan struct{}, sidecars *gatedWaiter, budget time.Duration) <-chan struct{} {
	returned := make(chan struct{})
	deadline := time.Now().Add(budget)
	go func() {
		defer close(returned)
		awaitProxyShutdown(context.Background(), deadline, sweepDone, sidecars.wait, log.NewLogger())
	}()

	return returned
}

func assertStillWaiting(t *testing.T, returned <-chan struct{}, why string) {
	t.Helper()

	select {
	case <-returned:
		t.Fatal(why)
	case <-time.After(200 * time.Millisecond):
	}
}

func assertReturns(t *testing.T, returned <-chan struct{}) {
	t.Helper()

	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("awaitProxyShutdown did not return")
	}
}

func TestAwaitProxyShutdown_WaitsForSweepThenInFlightSidecars(t *testing.T) {
	sweepDone := make(chan struct{})
	release := make(chan struct{})
	sidecars := &gatedWaiter{release: release}

	returned := runAwaitProxyShutdown(sweepDone, sidecars, 10*time.Second)

	assertStillWaiting(t, returned, "returned before the final sweep finished")

	close(sweepDone)
	assertStillWaiting(t, returned, "returned before the in-flight sidecars finished")

	close(release)
	assertReturns(t, returned)
	assert.EqualValues(t, 1, sidecars.calls.Load())
}

func TestAwaitProxyShutdown_SidecarWaitIsCapped(t *testing.T) {
	sweepDone := make(chan struct{})
	close(sweepDone)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	start := time.Now()
	returned := runAwaitProxyShutdown(sweepDone, &gatedWaiter{release: release}, 100*time.Millisecond)

	assertReturns(t, returned)
	assert.GreaterOrEqual(t, time.Since(start), 100*time.Millisecond)
}

func TestAwaitProxyShutdown_SweepOverrunSkipsSidecarWait(t *testing.T) {
	sidecars := &gatedWaiter{release: make(chan struct{})}

	returned := runAwaitProxyShutdown(make(chan struct{}), sidecars, 100*time.Millisecond)

	assertReturns(t, returned)
	require.Zero(t, sidecars.calls.Load())
}

func TestAwaitProxyShutdown_TimeSpentBeforeTheCallCountsAgainstTheBudget(t *testing.T) {
	sidecars := &gatedWaiter{release: make(chan struct{})}

	returned := runAwaitProxyShutdown(make(chan struct{}), sidecars, -time.Millisecond)

	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("a deadline already passed must not be extended")
	}
	require.Zero(t, sidecars.calls.Load())
}
