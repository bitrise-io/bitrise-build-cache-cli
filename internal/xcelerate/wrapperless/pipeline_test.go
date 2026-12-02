//go:build unit

package wrapperless_test

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/blobstats"
	configcommon "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/common"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/analytics"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildidentity"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/wrapperless"
)

type fakeProxy struct {
	mu  sync.Mutex
	ids []string
}

func (f *fakeProxy) SetCurrentBucketID(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ids = append(f.ids, id)
}

func (f *fakeProxy) snapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]string, len(f.ids))
	copy(out, f.ids)

	return out
}

func TestPipeline_StartOpensReseatsAndEmits(t *testing.T) {
	proxy := &fakeProxy{}
	putter := &recordingPutter{}

	alloc := wrapperless.NewAllocator("h", 42, 1_000)

	p := &wrapperless.Pipeline{
		HomeDir:   t.TempDir(),
		Allocator: alloc,
		Proxy:     proxy,
		Emitter:   &wrapperless.Emitter{Client: putter, DrainInterval: time.Hour},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, p.Start(ctx))
	t.Cleanup(p.Close)

	alloc.PushStart(wrapperless.Start{
		At:              time.Unix(1, 0),
		BuildRequestHex: "deadbeefdeadbeefdeadbeefdeadbeef",
		Action:          wrapperless.PrimaryActionBuild,
	})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(putter.snapshot()) > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	ids := proxy.snapshot()
	require.NotEmpty(t, ids)
	// Pipeline opens a spec on Init to keep CurrentBucketID live; the Start
	// then supersedes it. Slim must fire on the Start-opened bucket.
	calls := putter.snapshot()
	require.NotEmpty(t, calls, "slim PUT must land")
	assert.Equal(t, ids[len(ids)-1], calls[0].InvocationID)
}

// TestPipeline_SlimPUTCarriesStartAction asserts the slim phase's rendered
// command reflects the Start's action + scheme (via the Bucket passed to
// OnOpenInvoc), not a bare default "build" verb. Covers the regression
// where every slim row read "build [scheme]" even for archive / test / analyze.
func TestPipeline_SlimPUTCarriesStartAction(t *testing.T) {
	proxy := &fakeProxy{}
	putter := &recordingPutter{}

	alloc := wrapperless.NewAllocator("h", 42, 1_000)

	p := &wrapperless.Pipeline{
		HomeDir:   t.TempDir(),
		Allocator: alloc,
		Proxy:     proxy,
		Emitter:   &wrapperless.Emitter{Client: putter, DrainInterval: time.Hour},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, p.Start(ctx))
	t.Cleanup(p.Close)

	// Drive an Archive Start — slim PUT must render "archive [Seek]", not "build [Seek]".
	alloc.PushStart(wrapperless.Start{
		At:              time.Unix(1, 0),
		BuildRequestHex: "feedfacefeedfacefeedfacefeedface",
		Action:          wrapperless.PrimaryActionArchive,
	})

	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if len(putter.snapshot()) > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	calls := putter.snapshot()
	require.NotEmpty(t, calls)
	// Scheme is empty because Start has no scheme — the bare verb "archive"
	// is the actual slim-phase payload. The regression fixed by S5: without
	// it this read "build".
	assert.Equal(t, "archive", calls[0].Command, "slim PUT must carry Start.Action, not default to build")
}

type blockingPutter struct {
	mu    sync.Mutex
	block chan struct{}
	calls []analytics.Invocation
}

func (b *blockingPutter) PutInvocation(inv analytics.Invocation) error {
	<-b.block
	b.mu.Lock()
	b.calls = append(b.calls, inv)
	b.mu.Unlock()

	return nil
}

func (b *blockingPutter) snapshot() []analytics.Invocation {
	b.mu.Lock()
	defer b.mu.Unlock()

	out := make([]analytics.Invocation, len(b.calls))
	copy(out, b.calls)

	return out
}

// TestPipeline_SlowPUTDoesNotBlockProxyStamp asserts the proxy's
// CurrentBucketID is reseated for the next build even while the previous
// build's enriched PUT is still in flight — i.e. HTTP latency does not stall
// the Allocator reader.
func TestPipeline_SlowPUTDoesNotBlockProxyStamp(t *testing.T) {
	proxy := &fakeProxy{}
	putter := &blockingPutter{block: make(chan struct{})}

	alloc := wrapperless.NewAllocator("h", 42, 1_000)

	p := &wrapperless.Pipeline{
		HomeDir:   t.TempDir(),
		Allocator: alloc,
		Proxy:     proxy,
		Emitter:   &wrapperless.Emitter{Client: putter, DrainInterval: time.Hour},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, p.Start(ctx))
	t.Cleanup(func() {
		close(putter.block)
		p.Close()
	})

	// Build 1 Start + End → enriched PUT enters worker queue, blocks on
	// putter.block. Allocator reader must remain free to drain the next event.
	alloc.PushStart(wrapperless.Start{
		At:              time.Unix(1, 0),
		BuildRequestHex: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Action:          wrapperless.PrimaryActionBuild,
	})
	alloc.PushEnd(wrapperless.End{
		At:               time.Unix(2, 0),
		Scheme:           "Build1",
		Action:           wrapperless.PrimaryActionBuild,
		UniqueIdentifier: "end-1",
		Duration:         time.Second,
		Success:          true,
	})

	// Build 2 Start lands behind the slow PUT.
	alloc.PushStart(wrapperless.Start{
		At:              time.Unix(3, 0),
		BuildRequestHex: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		Action:          wrapperless.PrimaryActionBuild,
	})

	// Wait for the proxy to see three stamps:
	//   1. initial spec (Init)
	//   2. build 1 real bucket
	//   3. spec opened after build 1 End OR build 2 real bucket
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if len(proxy.snapshot()) >= 3 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	ids := proxy.snapshot()
	require.GreaterOrEqual(t, len(ids), 3, "proxy must be reseated for build 2 while enriched PUT is still blocked")
}

func TestPipeline_RelationCarriesPerBuildParent(t *testing.T) {
	putter := &recordingPutter{}
	relMock := &InvocationRelationPutterMock{}
	alloc := wrapperless.NewAllocator("h", 42, 1_000)

	p := &wrapperless.Pipeline{
		HomeDir:   t.TempDir(),
		Allocator: alloc,
		Proxy:     &fakeProxy{},
		Emitter:   &wrapperless.Emitter{Client: putter, RelationClient: relMock, DrainInterval: time.Hour},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, p.Start(ctx))

	builds := []struct{ hex, scheme, parent string }{
		{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "BuildA", "parent-A"},
		{"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "BuildB", "parent-B"},
		{"cccccccccccccccccccccccccccccccc", "BuildC", ""},
	}
	for i, b := range builds {
		alloc.PushStart(wrapperless.Start{At: time.Unix(int64(10*i), 0), BuildRequestHex: b.hex, Action: wrapperless.PrimaryActionBuild})
		p.RegisterPeer(os.Getpid(), wrapperless.AncestryCLI, 1, b.parent)
		alloc.PushEnd(wrapperless.End{
			At:               time.Unix(int64(10*i+1), 0),
			Scheme:           b.scheme,
			Action:           wrapperless.PrimaryActionBuild,
			UniqueIdentifier: b.hex,
			Success:          true,
		})
	}

	require.Eventually(t, func() bool {
		n := 0
		for _, c := range putter.snapshot() {
			if c.Success {
				n++
			}
		}

		return n == len(builds)
	}, 2*time.Second, 5*time.Millisecond)
	p.Close()

	childByScheme := map[string]string{}
	for _, c := range putter.snapshot() {
		for _, b := range builds {
			if strings.Contains(c.Command, b.scheme) {
				childByScheme[b.scheme] = c.InvocationID
			}
		}
	}

	parentByChild := map[string]string{}
	for _, c := range relMock.PutInvocationRelationCalls() {
		parentByChild[c.Rel.ChildInvocationID] = c.Rel.ParentInvocationID
	}

	assert.Equal(t, map[string]string{
		childByScheme["BuildA"]: "parent-A",
		childByScheme["BuildB"]: "parent-B",
	}, parentByChild, "each relation carries its own build's parent; a parentless build sends none")
}

type busyBlobs struct{}

func (busyBlobs) TakeSnapshot() *blobstats.Snapshot {
	return &blobstats.Snapshot{Download: blobstats.DirectionSnapshot{OpCount: 1}} //nolint:exhaustruct
}

func startParentPipeline(t *testing.T, putter wrapperless.InvocationPutter, blobs wrapperless.BlobStatsSource) (*wrapperless.Pipeline, *wrapperless.Allocator, *ChildStatsWriterMock, *InvocationRelationPutterMock) {
	t.Helper()

	alloc := wrapperless.NewAllocator("h", 42, 1_000)
	stats := &ChildStatsWriterMock{}
	relations := &InvocationRelationPutterMock{}
	p := &wrapperless.Pipeline{
		HomeDir:   t.TempDir(),
		Allocator: alloc,
		BlobStats: blobs,
		Proxy:     &fakeProxy{},
		Emitter: &wrapperless.Emitter{
			Client:         putter,
			RelationClient: relations,
			ChildStats:     stats,
			Metadata:       configcommon.CacheConfigMetadata{BenchmarkPhase: "warmup"},
			DrainInterval:  time.Hour,
		},
	}
	require.NoError(t, p.Start(context.Background()))

	return p, alloc, stats, relations
}

func bucketIDForHex(hex string) string {
	return buildidentity.Derive(buildidentity.Anchor{Hostname: "h", PID: 42, StartTimeMS: 1_000, BuildRequestHex: hex})
}

const parentBuildHex = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestPipeline_ChildStatsWrittenAtBucketReadyBeforePUT(t *testing.T) {
	putter := &blockingPutter{block: make(chan struct{})}
	p, alloc, stats, _ := startParentPipeline(t, putter, nil)
	t.Cleanup(func() {
		close(putter.block)
		p.Close()
	})

	alloc.PushStart(wrapperless.Start{At: time.Unix(1, 0), BuildRequestHex: parentBuildHex, Action: wrapperless.PrimaryActionBuild})
	p.RegisterPeer(os.Getpid(), wrapperless.AncestryCLI, 1, "rn-parent")
	alloc.PushEnd(wrapperless.End{At: time.Unix(2, 0), Scheme: "App", Action: wrapperless.PrimaryActionBuild, UniqueIdentifier: parentBuildHex, Success: false})

	require.Eventually(t, func() bool { return len(stats.WriteChildStatsCalls()) == 1 }, 2*time.Second, 5*time.Millisecond)
	assert.Empty(t, putter.snapshot(), "no PUT has completed")
	assert.Equal(t, wrapperless.ChildStats{
		ParentInvocationID: "rn-parent",
		ChildInvocationID:  bucketIDForHex(parentBuildHex),
		BenchmarkPhase:     "warmup",
		Failed:             true,
	}, stats.WriteChildStatsCalls()[0].Stats)
}

func TestPipeline_FlushParentWritesChildStatsBeforeReturning(t *testing.T) {
	p, alloc, stats, _ := startParentPipeline(t, &recordingPutter{}, nil)
	t.Cleanup(p.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	alloc.PushStart(wrapperless.Start{At: time.Unix(1, 0), BuildRequestHex: parentBuildHex, Action: wrapperless.PrimaryActionBuild})
	p.RegisterPeer(os.Getpid(), wrapperless.AncestryCLI, 1, "rn-parent")

	require.True(t, p.FlushParent(ctx, "other-parent"))
	assert.Empty(t, stats.WriteChildStatsCalls(), "another parent's flush leaves the build open")

	require.True(t, p.FlushParent(ctx, "rn-parent"))

	calls := stats.WriteChildStatsCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, "rn-parent", calls[0].Stats.ParentInvocationID)
	assert.Equal(t, bucketIDForHex(parentBuildHex), calls[0].Stats.ChildInvocationID)
}

func TestPipeline_FlushParentAfterEndAddsNoSecondEntry(t *testing.T) {
	p, alloc, stats, _ := startParentPipeline(t, &recordingPutter{}, busyBlobs{})
	t.Cleanup(p.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	alloc.PushStart(wrapperless.Start{At: time.Unix(1, 0), BuildRequestHex: parentBuildHex, Action: wrapperless.PrimaryActionBuild})
	p.RegisterPeer(os.Getpid(), wrapperless.AncestryCLI, 1, "rn-parent")
	alloc.PushEnd(wrapperless.End{At: time.Unix(2, 0), Scheme: "App", Action: wrapperless.PrimaryActionBuild, UniqueIdentifier: parentBuildHex, Success: true})
	p.RegisterPeer(os.Getpid(), wrapperless.AncestryCLI, 1, "rn-parent")

	require.True(t, p.FlushParent(ctx, "rn-parent"))

	calls := stats.WriteChildStatsCalls()
	require.Len(t, calls, 1, "the End already closed the build; queued events are handled before the flush")
	assert.False(t, calls[0].Stats.Failed)

	p.RegisterPeer(os.Getpid(), wrapperless.AncestryCLI, 1, "")
	alloc.PushEnd(wrapperless.End{At: time.Unix(4, 0), Scheme: "App", Action: wrapperless.PrimaryActionBuild, UniqueIdentifier: "WARM", Success: true})
	require.True(t, p.FlushParent(ctx, "barrier"))

	assert.Len(t, stats.WriteChildStatsCalls(), 1, "a later parentless warm build inherits nothing from the flushed parent")
}

func TestPipeline_FlushParentEmitsStartlessBuildAfterAnotherParentsEnd(t *testing.T) {
	p, alloc, stats, relations := startParentPipeline(t, &recordingPutter{}, busyBlobs{})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	alloc.PushStart(wrapperless.Start{At: time.Unix(1, 0), BuildRequestHex: parentBuildHex, Action: wrapperless.PrimaryActionBuild})
	p.RegisterPeer(os.Getpid(), wrapperless.AncestryCLI, 1, "other-parent")
	alloc.PushEnd(wrapperless.End{At: time.Unix(2, 0), Scheme: "Other", Action: wrapperless.PrimaryActionBuild, UniqueIdentifier: parentBuildHex, Success: true})
	p.RegisterPeer(os.Getpid(), wrapperless.AncestryCLI, 1, "rn-parent")

	require.True(t, p.FlushParent(ctx, "rn-parent"))

	var rnChild string
	for _, c := range stats.WriteChildStatsCalls() {
		if c.Stats.ParentInvocationID == "rn-parent" {
			require.Empty(t, rnChild, "exactly one child-stats entry for the flushed parent")
			rnChild = c.Stats.ChildInvocationID
		}
	}
	require.NotEmpty(t, rnChild)

	p.Close()

	var rnRelations []string
	for _, c := range relations.PutInvocationRelationCalls() {
		if c.Rel.ParentInvocationID == "rn-parent" {
			rnRelations = append(rnRelations, c.Rel.ChildInvocationID)
		}
	}
	assert.Equal(t, []string{rnChild}, rnRelations)
}
