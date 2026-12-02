//go:build unit

package proxy

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/peer"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/proto/llvm/session"
)

func setWrapperOwnerRecheck(t *testing.T, d time.Duration) {
	t.Helper()

	previous := wrapperOwnerRecheck
	wrapperOwnerRecheck = d
	t.Cleanup(func() { wrapperOwnerRecheck = previous })
}

// newOwnedGateProxy returns a proxy plus a ctx whose gRPC peer is a listener conn owned by ownerPID.
func newOwnedGateProxy(t *testing.T, ownerPID int) (*Proxy, *recordingWrapperlessPipeline, context.Context) {
	t.Helper()

	listener := NewPeerListener(nil)
	p, pipeline := newGateProxy(t, SidecarOptions{Listener: listener})

	addr := taggedAddr{tag: "wrapper-conn"}
	listener.conns[addr.tag] = &peerConn{remote: addr, peerPID: ownerPID}

	return p, pipeline, peer.NewContext(context.Background(), &peer.Peer{Addr: addr})
}

func startWrapperStandIn(t *testing.T) *exec.Cmd {
	t.Helper()

	cmd := exec.CommandContext(context.Background(), "sleep", "30")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	return cmd
}

func setWrappedSession(t *testing.T, p *Proxy, ctx context.Context) {
	t.Helper()

	_, err := p.SetSession(ctx, &session.SetSessionRequest{InvocationId: "wrapped"})
	require.NoError(t, err)
}

func TestWrapperGate_HeldThroughInactivityWhileOwnerAlive(t *testing.T) {
	setWrapperOwnerRecheck(t, 0)
	p, pipeline, ctx := newOwnedGateProxy(t, os.Getpid())
	p.InactivityTimeout = 20 * time.Millisecond
	setWrappedSession(t, p, ctx)

	p.touchSession()
	require.Eventually(t, func() bool {
		p.sessionMutex.Lock()
		defer p.sessionMutex.Unlock()

		return p.currentSession == nil
	}, time.Second, 5*time.Millisecond)
	p.sidecarStats.registerWrapperlessPeer(gatePeerEntries)

	_, err := p.EndSession(context.Background(), &session.EndSessionRequest{InvocationId: "wrapped"})
	require.NoError(t, err)
	p.sidecarStats.registerWrapperlessPeer(gatePeerEntries)

	assert.Equal(t, []string{"", "rn-inv"}, pipeline.parents)
}

func TestWrapperGate_ClearsWhenOwnerDiesBeforeFirstRPC(t *testing.T) {
	setWrapperOwnerRecheck(t, 0)
	wrapper := startWrapperStandIn(t)
	p, pipeline, ctx := newOwnedGateProxy(t, wrapper.Process.Pid)
	setWrappedSession(t, p, ctx)
	p.sidecarStats.registerWrapperlessPeer(gatePeerEntries)

	require.NoError(t, wrapper.Process.Kill())
	_ = wrapper.Wait()
	p.sidecarStats.registerWrapperlessPeer(gatePeerEntries)

	assert.Equal(t, []string{"", "rn-inv"}, pipeline.parents)
}

func TestWrapperGate_ReusedPIDDoesNotHoldGate(t *testing.T) {
	setWrapperOwnerRecheck(t, 0)
	p, _, ctx := newOwnedGateProxy(t, 4242)
	var startMS atomic.Int64
	startMS.Store(1000)
	p.processStartTimeMS = func(int) (int64, error) { return startMS.Load(), nil }
	setWrappedSession(t, p, ctx)
	require.True(t, p.wrapperSessionActive())

	startMS.Store(2000)

	assert.False(t, p.wrapperSessionActive())
	startMS.Store(1000)
	assert.False(t, p.wrapperSessionActive(), "a death is final")
}

func TestWrapperGate_CallerGoneAtSetSessionNeverHoldsGate(t *testing.T) {
	setWrapperOwnerRecheck(t, time.Hour)
	p, _, ctx := newOwnedGateProxy(t, 4242)
	p.processStartTimeMS = func(int) (int64, error) { return 0, errors.New("no such process") }
	setWrappedSession(t, p, ctx)

	assert.False(t, p.wrapperSessionActive())
}

func TestWrapperGate_LivenessRecheckIsRateLimited(t *testing.T) {
	setWrapperOwnerRecheck(t, time.Hour)
	p, _, ctx := newOwnedGateProxy(t, 4242)
	var lookups atomic.Int64
	p.processStartTimeMS = func(int) (int64, error) {
		lookups.Add(1)

		return 1000, nil
	}
	setWrappedSession(t, p, ctx)

	for range 100 {
		require.True(t, p.wrapperSessionActive())
	}

	assert.Equal(t, int64(1), lookups.Load())
}

func TestWrapperGate_NextSetSessionReplacesOwner(t *testing.T) {
	setWrapperOwnerRecheck(t, 0)
	wrapper := startWrapperStandIn(t)
	p, _, ctx := newOwnedGateProxy(t, wrapper.Process.Pid)
	setWrappedSession(t, p, ctx)

	_, err := p.SetSession(context.Background(), &session.SetSessionRequest{InvocationId: "next"})
	require.NoError(t, err)
	require.NoError(t, wrapper.Process.Kill())
	_ = wrapper.Wait()

	assert.True(t, p.wrapperSessionActive(), "an unidentified caller falls back to the session's lifetime")
}
