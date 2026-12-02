package proxy

import (
	"context"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/peer"
)

// wrapperOwnerRecheck bounds the liveness syscalls the per-TagConn gate costs.
//
//nolint:gochecknoglobals // overridable in tests
var wrapperOwnerRecheck = time.Second

// wrapperOwner is the process that called SetSession; the start time tells a reused PID apart.
type wrapperOwner struct {
	invocationID string
	pid          int
	startMS      int64
	checkedAt    atomic.Int64
	dead         atomic.Bool
}

func (o *wrapperOwner) alive(startTimeMS func(pid int) (int64, error)) bool {
	if o.dead.Load() {
		return false
	}

	now := time.Now().UnixNano()
	if now-o.checkedAt.Load() < int64(wrapperOwnerRecheck) {
		return true
	}

	if start, err := startTimeMS(o.pid); err != nil || start != o.startMS {
		o.dead.Store(true)

		return false
	}

	o.checkedAt.Store(now)

	return true
}

// sessionCaller resolves the SetSession caller through the peer listener; nil when it cannot be identified.
func (p *Proxy) sessionCaller(ctx context.Context, invocationID string) *wrapperOwner {
	if p.sidecarStats == nil || p.sidecarStats.listener == nil || p.processStartTimeMS == nil {
		return nil
	}

	pr, ok := peer.FromContext(ctx)
	if !ok || pr.Addr == nil {
		return nil
	}

	pc, ok := p.sidecarStats.listener.LookupConn(pr.Addr.String())
	if !ok || pc.peerPID <= 0 {
		return nil
	}

	owner := &wrapperOwner{invocationID: invocationID, pid: pc.peerPID}
	if start, err := p.processStartTimeMS(pc.peerPID); err == nil {
		owner.startMS = start
		owner.checkedAt.Store(time.Now().UnixNano())
	}

	return owner
}
