//go:build unit

package buildanalyzer

import (
	"bytes"
	"compress/gzip"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/builddb"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/builddb/builddbtest"
)

func TestRunner_AStageGetsItsShareOfTheStages(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()

	stage, stageCancel := newRunner(ctx, RunOptions{}).stage(ctx, buildDBShare)
	defer stageCancel()

	deadline, ok := stage.Deadline()
	require.True(t, ok)
	assert.InDelta(t, (time.Hour * 9 / 10 * 4 / 10).Seconds(), time.Until(deadline).Seconds(), 5)

	unbounded, unboundedCancel := newRunner(t.Context(), RunOptions{}).stage(t.Context(), buildDBShare)
	defer unboundedCancel()

	_, ok = unbounded.Deadline()
	assert.False(t, ok)
}

func TestRunner_NoStageRunsIntoTheReserve(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()
	parent, _ := ctx.Deadline()

	r := newRunner(ctx, RunOptions{})
	assert.WithinDuration(t, parent.Add(-6*time.Minute), r.end, time.Second)

	// A stage starting late, after an earlier one's step that does not stop overran.
	r.end = time.Now().Add(time.Minute)
	stage, stageCancel := r.stage(ctx, inputFilesShare)
	defer stageCancel()

	deadline, ok := stage.Deadline()
	require.True(t, ok)
	assert.Equal(t, r.end, deadline)
}

func TestRunner_AFarDeadlineDoesNotOverflow(t *testing.T) {
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().AddDate(200, 0, 0))
	defer cancel()

	stage, stageCancel := newRunner(ctx, RunOptions{}).stage(ctx, buildDBShare)
	defer stageCancel()

	require.NoError(t, stage.Err())
	deadline, ok := stage.Deadline()
	require.True(t, ok)
	assert.True(t, deadline.After(time.Now().AddDate(50, 0, 0)), deadline)
}

func TestRunner_AStageOutOfItsShareIsPartial(t *testing.T) {
	const hash = "aa9ccd877f32332a658e475ae8d30b1c"

	tests := []struct {
		name  string
		setup func(t *testing.T, r *runner, dd string)
		stage func(ctx context.Context, r *runner, dd string) bool
		want  PartialReason
	}{
		{
			name: "log", want: PartialLogTimeout,
			setup: func(t *testing.T, _ *runner, dd string) {
				t.Helper()
				// Read whole, it would not parse.
				var body bytes.Buffer
				gz := gzip.NewWriter(&body)
				_, err := gz.Write([]byte("not SLF"))
				require.NoError(t, err)
				require.NoError(t, gz.Close())
				require.NoError(t, os.WriteFile(filepath.Join(dd, "build.xcactivitylog"), body.Bytes(), 0o600))
			},
			stage: func(ctx context.Context, r *runner, dd string) bool {
				return r.readLog(ctx, filepath.Join(dd, "build.xcactivitylog"))
			},
		},
		{
			name: "plan", want: PartialBuildPlanTimeout,
			setup: func(t *testing.T, r *runner, dd string) {
				t.Helper()
				manifest := filepath.Join(paths.XcodeBuildDataDir(dd), hash+paths.XcodeBuildDataDirSuffix, paths.XcodeBuildManifestFileName)
				require.NoError(t, os.MkdirAll(filepath.Dir(manifest), 0o755))
				require.NoError(t, os.WriteFile(manifest, []byte(`{"commands":{}}`), 0o600))
				r.report.Build.BuildDescriptionHash = hash
			},
			stage: func(ctx context.Context, r *runner, dd string) bool {
				_, joined := r.joinPlan(ctx, dd, true)

				return joined || r.manifestJoined
			},
		},
		{
			name: "build.db", want: PartialBuildDBTimeout,
			setup: func(t *testing.T, _ *runner, dd string) {
				t.Helper()
				require.NoError(t, os.MkdirAll(paths.XcodeBuildDataDir(dd), 0o755))
				builddbtest.Write(t, filepath.Join(paths.XcodeBuildDataDir(dd), paths.XcodeBuildDBFileName), 2, nil)
			},
			stage: func(ctx context.Context, r *runner, dd string) bool {
				_, paired := r.joinBuildDB(ctx, dd, true)

				return paired || r.buildDBJoined
			},
		},
		{
			name: "input files", want: PartialInputFilesTimeout,
			setup: func(*testing.T, *runner, string) {},
			stage: func(ctx context.Context, r *runner, _ string) bool {
				r.listInputFiles(ctx, builddb.Snapshot{}, buildPlan{manifest: plan("P0:::A")}, r.opts.Roots, true)

				return r.inputFilesJoined
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// The run has time left; the stage's share of it is gone.
			r, dd := &runner{budget: time.Nanosecond, end: time.Now().Add(time.Hour)}, t.TempDir()
			tc.setup(t, r, dd)

			joined := tc.stage(t.Context(), r, dd)

			assert.False(t, joined)
			assert.Equal(t, tc.want, r.report.Partial)
			assert.Len(t, r.warnings, 1)
		})
	}
}

func TestRunner_APriorReadThatRanOutIsNotJoined(t *testing.T) {
	r := &runner{opts: RunOptions{PriorBuildDB: builddbtest.TempDB(t, 1, nil)}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	snap, prior, paired := r.attachPrior(ctx, builddb.Snapshot{Iteration: 2})

	assert.True(t, paired, "build.db stays the build's")
	assert.Equal(t, builddb.Snapshot{Iteration: 2}, snap)
	assert.Equal(t, PriorTimeout, prior.Status)
	assert.Contains(t, prior.Detail, context.Canceled.Error())
	assert.Len(t, r.warnings, 1)
	assert.Empty(t, r.report.Partial, "Classify, next, says whether the stage ran out")
}

func TestRunner_APriorIsJoinedOnlyOnceClassifyDiffedAgainstIt(t *testing.T) {
	row := builddb.RuleResult{Key: "CA", Iteration: 1, ComputedAt: 1, Signature: []byte{1}, Value: []byte{10}}
	current := builddb.Snapshot{Iteration: 2, Rules: map[string]builddb.RuleResult{"CA": row}}
	snap, err := current.WithPrior(builddb.Snapshot{Iteration: 1, Rules: map[string]builddb.RuleResult{"CA": row}})
	require.NoError(t, err)

	ended, cancel := context.WithCancel(t.Context())
	cancel()

	tests := []struct {
		name        string
		ctx         context.Context //nolint:containedctx // the case's
		want        PriorStatus
		wantPartial PartialReason
	}{
		{name: "classified", ctx: t.Context(), want: PriorJoined},
		{name: "out of time", ctx: ended, want: PriorTimeout, wantPartial: PartialBuildDBTimeout},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := &runner{report: Report{Tasks: []Task{{Key: "A", ManifestKey: "A"}}}}

			r.classify(tc.ctx, snap, Prior{Status: PriorJoined})

			assert.Equal(t, tc.want, r.report.Prior.Status)
			assert.Equal(t, tc.wantPartial, r.report.Partial)
			assert.Equal(t, tc.wantPartial == "", r.buildDBJoined)
			if tc.wantPartial != "" {
				assert.Contains(t, r.report.Prior.Detail, context.Canceled.Error())
			}
		})
	}
}

func TestRunner_HashingLeavesTheInputFilesStageHalfItsShare(t *testing.T) {
	r := &runner{}
	assert.Equal(t, defaultHashBudget, r.hashBudget(t.Context()))

	r.opts.HashBudget = 2 * time.Second
	assert.Equal(t, 2*time.Second, r.hashBudget(t.Context()))

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	assert.InDelta(t, (500 * time.Millisecond).Seconds(), r.hashBudget(ctx).Seconds(), 0.05)

	ended, endedCancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer endedCancel()
	assert.Equal(t, time.Nanosecond, r.hashBudget(ended))
}

func TestPairBuildDB_TheBuildMustHaveWrittenIt(t *testing.T) {
	start := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	build := BuildMeta{StartedAt: start, FinishedAt: start.Add(time.Minute)}

	tests := []struct {
		name    string
		written time.Time
		wal     time.Time
		noTimes bool
		want    PartialReason
	}{
		{name: "at the build's end", written: build.FinishedAt},
		{name: "within the slack after it", written: build.FinishedAt.Add(pairingSlack)},
		{name: "past the slack after it", written: build.FinishedAt.Add(pairingSlack + time.Millisecond), want: PartialNewerBuildData},
		{name: "within the slack before its start", written: start.Add(-pairingSlack)},
		{name: "before its start past the slack", written: start.Add(-pairingSlack - time.Millisecond), want: PartialBuildDBUnpaired},
		{name: "a log with no build times", written: start, noTimes: true, want: PartialBuildDBUnpaired},
		{name: "only its -wal written during the build", written: start.Add(-time.Hour), wal: start.Add(time.Second), want: PartialBuildDBUnpaired},
		{name: "its -wal written after the build", written: build.FinishedAt, wal: build.FinishedAt.Add(pairingSlack + time.Millisecond), want: PartialNewerBuildData},
		{name: "its -wal written during the build", written: start.Add(time.Second), wal: build.FinishedAt},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := build
			if tc.noTimes {
				b = BuildMeta{}
			}

			reason, err := pairBuildDB(tc.written, tc.wal, b)
			assert.Equal(t, tc.want, reason)
			assert.Equal(t, tc.want != "", err != nil, "a warning says why")
		})
	}
}

func TestLocatePlan_TheNewestStandsInOnlyWhenTheBuildUsedIt(t *testing.T) {
	const hash = "ffffffffffffffffffffffffffffffff"
	start := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	build := BuildMeta{StartedAt: start, FinishedAt: start.Add(time.Minute)}

	tests := []struct {
		name    string
		used    time.Time
		named   bool
		noTimes bool
		want    PartialReason
	}{
		{name: "during the build", used: start.Add(time.Second)},
		{name: "within the slack after its end", used: build.FinishedAt.Add(pairingSlack)},
		{name: "past the slack after its end", used: build.FinishedAt.Add(pairingSlack + time.Millisecond), want: PartialNewerBuildData},
		{name: "within the slack before its start", used: start.Add(-pairingSlack)},
		{name: "past the slack before its start", used: start.Add(-pairingSlack - time.Millisecond), want: PartialBuildPlanMissing},
		{name: "a log with no build times", used: start, noTimes: true, want: PartialBuildPlanMissing},
		{name: "the log's own, though a later build used it", used: build.FinishedAt.Add(time.Hour), named: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dd := t.TempDir()
			manifest := filepath.Join(paths.XcodeBuildDataDir(dd), hash+paths.XcodeBuildDataDirSuffix, paths.XcodeBuildManifestFileName)
			require.NoError(t, os.MkdirAll(filepath.Dir(manifest), 0o755))
			require.NoError(t, os.WriteFile(manifest, []byte(`{}`), 0o600))
			require.NoError(t, os.Chtimes(filepath.Dir(manifest), tc.used, tc.used))
			b := build
			if tc.noTimes {
				b = BuildMeta{}
			}
			if tc.named {
				b.BuildDescriptionHash = hash
			}

			path, reason, err := locatePlan(dd, b)

			assert.Equal(t, tc.want, reason)
			if tc.want == "" {
				require.NoError(t, err)
				assert.Equal(t, manifest, path)
			} else {
				require.Error(t, err, "a warning says why")
				assert.Empty(t, path)
			}
		})
	}
}

func TestLocatePlan_ANamedPlanThatFailsToStatIsUnreadable(t *testing.T) {
	const hash = "ffffffffffffffffffffffffffffffff"
	dd := t.TempDir()
	require.NoError(t, os.MkdirAll(paths.XcodeBuildDataDir(dd), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(paths.XcodeBuildDataDir(dd), hash+paths.XcodeBuildDataDirSuffix), nil, 0o600))

	path, reason, err := locatePlan(dd, BuildMeta{BuildDescriptionHash: hash})
	assert.Equal(t, PartialBuildPlanUnreadable, reason)
	require.Error(t, err, "a warning says why")
	assert.Empty(t, path)

	path, reason, err = locatePlan(t.TempDir(), BuildMeta{BuildDescriptionHash: hash})
	assert.Equal(t, PartialBuildPlanMissing, reason)
	require.Error(t, err, "a warning says why")
	assert.Empty(t, path)
}

func TestPairPlan_AStatFailureSaysWhetherThePlanIsGone(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	build := BuildMeta{StartedAt: time.Now(), FinishedAt: time.Now()}

	reason, err := pairPlan(filepath.Join(t.TempDir(), "gone"), build)
	assert.Equal(t, PartialBuildPlanMissing, reason)
	require.ErrorIs(t, err, fs.ErrNotExist, "a warning says why")

	reason, err = pairPlan(filepath.Join(file, "dir"), build)
	assert.Equal(t, PartialBuildPlanUnreadable, reason)
	require.Error(t, err, "a warning says why")
}

func TestBuildDBWrittenAt_DatesANonEmptyWALApart(t *testing.T) {
	db := filepath.Join(t.TempDir(), "build.db")
	at := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	require.NoError(t, os.WriteFile(db, []byte("db"), 0o600))
	require.NoError(t, os.Chtimes(db, at, at))

	written, wal, err := buildDBWrittenAt(db)
	require.NoError(t, err)
	assert.Equal(t, at, written.UTC())
	assert.True(t, wal.IsZero(), "no -wal")

	require.NoError(t, os.WriteFile(db+"-wal", nil, 0o600))
	require.NoError(t, os.Chtimes(db+"-wal", at.Add(time.Hour), at.Add(time.Hour)))
	written, wal, err = buildDBWrittenAt(db)
	require.NoError(t, err)
	assert.Equal(t, at, written.UTC())
	assert.True(t, wal.IsZero(), "an empty -wal holds no write")

	require.NoError(t, os.WriteFile(db+"-wal", []byte("frames"), 0o600))
	require.NoError(t, os.Chtimes(db+"-wal", at.Add(time.Hour), at.Add(time.Hour)))
	written, wal, err = buildDBWrittenAt(db)
	require.NoError(t, err)
	assert.Equal(t, at, written.UTC(), "the -wal does not date build.db itself")
	assert.Equal(t, at.Add(time.Hour), wal.UTC())
}

func TestUnchangedSince_OnlyTheSameRowsAtTheSameIteration(t *testing.T) {
	rules := func(value byte) map[string]builddb.RuleResult {
		return map[string]builddb.RuleResult{
			"CA": {Key: "CA", Iteration: 1, ComputedAt: 1, Signature: []byte{1}, Value: []byte{value}},
			"CB": {Key: "CB", Iteration: 1, ComputedAt: 1, Signature: []byte{2}, Value: []byte{10}},
		}
	}
	current := builddb.Snapshot{Iteration: 2, Rules: rules(10)}

	assert.True(t, unchangedSince(builddb.Snapshot{Iteration: 2, Rules: rules(10)}, current))
	assert.False(t, unchangedSince(builddb.Snapshot{Iteration: 1, Rules: rules(10)}, current), "a build that reran nothing")
	assert.False(t, unchangedSince(builddb.Snapshot{Iteration: 2, Rules: rules(11)}, current), "a sibling at the same iteration")

	fewer := rules(10)
	delete(fewer, "CB")
	assert.False(t, unchangedSince(builddb.Snapshot{Iteration: 2, Rules: fewer}, current))
}
