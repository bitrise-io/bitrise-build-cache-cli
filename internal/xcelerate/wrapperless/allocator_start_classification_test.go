//go:build unit

package wrapperless

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const archiveHex = "73914a4f8b2ea36cdcca0fda44f2df78"

type bucketLog struct {
	mu      sync.Mutex
	opened  []Bucket
	emitted []Bucket
}

func (l *bucketLog) onOpen(b Bucket) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if b.Reason != BucketReasonSpeculative {
		l.opened = append(l.opened, b)
	}
}

func (l *bucketLog) onReady(b Bucket) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.emitted = append(l.emitted, b)
}

func (l *bucketLog) snapshot() ([]Bucket, []Bucket) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return append([]Bucket(nil), l.opened...), append([]Bucket(nil), l.emitted...)
}

func newLoggedAllocator(t *testing.T, now time.Time) (*Allocator, *fakeBlobSource, *bucketLog) {
	t.Helper()

	log := &bucketLog{}
	a, blobs := newTestAllocator(t, log.onReady)
	a.OnOpenInvoc = log.onOpen
	a.Now = func() time.Time { return now }
	a.Init()

	return a, blobs, log
}

func archiveStart(at time.Time) Start {
	return Start{At: at, BuildRequestHex: archiveHex, Action: PrimaryActionArchive, Scheme: "Nuke"}
}

func TestAllocator_ArchiveStart_NoTrafficNoEnd_StillProducesArchiveRow(t *testing.T) {
	t0 := time.Unix(1000, 0)
	a, _, log := newLoggedAllocator(t, t0)

	a.Handle(TimelineEvent{Kind: EventKindStart, Start: archiveStart(t0.Add(time.Second))})

	opened, emitted := log.snapshot()
	require.Len(t, opened, 1, "slim row must be opened without any CAS traffic")
	assert.Equal(t, "archive [Nuke]", shortCommand(opened[0]))
	assert.Empty(t, emitted)

	a.Handle(TimelineEvent{Kind: EventKindStart, Start: Start{At: t0.Add(time.Minute), BuildRequestHex: "0123456789abcdef0123456789abcdef", Action: PrimaryActionBuild}})

	_, emitted = log.snapshot()
	require.Len(t, emitted, 1)
	assert.Equal(t, opened[0].InvocationID, emitted[0].InvocationID)
	assert.Equal(t, "archive [Nuke]", shortCommand(emitted[0]))
}

func TestAllocator_ArchiveStart_IDEQuitNoEnd_KeepsLabelAndRealStart(t *testing.T) {
	specOpen := time.Unix(1000, 0)
	buildStart := specOpen.Add(20 * time.Second)
	a, blobs, log := newLoggedAllocator(t, specOpen)

	blobs.set(3)
	a.Handle(TimelineEvent{Kind: EventKindStart, Start: archiveStart(buildStart)})
	blobs.set(540)
	a.Handle(TimelineEvent{Kind: EventKindQuit, Quit: Quit{At: buildStart.Add(15 * time.Second), PID: 42, AncestryIDE: true}})

	require.Eventually(t, func() bool {
		_, emitted := log.snapshot()

		return len(emitted) == 2
	}, time.Second, 5*time.Millisecond)

	_, emitted := log.snapshot()
	assert.Equal(t, BucketReasonIDEBackground, emitted[0].Reason, "pre-Start traffic stays on its own row")

	archive := emitted[1]
	assert.Equal(t, "archive [Nuke]", shortCommand(archive))
	assert.Equal(t, BucketReasonEndOfPrior, archive.Reason)
	assert.Equal(t, buildStart, archive.StartAt, "row must start at the build, not at the spec open")
	assert.Equal(t, int64(540), archive.BlobStats.Download.OpCount)
}

func TestAllocator_AnalyzeStart_SlimRowSaysAnalyze(t *testing.T) {
	t0 := time.Unix(1000, 0)
	a, _, log := newLoggedAllocator(t, t0)

	a.Handle(TimelineEvent{Kind: EventKindStart, Start: Start{At: t0, BuildRequestHex: archiveHex, Action: PrimaryActionAnalyze}})
	a.Handle(TimelineEvent{Kind: EventKindEnd, End: End{
		At: t0.Add(8 * time.Second), Scheme: "Nuke", Project: "Nuke", Action: PrimaryActionAnalyze,
		Success: true, UniqueIdentifier: "BCCDADFA-3CA0-4502-BFC6-B155DF96A839",
	}})

	opened, emitted := log.snapshot()
	require.Len(t, opened, 1)
	assert.Equal(t, "analyze", shortCommand(opened[0]))
	require.Len(t, emitted, 1)
	assert.Equal(t, "analyze [Nuke]", shortCommand(emitted[0]))
}

// TestAllocator_EndStaysAuthoritative pins the Xcode 27.2 behaviour: with an
// End present, the Start-side bucket must yield the same row the End-only
// (spec-promote) path produced before Starts were classified.
func TestAllocator_EndStaysAuthoritative(t *testing.T) {
	t0 := time.Unix(1000, 0)

	for _, tc := range []struct {
		name  string
		start Start
		end   End
		want  string
	}{
		{
			name:  "archive",
			start: archiveStart(t0),
			end:   End{Scheme: "Nuke", Project: "Nuke", Action: PrimaryActionArchive, Success: true, UniqueIdentifier: "05A68062"},
			want:  "archive [Nuke]",
		},
		{
			name:  "failed archive",
			start: archiveStart(t0),
			end:   End{Scheme: "Nuke", Project: "Nuke", Action: PrimaryActionArchive, Success: false, UniqueIdentifier: "05A68062"},
			want:  "archive [Nuke]",
		},
		{
			name:  "analyze",
			start: Start{At: t0, BuildRequestHex: archiveHex, Action: PrimaryActionAnalyze},
			end:   End{Scheme: "PkgProbe", Workspace: "PkgProbe", Action: PrimaryActionAnalyze, Success: true, UniqueIdentifier: "795D6DCF"},
			want:  "analyze [PkgProbe]",
		},
		{
			name:  "test",
			start: Start{At: t0, BuildRequestHex: archiveHex, Action: PrimaryActionBuild},
			end:   End{Scheme: "Nuke", Project: "Nuke", Action: PrimaryActionTest, Success: true, UniqueIdentifier: "D0671B99"},
			want:  "test [Nuke]",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.end.At = t0.Add(10 * time.Second)
			tc.end.Duration = 9 * time.Second

			endOnly, _, endOnlyLog := newLoggedAllocator(t, t0)
			endOnly.Handle(TimelineEvent{Kind: EventKindEnd, End: tc.end})

			withStart, _, withStartLog := newLoggedAllocator(t, t0)
			withStart.Handle(TimelineEvent{Kind: EventKindStart, Start: tc.start})
			withStart.Handle(TimelineEvent{Kind: EventKindEnd, End: tc.end})

			_, before := endOnlyLog.snapshot()
			_, after := withStartLog.snapshot()
			require.Len(t, before, 1)
			require.Len(t, after, 1)

			assert.Equal(t, tc.want, shortCommand(before[0]))
			assert.Equal(t, tc.want, shortCommand(after[0]))
			assert.Equal(t, before[0].Scheme, after[0].Scheme)
			assert.Equal(t, before[0].Action, after[0].Action)
			assert.Equal(t, before[0].Success, after[0].Success)
			assert.Equal(t, before[0].SuccessKnown, after[0].SuccessKnown)
			assert.Equal(t, BucketReasonEndMatched, after[0].Reason)
		})
	}
}

func TestAllocator_StartScheme_EndSchemePrecedence(t *testing.T) {
	t0 := time.Unix(1000, 0)

	for _, tc := range []struct {
		name, endScheme, want string
	}{
		{"empty End scheme keeps Start scheme", "", "Nuke"},
		{"End scheme wins", "NukeUI", "NukeUI"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, log := newLoggedAllocator(t, t0)
			a.Handle(TimelineEvent{Kind: EventKindStart, Start: archiveStart(t0)})
			a.Handle(TimelineEvent{Kind: EventKindEnd, End: End{
				At: t0.Add(time.Second), Scheme: tc.endScheme, Action: PrimaryActionArchive, UniqueIdentifier: "UID",
			}})

			_, emitted := log.snapshot()
			require.Len(t, emitted, 1)
			assert.Equal(t, tc.want, emitted[0].Scheme)
		})
	}
}

func TestDDWatcherToAllocator_RealArchiveLayout_OpensArchiveRow(t *testing.T) {
	fakeHome := t.TempDir()
	root := filepath.Join(fakeHome, "Library", "Developer", "Xcode", "DerivedData", "pkgprobe-abc")
	dir := archiveXCBuildDataDir(root, "PkgProbe", archiveHex)

	a, _, log := newLoggedAllocator(t, time.Unix(1000, 0))

	src := newFakeEventSource()
	w := &DDWatcher{
		HomeDir:   fakeHome,
		OnStart:   func(s Start) { a.Handle(TimelineEvent{Kind: EventKindStart, Start: s}) },
		NewSource: func() (DirEventSource, error) { return src, nil },
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, w.Start(ctx))

	writeBuildRequestFixture(t, dir, "archive-pkg")
	src.events <- Event{Path: dir, Op: EventCreate}

	require.Eventually(t, func() bool {
		opened, _ := log.snapshot()

		return len(opened) == 1
	}, 2*time.Second, 5*time.Millisecond)

	w.Close()

	opened, _ := log.snapshot()
	assert.Equal(t, "archive [PkgProbe]", shortCommand(opened[0]))
}
