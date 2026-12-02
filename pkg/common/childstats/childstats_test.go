//go:build unit

package childstats

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)

	return home
}

func TestLedgerPaths(t *testing.T) {
	setHome(t)

	dir := LedgerDir("parent-x")
	assert.True(t, filepath.IsAbs(dir))
	assert.Contains(t, dir, filepath.Join(".bitrise", "cache", "invocations", "parent-x"))

	path := LedgerPath("parent-x", "child-y")
	assert.Equal(t, filepath.Join(dir, "child-y.childstats.json"), path)
}

func TestWriter_Write_CreatesAtomicFile(t *testing.T) {
	setHome(t)

	entry := Entry{
		ChildInvocationID:  "child-1",
		ParentInvocationID: "parent-1",
		BuildTool:          "gradle",
		HitRate:            0.75,
		Hits:               3,
		Total:              4,
	}

	require.NoError(t, NewWriter().Write(entry))

	path := LedgerPath("parent-1", "child-1")
	data, err := os.ReadFile(path) //nolint:gosec
	require.NoError(t, err)

	var got Entry
	require.NoError(t, json.Unmarshal(data, &got))

	assert.Equal(t, "child-1", got.ChildInvocationID)
	assert.Equal(t, "parent-1", got.ParentInvocationID)
	assert.Equal(t, "gradle", got.BuildTool)
	assert.InDelta(t, 0.75, got.HitRate, 1e-6)
	assert.Equal(t, int64(3), got.Hits)
	assert.Equal(t, int64(4), got.Total)
	assert.Equal(t, SchemaVersion, got.SchemaVersion)
	assert.False(t, got.WrittenAt.IsZero())

	// No stray temp files next to the final entry.
	dirEntries, err := os.ReadDir(LedgerDir("parent-1"))
	require.NoError(t, err)
	for _, de := range dirEntries {
		assert.False(t, filepath.Ext(de.Name()) == ".tmp", "unexpected tmp leftover: %s", de.Name())
	}
}

func TestWriter_Write_NoOpWhenIDsMissing(t *testing.T) {
	home := setHome(t)

	require.NoError(t, NewWriter().Write(Entry{ChildInvocationID: "c"}))
	require.NoError(t, NewWriter().Write(Entry{ParentInvocationID: "p"}))

	// No directory should have been created.
	_, err := os.Stat(filepath.Join(home, ".bitrise", "cache", "invocations"))
	assert.True(t, os.IsNotExist(err))
}

func TestWriter_RequireLedgerDir(t *testing.T) {
	entry := Entry{ChildInvocationID: "child", ParentInvocationID: "parent", BuildTool: "xcode", Hits: 1, Total: 1}

	t.Run("missing dir is skipped, not created", func(t *testing.T) {
		setHome(t)

		require.NoError(t, (&Writer{RequireLedgerDir: true}).Write(entry))

		assert.NoDirExists(t, LedgerDir("parent"))
	})

	t.Run("existing dir is written", func(t *testing.T) {
		setHome(t)
		require.NoError(t, WriteParent("parent", ParentRecord{PID: 42, StartTimeMS: 1700}))

		require.NoError(t, (&Writer{RequireLedgerDir: true}).Write(entry))

		assert.FileExists(t, LedgerPath("parent", "child"))
	})

	t.Run("default writer still creates the dir", func(t *testing.T) {
		setHome(t)

		require.NoError(t, NewWriter().Write(entry))

		assert.FileExists(t, LedgerPath("parent", "child"))
	})
}

func TestAggregator_Compute_MissingDirReturnsEmpty(t *testing.T) {
	setHome(t)

	summary, err := NewAggregator("nobody").Compute()
	require.NoError(t, err)
	assert.Equal(t, 0, summary.ChildCount)
	assert.Equal(t, float32(0), summary.MeanHitRate)
}

func TestAggregator_Compute_SimpleMeanAndByTool(t *testing.T) {
	setHome(t)

	w := NewWriter()
	require.NoError(t, w.Write(Entry{ParentInvocationID: "p", ChildInvocationID: "a", BuildTool: "gradle", HitRate: 0.2, Hits: 2, Total: 10}))
	require.NoError(t, w.Write(Entry{ParentInvocationID: "p", ChildInvocationID: "b", BuildTool: "gradle", HitRate: 0.8, Hits: 8, Total: 10}))
	require.NoError(t, w.Write(Entry{ParentInvocationID: "p", ChildInvocationID: "c", BuildTool: "ccache", HitRate: 0.5, Hits: 5, Total: 10}))

	summary, err := NewAggregator("p").Compute()
	require.NoError(t, err)

	assert.Equal(t, 3, summary.ChildCount)
	assert.Equal(t, 0, summary.SkippedCount)
	assert.Equal(t, 0, summary.NoActivityCount)
	assert.InDelta(t, 0.5, summary.MeanHitRate, 1e-6)

	gradle, ok := summary.ByTool["gradle"]
	require.True(t, ok)
	assert.Equal(t, 2, gradle.Count)
	assert.InDelta(t, 0.5, gradle.MeanHitRate, 1e-6)

	ccache, ok := summary.ByTool["ccache"]
	require.True(t, ok)
	assert.Equal(t, 1, ccache.Count)
	assert.InDelta(t, 0.5, ccache.MeanHitRate, 1e-6)
}

func TestAggregator_Compute_IncludesBaselineWithCount(t *testing.T) {
	setHome(t)

	w := NewWriter()
	require.NoError(t, w.Write(Entry{ParentInvocationID: "p", ChildInvocationID: "a", BuildTool: "gradle", HitRate: 0.9, Hits: 9, Total: 10}))
	// Baseline run: cache disabled but task still ran cacheable steps locally;
	// writer reports Total > 0 with HitRate 0%. Must still count as baseline.
	require.NoError(t, w.Write(Entry{
		ParentInvocationID: "p",
		ChildInvocationID:  "b",
		BuildTool:          "gradle",
		HitRate:            0.0,
		Hits:               0,
		Total:              10,
		BenchmarkPhase:     BenchmarkPhaseBaseline,
	}))

	summary, err := NewAggregator("p").Compute()
	require.NoError(t, err)
	assert.Equal(t, 2, summary.ChildCount)
	assert.Equal(t, 1, summary.BaselineCount)
	assert.Equal(t, 0, summary.SkippedCount)
	assert.Equal(t, 0, summary.NoActivityCount)
	assert.InDelta(t, 0.45, summary.MeanHitRate, 1e-6)
}

func TestAggregator_Compute_WeightedHitRate(t *testing.T) {
	setHome(t)

	w := NewWriter()
	require.NoError(t, w.Write(Entry{
		ParentInvocationID: "p", ChildInvocationID: "small", BuildTool: "gradle",
		HitRate: 1.0, Hits: 1, Total: 1,
	}))
	require.NoError(t, w.Write(Entry{
		ParentInvocationID: "p", ChildInvocationID: "big", BuildTool: "gradle",
		HitRate: 0.5, Hits: 50, Total: 100,
	}))

	summary, err := NewAggregator("p").Compute()
	require.NoError(t, err)

	assert.InDelta(t, 0.75, summary.MeanHitRate, 1e-6)
	assert.InDelta(t, 51.0/101.0, summary.WeightedHitRate, 1e-6)
	assert.Equal(t, int64(51), summary.TotalHits)
	assert.Equal(t, int64(101), summary.TotalCount)

	gradle := summary.ByTool["gradle"]
	assert.InDelta(t, 51.0/101.0, gradle.WeightedHitRate, 1e-6)
	assert.Equal(t, int64(51), gradle.TotalHits)
	assert.Equal(t, int64(101), gradle.TotalCount)
}

func TestAggregator_Compute_SkipsMalformedFiles(t *testing.T) {
	setHome(t)

	w := NewWriter()
	require.NoError(t, w.Write(Entry{ParentInvocationID: "p", ChildInvocationID: "good", BuildTool: "gradle", HitRate: 0.4, Hits: 4, Total: 10}))

	bad := filepath.Join(LedgerDir("p"), "broken"+EntryFileSuffix)
	require.NoError(t, os.WriteFile(bad, []byte("{not json"), 0o600))

	summary, err := NewAggregator("p").Compute()
	require.NoError(t, err)
	assert.Equal(t, 1, summary.ChildCount)
	assert.Equal(t, 1, summary.SkippedCount)
	assert.InDelta(t, 0.4, summary.MeanHitRate, 1e-6)
}

func TestAggregator_Compute_IgnoresUnrelatedFilesAndSubdirs(t *testing.T) {
	setHome(t)

	w := NewWriter()
	require.NoError(t, w.Write(Entry{ParentInvocationID: "p", ChildInvocationID: "a", BuildTool: "gradle", HitRate: 0.3, Hits: 3, Total: 10}))

	dir := LedgerDir("p")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("hi"), 0o600))
	// Plain .json without the .childstats. suffix is reserved for other ledgers — must be ignored.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "other.json"), []byte(`{"foo":"bar"}`), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "sub"), 0o755))

	summary, err := NewAggregator("p").Compute()
	require.NoError(t, err)
	assert.Equal(t, 1, summary.ChildCount)
	assert.Equal(t, 0, summary.SkippedCount)
}

func TestSweep_RemovesStaleDirsKeepsFresh(t *testing.T) {
	setHome(t)

	w := NewWriter()
	require.NoError(t, w.Write(Entry{ParentInvocationID: "fresh", ChildInvocationID: "a", BuildTool: "gradle", HitRate: 0.5, Hits: 1, Total: 2}))
	require.NoError(t, w.Write(Entry{ParentInvocationID: "stale", ChildInvocationID: "a", BuildTool: "gradle", HitRate: 0.5, Hits: 1, Total: 2}))

	staleDir := LedgerDir("stale")
	old := time.Now().Add(-48 * time.Hour)
	require.NoError(t, os.Chtimes(staleDir, old, old))

	require.NoError(t, Sweep(24*time.Hour))

	_, err := os.Stat(staleDir)
	assert.True(t, os.IsNotExist(err), "stale dir should be removed")

	_, err = os.Stat(LedgerDir("fresh"))
	assert.NoError(t, err, "fresh dir should be preserved")
}

func TestSweep_MissingRootIsNoOp(t *testing.T) {
	setHome(t)

	require.NoError(t, Sweep(24*time.Hour))
}

func TestSweep_IgnoresNonDirEntries(t *testing.T) {
	setHome(t)

	require.NoError(t, NewWriter().Write(Entry{ParentInvocationID: "p", ChildInvocationID: "a", BuildTool: "gradle", HitRate: 0.5, Hits: 1, Total: 2}))

	root := filepath.Dir(LedgerDir("p"))
	require.NoError(t, os.WriteFile(filepath.Join(root, "stray.txt"), []byte("hi"), 0o600))

	require.NoError(t, Sweep(24*time.Hour))

	_, err := os.Stat(LedgerDir("p"))
	assert.NoError(t, err)
}

func TestAggregator_Cleanup_RemovesDir(t *testing.T) {
	setHome(t)

	require.NoError(t, NewWriter().Write(Entry{ParentInvocationID: "p", ChildInvocationID: "a", BuildTool: "gradle", HitRate: 0.5, Hits: 1, Total: 2}))

	agg := NewAggregator("p")
	require.NoError(t, agg.Cleanup())

	_, err := os.Stat(LedgerDir("p"))
	assert.True(t, os.IsNotExist(err))

	// Cleanup on a missing dir is a no-op, not an error.
	require.NoError(t, agg.Cleanup())
}

func TestAggregator_Compute_CountsFailedEntries(t *testing.T) {
	setHome(t)

	w := NewWriter()
	require.NoError(t, w.Write(Entry{ParentInvocationID: "p", ChildInvocationID: "ok", BuildTool: "gradle", HitRate: 0.5, Hits: 1, Total: 2}))
	require.NoError(t, w.Write(Entry{ParentInvocationID: "p", ChildInvocationID: "fail-1", BuildTool: "xcode", HitRate: 0.3, Hits: 3, Total: 10, Failed: true}))
	// fail-2 reports a failure but actually had cache activity (hits=0/total=4) — still counts.
	require.NoError(t, w.Write(Entry{ParentInvocationID: "p", ChildInvocationID: "fail-2", BuildTool: "ccache", HitRate: 0, Hits: 0, Total: 4, Failed: true}))

	summary, err := NewAggregator("p").Compute()
	require.NoError(t, err)
	assert.Equal(t, 3, summary.ChildCount)
	assert.Equal(t, 2, summary.FailedCount)
	assert.Equal(t, 0, summary.NoActivityCount)
}

func TestAggregator_Compute_LegacyEntriesAreSkippedAsNoActivity(t *testing.T) {
	setHome(t)

	// Legacy entries (pre-Total field) marshal Total=0 even if they reported
	// a hit rate. Without Total we cannot weigh them; safest is to drop them
	// from the aggregate so they don't drag MeanHitRate down. The owning
	// writer is expected to start emitting Total — see ACI-4918 follow-up.
	dir := LedgerDir("p")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	legacy := `{"child_invocation_id":"old","parent_invocation_id":"p","build_tool":"gradle","hit_rate":0.5,"schema_version":1}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "old"+EntryFileSuffix), []byte(legacy), 0o600))

	summary, err := NewAggregator("p").Compute()
	require.NoError(t, err)
	assert.Equal(t, 0, summary.ChildCount)
	assert.Equal(t, 1, summary.NoActivityCount)
	assert.Equal(t, 0, summary.FailedCount)
}

func TestAggregator_Compute_ExcludesNoActivityChildren(t *testing.T) {
	setHome(t)

	w := NewWriter()
	// Active child: 80% hit rate over 10 cacheable calls.
	require.NoError(t, w.Write(Entry{
		ParentInvocationID: "p", ChildInvocationID: "active", BuildTool: "xcode",
		HitRate: 0.8, Hits: 8, Total: 10,
	}))
	// No-activity child: writer attempted to record but ccache had nothing
	// cacheable to do. With the old behavior this would have pulled the mean
	// from 80% down to 40%; it should now be excluded entirely.
	require.NoError(t, w.Write(Entry{
		ParentInvocationID: "p", ChildInvocationID: "idle", BuildTool: "ccache",
		HitRate: 0, Hits: 0, Total: 0,
	}))

	summary, err := NewAggregator("p").Compute()
	require.NoError(t, err)

	assert.Equal(t, 1, summary.ChildCount)
	assert.Equal(t, 1, summary.NoActivityCount)
	assert.InDelta(t, 0.8, summary.MeanHitRate, 1e-6)
	assert.InDelta(t, 0.8, summary.WeightedHitRate, 1e-6)

	// Per-tool aggregates only include the active child.
	assert.Equal(t, 1, summary.ByTool["xcode"].Count)
	_, hasCcache := summary.ByTool["ccache"]
	assert.False(t, hasCcache, "no-activity tool must not appear in per-tool breakdown")
}

func TestAggregator_Compute_AllNoActivity(t *testing.T) {
	setHome(t)

	w := NewWriter()
	require.NoError(t, w.Write(Entry{ParentInvocationID: "p", ChildInvocationID: "a", BuildTool: "gradle", HitRate: 0, Hits: 0, Total: 0}))
	require.NoError(t, w.Write(Entry{ParentInvocationID: "p", ChildInvocationID: "b", BuildTool: "ccache", HitRate: 0, Hits: 0, Total: 0}))

	summary, err := NewAggregator("p").Compute()
	require.NoError(t, err)

	assert.Equal(t, 0, summary.ChildCount)
	assert.Equal(t, 2, summary.NoActivityCount)
	assert.Equal(t, float32(0), summary.MeanHitRate)
	assert.Equal(t, float32(0), summary.WeightedHitRate)
	assert.Empty(t, summary.ByTool)
}

func TestAggregator_Compute_BaselineWithNoActivityIsExcluded(t *testing.T) {
	setHome(t)

	w := NewWriter()
	require.NoError(t, w.Write(Entry{
		ParentInvocationID: "p", ChildInvocationID: "active", BuildTool: "gradle",
		HitRate: 0.6, Hits: 6, Total: 10,
	}))
	// Baseline run that ALSO had no cacheable work — the no-activity rule
	// trumps baseline counting; the mean reflects only the active child.
	require.NoError(t, w.Write(Entry{
		ParentInvocationID: "p", ChildInvocationID: "baseline-idle", BuildTool: "gradle",
		HitRate: 0, Hits: 0, Total: 0,
		BenchmarkPhase: BenchmarkPhaseBaseline,
	}))

	summary, err := NewAggregator("p").Compute()
	require.NoError(t, err)

	assert.Equal(t, 1, summary.ChildCount)
	assert.Equal(t, 0, summary.BaselineCount, "baseline child with no activity must not be counted")
	assert.Equal(t, 1, summary.NoActivityCount)
	assert.InDelta(t, 0.6, summary.MeanHitRate, 1e-6)
}

func writeRawParent(t *testing.T, dirName string, rec ParentRecord) {
	t.Helper()
	path := ParentPath(dirName)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	data, err := json.Marshal(rec)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o644))
}

func TestWriteParent_WritesSnakeCaseRecord(t *testing.T) {
	setHome(t)

	require.NoError(t, WriteParent("parent-1", ParentRecord{PID: 42, StartTimeMS: 1700}))

	data, err := os.ReadFile(ParentPath("parent-1"))
	require.NoError(t, err)
	assert.JSONEq(t, `{"pid":42,"start_time_ms":1700}`, string(data))
}

func TestWriteParent_KeepsExistingEntriesAndStaysOutOfCompute(t *testing.T) {
	setHome(t)

	require.NoError(t, NewWriter().Write(Entry{ChildInvocationID: "child", ParentInvocationID: "parent", BuildTool: "gradle", HitRate: 1, Hits: 1, Total: 1}))
	require.NoError(t, WriteParent("parent", ParentRecord{PID: 42, StartTimeMS: 1700}))

	assert.FileExists(t, LedgerPath("parent", "child"))

	summary, err := NewAggregator("parent").Compute()
	require.NoError(t, err)
	assert.Equal(t, 1, summary.ChildCount)
	assert.Equal(t, 0, summary.SkippedCount)
}

func TestWriteParent_EmptyIDIsNoOp(t *testing.T) {
	home := setHome(t)

	require.NoError(t, WriteParent("", ParentRecord{PID: 42, StartTimeMS: 1700}))

	assert.NoDirExists(t, filepath.Join(home, ".bitrise", "cache", "invocations"))
}

func TestParentIndex_Lookup(t *testing.T) {
	setHome(t)
	root := ledgerRoot()

	writeRawParent(t, "stale", ParentRecord{PID: 42, StartTimeMS: 1000})
	writeRawParent(t, "live", ParentRecord{PID: 42, StartTimeMS: 2000})
	writeRawParent(t, ".hidden", ParentRecord{PID: 43, StartTimeMS: 3000})
	require.NoError(t, NewWriter().Write(Entry{ChildInvocationID: "child", ParentInvocationID: "no-record"}))
	require.NoError(t, os.WriteFile(filepath.Join(root, "parent.json"), []byte(`{"pid":44,"start_time_ms":4000}`), 0o644))

	cases := map[string]struct {
		pid    int
		start  int64
		wantID string
	}{
		"live record":               {42, 2000, "live"},
		"stale record of the pid":   {42, 1000, "stale"},
		"reused pid, unknown start": {42, 1500, ""},
		"dot-prefixed dir":          {43, 3000, ""},
		"file at the root":          {44, 4000, ""},
		"no start time":             {42, 0, ""},
		"no pid":                    {0, 2000, ""},
	}

	index := NewParentIndex()
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			id, ok := index.Lookup(tc.pid, tc.start)

			assert.Equal(t, tc.wantID, id)
			assert.Equal(t, tc.wantID != "", ok)
		})
	}
}

func TestParentIndex_RootAppearsAfterFirstLookup(t *testing.T) {
	setHome(t)
	index := NewParentIndex()

	_, ok := index.Lookup(42, 1700)
	require.False(t, ok)

	require.NoError(t, WriteParent("parent", ParentRecord{PID: 42, StartTimeMS: 1700}))

	id, ok := index.Lookup(42, 1700)
	assert.True(t, ok)
	assert.Equal(t, "parent", id)
}

func TestParentIndex_RescansAfterParentWrittenIntoExistingDir(t *testing.T) {
	setHome(t)
	require.NoError(t, NewWriter().Write(Entry{ChildInvocationID: "child", ParentInvocationID: "parent"}))
	index := NewParentIndex()

	_, ok := index.Lookup(42, 1700)
	require.False(t, ok)

	require.NoError(t, WriteParent("parent", ParentRecord{PID: 42, StartTimeMS: 1700}))

	id, ok := index.Lookup(42, 1700)
	assert.True(t, ok, "WriteParent must invalidate a scan cached before the dir got its record")
	assert.Equal(t, "parent", id)

	entries, err := os.ReadDir(ledgerRoot())
	require.NoError(t, err)
	assert.Len(t, entries, 1, "the mtime bump leaves nothing behind in the root")
}

func TestParentIndex_MissAfterCleanup(t *testing.T) {
	setHome(t)
	require.NoError(t, WriteParent("parent", ParentRecord{PID: 42, StartTimeMS: 1700}))
	index := NewParentIndex()

	_, ok := index.Lookup(42, 1700)
	require.True(t, ok)

	require.NoError(t, NewAggregator("parent").Cleanup())

	_, ok = index.Lookup(42, 1700)
	assert.False(t, ok)
}
