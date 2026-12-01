//go:build unit

package wrapperless_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	utilsMocks "github.com/bitrise-io/go-utils/v2/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/analytics/multiplatform"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/blobstats"
	configcommon "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/common"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/invocations"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/analytics"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/enrichment"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/wrapperless"
)

type recordingPutter struct {
	mu    sync.Mutex
	calls []analytics.Invocation
	fails int
}

func (r *recordingPutter) PutInvocation(inv analytics.Invocation) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.calls = append(r.calls, inv)
	if r.fails > 0 {
		r.fails--

		return errors.New("transient")
	}

	return nil
}

func (r *recordingPutter) snapshot() []analytics.Invocation {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make([]analytics.Invocation, len(r.calls))
	copy(out, r.calls)

	return out
}

func newBucket() wrapperless.Bucket {
	return wrapperless.Bucket{
		InvocationID: "11111111-2222-3333-4444-555555555555",
		StartAt:      time.Unix(100, 0),
		EndAt:        time.Unix(110, 0),
		Scheme:       "Seek",
		Action:       wrapperless.PrimaryActionBuild,
		Success:      true,
		SuccessKnown: true,
		Duration:     10 * time.Second,
		BlobStats: &blobstats.Snapshot{ //nolint:exhaustruct
			Download: blobstats.DirectionSnapshot{OpCount: 1}, //nolint:exhaustruct
		},
	}
}

func TestEmitter_SlimThenEnrichedSameID(t *testing.T) {
	putter := &recordingPutter{}
	e := &wrapperless.Emitter{
		Client:          putter,
			}

	b := newBucket()
	e.EmitSlim(b)
	e.EmitEnriched(b, wrapperless.HitStats{Rate: 0.75})

	calls := putter.snapshot()
	require.Len(t, calls, 2)
	assert.Equal(t, b.InvocationID, calls[0].InvocationID)
	assert.Equal(t, b.InvocationID, calls[1].InvocationID)
	assert.Equal(t, "build [Seek]", calls[0].Command)
	assert.Zero(t, calls[0].HitRate)
	assert.Nil(t, calls[0].CacheBlobStats)
	assert.InDelta(t, 0.75, calls[1].HitRate, 0.0001)
	assert.NotNil(t, calls[1].CacheBlobStats)
}

func TestEmitter_SlimPersistsOnFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pending-slim.ndjson")

	putter := &recordingPutter{fails: 10}
	e := &wrapperless.Emitter{
		Client:          putter,
		PendingSlimPath: path,
	}

	b := newBucket()
	e.EmitSlim(b)

	body, err := os.ReadFile(path) //nolint:gosec // test file
	require.NoError(t, err)

	var p struct {
		Phase       wrapperless.Phase
		Bucket      wrapperless.Bucket
		PersistedAt time.Time
	}
	require.NoError(t, json.Unmarshal(body, &p))

	assert.Equal(t, wrapperless.PhaseSlim, p.Phase)
	assert.Equal(t, b.InvocationID, p.Bucket.InvocationID)
	assert.False(t, p.PersistedAt.IsZero(), "persistedAt must be stamped so the drain can age it out")
}

func TestEmitter_EnrichedPersistsOnFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pending-enriched.ndjson")

	putter := &recordingPutter{fails: 10}
	e := &wrapperless.Emitter{
		Client:              putter,
		PendingEnrichedPath: path,
	}

	b := newBucket()
	e.EmitEnriched(b, wrapperless.HitStats{Rate: 0.42})

	body, err := os.ReadFile(path) //nolint:gosec // test file
	require.NoError(t, err)

	var p struct {
		Phase       wrapperless.Phase
		Bucket      wrapperless.Bucket
		HitRate     float32
		PersistedAt time.Time
	}
	require.NoError(t, json.Unmarshal(body, &p))

	assert.Equal(t, wrapperless.PhaseEnriched, p.Phase)
	assert.Equal(t, b.InvocationID, p.Bucket.InvocationID)
	assert.InDelta(t, 0.42, p.HitRate, 0.0001)
	assert.False(t, p.PersistedAt.IsZero())
}

func TestEmitter_DrainReplaysPendingAndClearsFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pending-enriched.ndjson")

	// Pre-populate the pending file.
	putter := &recordingPutter{fails: 10}
	seed := &wrapperless.Emitter{
		Client:              putter,
		PendingEnrichedPath: path,
	}
	seed.EmitEnriched(newBucket(), wrapperless.HitStats{Rate: 0.5})

	// New emitter with succeeding client — drain should replay + clear.
	ok := &recordingPutter{}
	e := &wrapperless.Emitter{
		Client:              ok,
		PendingEnrichedPath: path,
		DrainInterval:       10 * time.Millisecond,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.Start(ctx)
	defer e.Stop()

	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	_, err := os.Stat(path)
	assert.True(t, os.IsNotExist(err), "drain must clear the pending file on success")

	calls := ok.snapshot()
	require.NotEmpty(t, calls)
}

func TestEmitter_DrainAgesOutStaleEntries(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pending-enriched.ndjson")

	// Seed the file directly with a stale persistedAt timestamp.
	stale := struct {
		Phase       wrapperless.Phase   `json:"phase"`
		Bucket      wrapperless.Bucket  `json:"bucket"`
		HitRate     float32             `json:"hitRate"`
		PersistedAt time.Time           `json:"persistedAt"`
	}{
		Phase:       wrapperless.PhaseEnriched,
		Bucket:      newBucket(),
		HitRate:     0.9,
		PersistedAt: time.Now().Add(-48 * time.Hour),
	}
	body, err := json.Marshal(stale)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, append(body, '\n'), 0o600))

	putter := &recordingPutter{fails: 10}
	e := &wrapperless.Emitter{
		Client:              putter,
		PendingEnrichedPath: path,
		DrainInterval:       10 * time.Millisecond,
		MaxPendingAge:       1 * time.Hour,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.Start(ctx)
	defer e.Stop()

	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	_, err = os.Stat(path)
	assert.True(t, os.IsNotExist(err), "aged-out entry must be dropped, not re-tried")

	assert.Empty(t, putter.snapshot(), "aged-out entries must not hit the client")
}

func TestEmitter_NilClientIsNoop(t *testing.T) {
	e := &wrapperless.Emitter{}
	e.EmitSlim(newBucket())
	e.EmitEnriched(newBucket(), wrapperless.HitStats{Rate: 1.0})
}

type recordingAppender struct {
	mu      sync.Mutex
	records []invocations.Record
}

func (r *recordingAppender) Append(rec invocations.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.records = append(r.records, rec)

	return nil
}

func (r *recordingAppender) snapshot() []invocations.Record {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make([]invocations.Record, len(r.records))
	copy(out, r.records)

	return out
}

func TestEmitter_EmitEnriched_TicksHealthOnSuccess(t *testing.T) {
	hw := &enrichment.HealthWriter{Path: filepath.Join(t.TempDir(), "health.json")}
	e := &wrapperless.Emitter{
		Client: &recordingPutter{},
		Health: hw,
	}

	e.EmitEnriched(newBucket(), wrapperless.HitStats{Rate: 0.5})

	snap, err := enrichment.LoadHealth(hw.Path)
	require.NoError(t, err)
	assert.False(t, snap.LastAttempt.IsZero(), "TickAttempt must land")
	assert.False(t, snap.LastSuccess.IsZero(), "TickSuccess must land on 200")
	assert.False(t, snap.LastMatched.IsZero(), "wrapperless ticks matched=true (correlation-free)")
	assert.Zero(t, snap.ConsecutiveErrors)
}

type failingPutter struct{}

func (failingPutter) PutInvocation(_ analytics.Invocation) error {
	return errors.New("500 internal")
}

func TestEmitter_EmitEnriched_TicksHealthOnFailure(t *testing.T) {
	hw := &enrichment.HealthWriter{Path: filepath.Join(t.TempDir(), "health.json")}
	e := &wrapperless.Emitter{
		Client: failingPutter{},
		Health: hw,
	}

	e.EmitEnriched(newBucket(), wrapperless.HitStats{Rate: 0.5})

	snap, err := enrichment.LoadHealth(hw.Path)
	require.NoError(t, err)
	assert.False(t, snap.LastAttempt.IsZero())
	assert.True(t, snap.LastSuccess.IsZero(), "TickSuccess must not fire on failure")
	assert.Equal(t, 1, snap.ConsecutiveErrors)
	assert.Equal(t, "500 internal", snap.LastError)
}

func TestEmitter_EmitEnriched_AppendsLocalLog(t *testing.T) {
	appender := &recordingAppender{}
	e := &wrapperless.Emitter{
		Client:           &recordingPutter{},
		LocalLogAppender: appender,
		XcodeVersion:     "16.0",
	}

	b := newBucket()
	e.EmitEnriched(b, wrapperless.HitStats{Rate: 0.75})

	recs := appender.snapshot()
	require.Len(t, recs, 1, "successful enriched PUT must append exactly one local-log record")

	rec := recs[0]
	assert.Equal(t, b.InvocationID, rec.InvocationID)
	assert.Equal(t, "build [Seek]", rec.Command)
	assert.Equal(t, invocations.ToolXcode, rec.Tool)
	assert.Equal(t, "16.0", rec.ToolVersion)
	assert.InDelta(t, float32(0.75), rec.HitRate, 0.0001)
	assert.Equal(t, 0, rec.ExitCode, "SuccessKnown=true + Success=true → exit 0")
}

func TestEmitter_EmitEnriched_LocalLogOmittedOnFailure(t *testing.T) {
	appender := &recordingAppender{}
	e := &wrapperless.Emitter{
		Client:           failingPutter{},
		LocalLogAppender: appender,
	}

	e.EmitEnriched(newBucket(), wrapperless.HitStats{Rate: 0.5})

	assert.Empty(t, appender.snapshot(), "failed PUT must not reach the local log")
}

func TestEmitter_EmitEnriched_CancelledMapsToWireAndLocalLog(t *testing.T) {
	putter := &recordingPutter{}
	appender := &recordingAppender{}
	e := &wrapperless.Emitter{
		Client:           putter,
		LocalLogAppender: appender,
	}

	b := newBucket()
	b.Cancelled = true
	b.Success = true
	b.SuccessKnown = true

	e.EmitEnriched(b, wrapperless.HitStats{Rate: 0.5})

	calls := putter.snapshot()
	require.Len(t, calls, 1)
	assert.False(t, calls[0].Success, "Cancelled must land as Success=false on the wire")
	assert.True(t, calls[0].Cancelled, "Cancelled must land as true on the wire")
	assert.Equal(t, "cancelled by user", calls[0].Error)

	body, err := json.Marshal(calls[0])
	require.NoError(t, err)
	assert.Contains(t, string(body), `"cancelled":true`)

	recs := appender.snapshot()
	require.Len(t, recs, 1)
	assert.Equal(t, 130, recs[0].ExitCode, "Cancelled bucket must render as exit 130 locally")
}

func TestEmitter_EmitEnriched_NonCancelled_OmitsCancelled(t *testing.T) {
	putter := &recordingPutter{}
	e := &wrapperless.Emitter{Client: putter}

	e.EmitEnriched(newBucket(), wrapperless.HitStats{Rate: 0.5})

	calls := putter.snapshot()
	require.Len(t, calls, 1)

	body, err := json.Marshal(calls[0])
	require.NoError(t, err)
	assert.NotContains(t, string(body), "cancelled",
		"non-cancelled enriched row must omit the cancelled field (omitempty)")
}

func TestEmitter_EmitSlim_DoesNotCarryCancelled(t *testing.T) {
	putter := &recordingPutter{}
	e := &wrapperless.Emitter{Client: putter}

	b := newBucket()
	b.Cancelled = true
	b.Success = false
	b.SuccessKnown = true

	e.EmitSlim(b)

	calls := putter.snapshot()
	require.Len(t, calls, 1)
	assert.False(t, calls[0].Success, "slim stays at zero-value Success")
	assert.False(t, calls[0].Cancelled, "slim must not carry Cancelled on the wire")
	assert.Empty(t, calls[0].Error)
}

func TestEmitter_EmitEnriched_BuildFailedKeepsOriginalError(t *testing.T) {
	putter := &recordingPutter{}
	e := &wrapperless.Emitter{Client: putter}

	b := newBucket()
	b.Success = false
	b.SuccessKnown = true

	e.EmitEnriched(b, wrapperless.HitStats{})

	calls := putter.snapshot()
	require.Len(t, calls, 1)
	assert.False(t, calls[0].Cancelled)
	assert.Equal(t, "xcode build failed", calls[0].Error, "non-cancel failure must keep the original message")
}

func parentedBucket(parent string) wrapperless.Bucket {
	b := newBucket()
	b.ParentInvocationID = parent

	return b
}

func TestEmitter_EmitEnriched_FiresRelationOnSuccess(t *testing.T) {
	relMock := &InvocationRelationPutterMock{}
	now := time.Unix(500, 0)
	e := &wrapperless.Emitter{
		Client:         &recordingPutter{},
		RelationClient: relMock,
		Now:            func() time.Time { return now },
	}

	b := parentedBucket("parent-inv-id")
	e.EmitEnriched(b, wrapperless.HitStats{Rate: 0.75})
	e.Stop()

	calls := relMock.PutInvocationRelationCalls()
	require.Len(t, calls, 1, "a successful enriched PUT with a known parent must emit exactly one relation")

	assert.Equal(t, multiplatform.InvocationRelation{
		ParentInvocationID: "parent-inv-id",
		ChildInvocationID:  b.InvocationID,
		InvocationDate:     now,
		BuildTool:          "xcode",
	}, calls[0].Rel)
}

func TestEmitter_EmitEnriched_SkipsParentReportingWhenParentUnknown(t *testing.T) {
	relMock := &InvocationRelationPutterMock{}
	statsMock := &ChildStatsWriterMock{}
	putter := &recordingPutter{}
	e := &wrapperless.Emitter{
		Client:         putter,
		RelationClient: relMock,
		ChildStats:     statsMock,
	}

	e.EmitEnriched(newBucket(), wrapperless.HitStats{Rate: 0.5})
	e.Stop()

	require.Len(t, putter.snapshot(), 1, "enriched PUT must still fire even without a parent")
	assert.Empty(t, relMock.PutInvocationRelationCalls(), "no parent ⇒ no relation call")
	assert.Empty(t, statsMock.WriteChildStatsCalls(), "no parent ⇒ no child stats entry")
}

func TestEmitter_EmitEnriched_SkipsRelationWhenClientNil(t *testing.T) {
	putter := &recordingPutter{}
	statsMock := &ChildStatsWriterMock{}
	e := &wrapperless.Emitter{
		Client:     putter,
		ChildStats: statsMock,
	}

	assert.NotPanics(t, func() {
		e.EmitEnriched(parentedBucket("parent-inv-id"), wrapperless.HitStats{Rate: 0.5})
		e.Stop()
	}, "nil RelationClient must be silently skipped, not panic")

	assert.Len(t, putter.snapshot(), 1, "enriched PUT must still fire when RelationClient is nil")
	assert.Len(t, statsMock.WriteChildStatsCalls(), 1, "child stats do not depend on the relation client")
}

func TestEmitter_EmitEnriched_WritesChildStatsOnSuccess(t *testing.T) {
	statsMock := &ChildStatsWriterMock{}
	e := &wrapperless.Emitter{
		Client:     &recordingPutter{},
		ChildStats: statsMock,
		Metadata:   configcommon.CacheConfigMetadata{BenchmarkPhase: "warmup"},
	}

	b := parentedBucket("parent-inv-id")
	b.Success = false
	hs := wrapperless.HitStats{Rate: 0.75, Hits: 3, Total: 4}
	e.EmitEnriched(b, hs)

	calls := statsMock.WriteChildStatsCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, wrapperless.ChildStats{
		ParentInvocationID: "parent-inv-id",
		ChildInvocationID:  b.InvocationID,
		HitStats:           hs,
		BenchmarkPhase:     "warmup",
		Failed:             true,
	}, calls[0].Stats)
}

func TestEmitter_EmitEnriched_SkipsParentReportingWhenEnrichedPUTFails(t *testing.T) {
	relMock := &InvocationRelationPutterMock{}
	statsMock := &ChildStatsWriterMock{}
	dir := t.TempDir()
	path := filepath.Join(dir, "pending-enriched.ndjson")
	e := &wrapperless.Emitter{
		Client:              failingPutter{},
		RelationClient:      relMock,
		ChildStats:          statsMock,
		PendingEnrichedPath: path,
	}

	e.EmitEnriched(parentedBucket("parent-inv-id"), wrapperless.HitStats{Rate: 0.5})
	e.Stop()

	assert.Empty(t, relMock.PutInvocationRelationCalls(), "a failed enriched PUT must not emit a relation")
	assert.Empty(t, statsMock.WriteChildStatsCalls(), "a failed enriched PUT must not write child stats")

	_, err := os.Stat(path)
	assert.NoError(t, err, "failing enriched PUT must persist a pending row")
}

func TestEmitter_EmitEnriched_RelationErrorOnlyWarns(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pending-enriched.ndjson")

	logger := &utilsMocks.Logger{}
	for _, method := range []string{"Debugf", "Warnf"} {
		args := []any{}
		for range 6 {
			args = append(args, mock.Anything)
			logger.On(method, args...).Return().Maybe()
		}
	}
	relMock := &InvocationRelationPutterMock{
		PutInvocationRelationFunc: func(_ multiplatform.InvocationRelation) error {
			return errors.New("relation 500")
		},
	}
	putter := &recordingPutter{}
	e := &wrapperless.Emitter{
		Client:              putter,
		RelationClient:      relMock,
		PendingEnrichedPath: path,
		Logger:              logger,
	}

	b := parentedBucket("parent-inv-id")
	e.EmitEnriched(b, wrapperless.HitStats{Rate: 0.5})
	e.Stop()

	require.Len(t, putter.snapshot(), 1)
	require.Len(t, relMock.PutInvocationRelationCalls(), 1)
	logger.AssertCalled(t, "Warnf", "wrapperless relation PUT parent=%s child=%s failed: %s", "parent-inv-id", b.InvocationID, mock.Anything)

	_, err := os.Stat(path)
	assert.True(t, os.IsNotExist(err), "a failed relation PUT must not re-persist the enriched row — the BE invocation row is already saved")
}

func TestEmitter_EmitEnriched_SlowRelationDoesNotBlockEmit(t *testing.T) {
	release := make(chan struct{})
	relMock := &InvocationRelationPutterMock{
		PutInvocationRelationFunc: func(_ multiplatform.InvocationRelation) error {
			<-release

			return nil
		},
	}
	e := &wrapperless.Emitter{
		Client:         &recordingPutter{},
		RelationClient: relMock,
		RelationWait:   20 * time.Millisecond,
	}

	emitted := make(chan struct{})
	go func() {
		e.EmitEnriched(parentedBucket("parent-inv-id"), wrapperless.HitStats{Rate: 0.5})
		close(emitted)
	}()

	select {
	case <-emitted:
	case <-time.After(time.Second):
		t.Fatal("EmitEnriched blocked on the relation PUT")
	}

	stopped := make(chan struct{})
	go func() {
		e.Stop()
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Stop must give up on a stuck relation after RelationWait")
	}

	close(release)
}

// The drained row carries the parent it was persisted with, not the draining
// emitter's state: the ledger may come from an earlier proxy or build.
func TestEmitter_DrainPath_ReportsPersistedParent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pending-enriched.ndjson")

	seed := &wrapperless.Emitter{
		Client:              &recordingPutter{fails: 10},
		PendingEnrichedPath: path,
	}
	hs := wrapperless.HitStats{Rate: 0.5, Hits: 1, Total: 2}
	seed.EmitEnriched(parentedBucket("persisted-parent"), hs)
	seed.EmitEnriched(newBucket(), hs)

	relMock := &InvocationRelationPutterMock{}
	statsMock := &ChildStatsWriterMock{}
	drainPutter := &recordingPutter{}
	e := &wrapperless.Emitter{
		Client:              drainPutter,
		RelationClient:      relMock,
		ChildStats:          statsMock,
		PendingEnrichedPath: path,
		DrainInterval:       time.Hour,
	}

	e.Start(context.Background())
	require.Eventually(t, func() bool {
		_, err := os.Stat(path)

		return os.IsNotExist(err)
	}, time.Second, 5*time.Millisecond, "drain must replay and clear the pending file")
	e.Stop()

	require.Len(t, drainPutter.snapshot(), 2)

	rels := relMock.PutInvocationRelationCalls()
	require.Len(t, rels, 1, "only the parented row reports to a parent")
	assert.Equal(t, "persisted-parent", rels[0].Rel.ParentInvocationID)

	stats := statsMock.WriteChildStatsCalls()
	require.Len(t, stats, 1)
	assert.Equal(t, "persisted-parent", stats[0].Stats.ParentInvocationID)
	assert.Equal(t, hs, stats[0].Stats.HitStats, "hit counts must survive the ledger round-trip")
}

func TestEmitter_StopInterruptsDrain(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pending-enriched.ndjson")

	seed := &wrapperless.Emitter{
		Client:              &recordingPutter{fails: 10},
		PendingEnrichedPath: path,
	}
	seed.EmitEnriched(newBucket(), wrapperless.HitStats{})
	seed.EmitEnriched(newBucket(), wrapperless.HitStats{})

	putter := &gatedPutter{entered: make(chan struct{}, 2), release: make(chan struct{})}
	e := &wrapperless.Emitter{
		Client:              putter,
		PendingEnrichedPath: path,
		DrainInterval:       time.Hour,
	}

	ctx, cancel := context.WithCancel(context.Background())
	e.Start(ctx)
	<-putter.entered
	cancel()
	close(putter.release)

	stopped := make(chan struct{})
	go func() {
		e.Stop()
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Stop must not wait for the whole ledger to replay")
	}

	assert.Equal(t, int32(1), putter.calls.Load(), "no PUT after cancellation")

	body, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(body), "\n"), "the unreplayed line stays on the ledger")
}

type gatedPutter struct {
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (g *gatedPutter) PutInvocation(_ analytics.Invocation) error {
	g.calls.Add(1)
	g.entered <- struct{}{}
	<-g.release

	return nil
}
