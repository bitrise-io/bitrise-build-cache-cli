//go:build unit

package buildanalyzer

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPickSnapshotForLog_PicksEarliestAfterCutoff seeds three snapshots
// straddling the cutoff and verifies the picker returns the earliest post-log
// snapshot as current (the one captured soonest after the build finished)
// with the newest pre-log snapshot as prior.
func TestPickSnapshotForLog_PicksEarliestAfterCutoff(t *testing.T) {
	storeRoot := t.TempDir()
	hex := "d3b07384d113edec49eaa6238ad5ff00"
	dir := filepath.Join(storeRoot, hex)
	require.NoError(t, os.MkdirAll(dir, 0o755))

	// Snapshot timestamps: 100, 200, 300 unix seconds.
	for i, ts := range []int64{100, 200, 300} {
		fname := fmt.Sprintf("%010d-%d.db", i+1, ts)
		require.NoError(t, os.WriteFile(filepath.Join(dir, fname), []byte("x"), 0o600))
	}

	// Cutoff at 150 → post-log=[200,300] (earliest = 200 = iter 2);
	// pre-log=[100] → prior iter 1.
	current, prior, ok := PickSnapshotForLog(storeRoot, hex, time.Unix(150, 0))
	require.True(t, ok)
	assert.Equal(t, int64(2), current.Iteration)
	assert.Equal(t, int64(200), current.Timestamp.Unix())
	assert.Equal(t, int64(1), prior.Iteration)
	assert.Equal(t, int64(100), prior.Timestamp.Unix())
}

// TestPickSnapshotForLog_NoneAfterCutoff_LiveIsCurrent: no capture after the
// build, so the live build.db is current and the newest earlier capture prior.
func TestPickSnapshotForLog_NoneAfterCutoff_LiveIsCurrent(t *testing.T) {
	storeRoot := t.TempDir()
	hex := "abc"
	dir := filepath.Join(storeRoot, hex)
	require.NoError(t, os.MkdirAll(dir, 0o755))

	for i, ts := range []int64{50, 100} {
		fname := fmt.Sprintf("%010d-%d.db", i+1, ts)
		require.NoError(t, os.WriteFile(filepath.Join(dir, fname), []byte("x"), 0o600))
	}

	current, prior, ok := PickSnapshotForLog(storeRoot, hex, time.Unix(500, 0))
	require.True(t, ok)
	assert.Empty(t, current.Path)
	assert.Equal(t, int64(2), prior.Iteration)
}

// TestPickSnapshotForLog_IterationResetKeepsTimestampOrder: Clean Build Folder
// restarts info.iteration, so the newest capture has the lowest iteration.
func TestPickSnapshotForLog_IterationResetKeepsTimestampOrder(t *testing.T) {
	storeRoot := t.TempDir()
	hex := "reset"
	dir := filepath.Join(storeRoot, hex)
	require.NoError(t, os.MkdirAll(dir, 0o755))

	for _, name := range []string{"0000000040-100.db", "0000000001-200.db", "0000000002-300.db"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600))
	}

	current, prior, ok := PickSnapshotForLog(storeRoot, hex, time.Unix(250, 0))
	require.True(t, ok)
	assert.Equal(t, int64(300), current.Timestamp.Unix())
	assert.Equal(t, int64(200), prior.Timestamp.Unix())
}

// TestPickSnapshotForLog_SinglePostLog_NoPrior verifies that when the only
// snapshot is post-log and nothing precedes the cutoff, prior stays empty
// but ok=true.
func TestPickSnapshotForLog_SinglePostLog_NoPrior(t *testing.T) {
	storeRoot := t.TempDir()
	hex := "abc"
	dir := filepath.Join(storeRoot, hex)
	require.NoError(t, os.MkdirAll(dir, 0o755))

	require.NoError(t, os.WriteFile(filepath.Join(dir, "0000000001-500.db"), []byte("x"), 0o600))

	current, prior, ok := PickSnapshotForLog(storeRoot, hex, time.Unix(100, 0))
	require.True(t, ok)
	assert.Equal(t, int64(1), current.Iteration)
	assert.Empty(t, prior.Path)
}

func TestPickSnapshotForLog_SameSecondSnapshotIsPostLog(t *testing.T) {
	storeRoot := t.TempDir()
	hex := "same-second"
	dir := filepath.Join(storeRoot, hex)
	require.NoError(t, os.MkdirAll(dir, 0o755))

	// Prior build's capture at 100, this build's at 200 (taken at 200.9, name
	// truncated), next build's at 300.
	for i, ts := range []int64{100, 200, 300} {
		fname := fmt.Sprintf("%010d-%d.db", i+1, ts)
		require.NoError(t, os.WriteFile(filepath.Join(dir, fname), []byte("x"), 0o600))
	}

	current, prior, ok := PickSnapshotForLog(storeRoot, hex, time.Unix(200, 700_000_000))
	require.True(t, ok)
	assert.Equal(t, int64(2), current.Iteration, "the same-second capture reflects this build")
	assert.Equal(t, int64(1), prior.Iteration)
}

// TestPickSnapshotForLog_EmptyStoreReturnsFalse covers the fresh-root case.
func TestPickSnapshotForLog_EmptyStoreReturnsFalse(t *testing.T) {
	_, _, ok := PickSnapshotForLog(t.TempDir(), "any-hex", time.Now())
	assert.False(t, ok)
}

// TestPickClassifySources_NoPostLogSnapshotUsesLiveDB: a snapshot older than
// the log is this build's baseline, never its end state.
func TestPickClassifySources_NoPostLogSnapshotUsesLiveDB(t *testing.T) {
	dd := t.TempDir()
	hash := "aabbccdd"
	planDir := filepath.Join(dd, "Build", "Intermediates.noindex", "XCBuildData", hash+".xcbuilddata")
	require.NoError(t, os.MkdirAll(planDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(planDir, "manifest.json"), []byte(`{"commands":{}}`), 0o644))

	storeRoot := t.TempDir()
	older := filepath.Join(storeRoot, hash, "0000000001-100.db")
	require.NoError(t, os.MkdirAll(filepath.Dir(older), 0o755))
	require.NoError(t, os.WriteFile(older, []byte("x"), 0o600))

	report := &Report{Build: BuildMeta{FinishedAt: time.Unix(500, 0)}}
	current, prior := pickClassifySources(report, "/dd/build.db", RunOptions{SnapshotStoreRoot: storeRoot}, dd)

	assert.Equal(t, "/dd/build.db", current)
	assert.Equal(t, older, prior)
}

// TestPickClassifySources_UsesTheLogsOwnBuildDescription: a newer plan for
// another configuration must not lend its snapshot history.
func TestPickClassifySources_UsesTheLogsOwnBuildDescription(t *testing.T) {
	dd := t.TempDir()
	for i, hash := range []string{"debughash", "releasehash"} {
		planDir := filepath.Join(dd, "Build", "Intermediates.noindex", "XCBuildData", hash+".xcbuilddata")
		require.NoError(t, os.MkdirAll(planDir, 0o755))
		manifest := filepath.Join(planDir, "manifest.json")
		require.NoError(t, os.WriteFile(manifest, []byte(`{"commands":{}}`), 0o644))
		mtime := time.Unix(int64(1000+i), 0)
		require.NoError(t, os.Chtimes(manifest, mtime, mtime))
		require.NoError(t, os.Chtimes(planDir, mtime, mtime))
	}

	storeRoot := t.TempDir()
	own := filepath.Join(storeRoot, "debughash", "0000000002-600.db")
	require.NoError(t, os.MkdirAll(filepath.Dir(own), 0o755))
	require.NoError(t, os.WriteFile(own, []byte("x"), 0o600))

	report := &Report{Build: BuildMeta{FinishedAt: time.Unix(500, 0), BuildDescriptionHash: "debughash"}}
	current, _ := pickClassifySources(report, "/dd/build.db", RunOptions{SnapshotStoreRoot: storeRoot}, dd)

	assert.Equal(t, own, current)
}

func TestReadSnapshotPair_KeepsPriorOnlyWhenItIsThePreviousBuildsState(t *testing.T) {
	current := prepareTempDB(t, []insertRow{
		{keyID: 1, key: "CA", builtAt: 10},
		{keyID: 2, key: "CB", builtAt: 7},
		{keyID: 3, key: "CC", builtAt: 3},
	}, 10)

	tests := []struct {
		name           string
		priorIteration int64
		wantPrior      bool
	}{
		{name: "previous build", priorIteration: 9, wantPrior: true},
		{name: "older than the last rule built in between", priorIteration: 7, wantPrior: true},
		{name: "a build ran in between", priorIteration: 5},
		{name: "taken before Clean Build Folder", priorIteration: 50},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			prior := prepareTempDB(t, []insertRow{{keyID: 1, key: "CZ", builtAt: tc.priorIteration}}, tc.priorIteration)

			snap, err := ReadSnapshotPair(t.Context(), current, prior)

			assert.Equal(t, int64(10), snap.Iteration)
			if !tc.wantPrior {
				require.Error(t, err)
				assert.Nil(t, snap.PriorRules)

				report := Report{Tasks: []Task{{Key: "A", ManifestKey: "A", Ran: true}}}
				require.NoError(t, Classify(t.Context(), &report, snap))
				assert.Equal(t, ReasonRanThisBuild, report.Tasks[0].ExecutionReason)
				assert.False(t, report.Tasks[0].SignatureChanged)

				return
			}

			require.NoError(t, err)
			assert.Contains(t, snap.PriorRules, "CZ")
		})
	}
}
