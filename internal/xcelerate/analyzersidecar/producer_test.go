//go:build unit

package analyzersidecar

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
)

const testDay = "2026-11-25"

type recordedRun struct {
	logPath string
	opts    buildanalyzer.RunOptions
}

type fakeRun struct {
	mu    sync.Mutex
	calls []recordedRun
}

func (f *fakeRun) run(_ context.Context, logPath string, opts buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, recordedRun{logPath: logPath, opts: opts})

	return buildanalyzer.Report{Build: buildanalyzer.BuildMeta{Scheme: opts.Scheme, Command: opts.Command}}, nil, nil
}

func (f *fakeRun) recorded() []recordedRun {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]recordedRun(nil), f.calls...)
}

func newTestProducer(t *testing.T, runFn func(context.Context, string, buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error)) (*Producer, paths.Paths) {
	t.Helper()

	p := paths.FromHome(t.TempDir())
	clock := func() time.Time { return time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC) }

	return &Producer{Writer: &Writer{Paths: p, Clock: clock}, runFn: runFn}, p
}

// writeLogs creates <dd>/Logs/Build/<name> for each name, oldest first.
func writeLogs(t *testing.T, dd string, names ...string) []string {
	t.Helper()

	dir := filepath.Join(dd, "Logs", "Build")
	require.NoError(t, os.MkdirAll(dir, 0o755))

	base := time.Now().Add(-time.Hour)
	out := make([]string, 0, len(names))

	for i, name := range names {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))
		mtime := base.Add(time.Duration(i) * time.Minute)
		require.NoError(t, os.Chtimes(path, mtime, mtime))
		out = append(out, path)
	}

	return out
}

// writeBuildData writes a manifest no log names and build.db, stamped with the given mtimes.
func writeBuildData(t *testing.T, dd string, manifestMTime, dbMTime time.Time) {
	t.Helper()

	writePlan(t, dd, "abc", testManifest, manifestMTime)

	db := filepath.Join(dd, "Build", "Intermediates.noindex", "XCBuildData", "build.db")
	require.NoError(t, os.WriteFile(db, []byte("x"), 0o600))
	require.NoError(t, os.Chtimes(db, dbMTime, dbMTime))
}

func writePlan(t *testing.T, dd, hash, manifest string, mtime time.Time) {
	t.Helper()

	dir := filepath.Join(dd, "Build", "Intermediates.noindex", "XCBuildData", hash+".xcbuilddata")
	require.NoError(t, os.MkdirAll(dir, 0o755))

	path := filepath.Join(dir, "manifest.json")
	require.NoError(t, os.WriteFile(path, []byte(manifest), 0o600))
	require.NoError(t, os.Chtimes(path, mtime, mtime))
}

const testManifest = `{"commands":{
	"CompileA":{"tool":"swift-driver-compilation","description":"Compile A.swift","outputs":["A.o"]},
	"Ld":{"tool":"linker","description":"Ld /App","inputs":["A.o"],"outputs":["/App"]}}}`

func modTime(t *testing.T, path string) time.Time {
	t.Helper()

	info, err := os.Stat(path)
	require.NoError(t, err)

	return info.ModTime()
}

func spawnAndWait(t *testing.T, p *Producer, job Job) {
	t.Helper()

	p.Spawn(job)
	require.True(t, p.Wait(context.Background()))
}

func readSidecar(t *testing.T, p paths.Paths, invocationID string) buildanalyzer.Report {
	t.Helper()

	_, rep := DecodeSidecar(t, p.AnalyzerSidecarFile(testDay, invocationID))

	return rep
}

func TestProducer_WritesSidecarForNewestLog(t *testing.T) {
	run := &fakeRun{}
	producer, p := newTestProducer(t, run.run)
	logs := writeLogs(t, t.TempDir(), "older.xcactivitylog", "newest.xcactivitylog")

	spawnAndWait(t, producer, Job{InvocationID: "inv-1", LogPath: logs[1], Scheme: "MyScheme", Command: "build [MyScheme]"})

	calls := run.recorded()
	require.Len(t, calls, 1)
	assert.Equal(t, logs[1], calls[0].logPath)
	assert.Equal(t, "MyScheme", calls[0].opts.Scheme)
	assert.Equal(t, "build [MyScheme]", calls[0].opts.Command)
	assert.Empty(t, calls[0].opts.Partial)
	info, err := os.Stat(logs[1])
	require.NoError(t, err)
	assert.Equal(t, info.ModTime().Add(buildDBSlack), calls[0].opts.BuildDBNotAfter, "build.db is re-checked against the log at read time")

	rep := readSidecar(t, p, "inv-1")
	assert.Equal(t, "MyScheme", rep.Build.Scheme)
	assert.Equal(t, "build [MyScheme]", rep.Build.Command)
}

func TestProducer_SupersededLogIsPartial(t *testing.T) {
	run := &fakeRun{}
	producer, _ := newTestProducer(t, run.run)
	logs := writeLogs(t, t.TempDir(), "build-a.xcactivitylog", "build-b.xcactivitylog")

	spawnAndWait(t, producer, Job{InvocationID: "inv-a", LogPath: logs[0]})

	calls := run.recorded()
	require.Len(t, calls, 1)
	assert.Equal(t, logs[0], calls[0].logPath, "build A keeps its own log")
	assert.Equal(t, buildanalyzer.PartialNewerBuildData, calls[0].opts.Partial, "build B's build.db must not be joined")
}

func TestProducer_NewerBuildDataMakesRunPartial(t *testing.T) {
	tests := []struct {
		name         string
		manifestAge  time.Duration
		dbAge        time.Duration
		want         buildanalyzer.PartialReason
		wantFallback buildanalyzer.PartialReason
	}{
		{name: "both written before the log", manifestAge: -time.Minute, dbAge: -time.Second},
		{name: "build.db within slack", manifestAge: -time.Minute, dbAge: buildDBSlack / 2},
		{name: "build.db past slack", manifestAge: -time.Minute, dbAge: 2 * buildDBSlack, want: buildanalyzer.PartialNewerBuildData},
		{name: "manifest after the log only matters on fallback", manifestAge: time.Millisecond, dbAge: -time.Second, wantFallback: buildanalyzer.PartialNewerBuildData},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			run := &fakeRun{}
			producer, _ := newTestProducer(t, run.run)
			dd := t.TempDir()
			logs := writeLogs(t, dd, "only.xcactivitylog")
			logMTime := modTime(t, logs[0])
			writeBuildData(t, dd, logMTime.Add(tc.manifestAge), logMTime.Add(tc.dbAge))

			spawnAndWait(t, producer, Job{InvocationID: "inv", LogPath: logs[0]})

			calls := run.recorded()
			require.Len(t, calls, 1)
			assert.Equal(t, logs[0], calls[0].logPath)
			assert.Equal(t, tc.want, calls[0].opts.Partial)
			assert.Equal(t, tc.wantFallback, calls[0].opts.FallbackPartial)
		})
	}
}

func TestProducer_PartialSidecarKeepsOnlyItsOwnPlan(t *testing.T) {
	sample, err := os.ReadFile(filepath.Join("..", "..", "xcactivitylog", "testdata", "sample.xcactivitylog"))
	require.NoError(t, err)
	t.Setenv(buildanalyzer.EnvSnapshotRoot, t.TempDir())

	tests := []struct {
		name        string
		ownPlan     bool
		dbAge       time.Duration
		wantPartial buildanalyzer.PartialReason
	}{
		{name: "own plan", ownPlan: true, dbAge: -time.Second},
		{name: "own plan, newer build.db", ownPlan: true, dbAge: time.Minute, wantPartial: buildanalyzer.PartialNewerBuildData},
		{name: "own plan missing", dbAge: -time.Second, wantPartial: buildanalyzer.PartialBuildPlanMissing},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			producer, p := newTestProducer(t, nil)
			dd := t.TempDir()
			logs := writeLogs(t, dd, "build.xcactivitylog")
			require.NoError(t, os.WriteFile(logs[0], sample, 0o600))
			logMTime := time.Now().Add(-time.Hour)
			require.NoError(t, os.Chtimes(logs[0], logMTime, logMTime))
			writeBuildData(t, dd, logMTime.Add(time.Second), logMTime.Add(tc.dbAge))
			if tc.ownPlan {
				writePlan(t, dd, sampleBuildDescription, testManifest, logMTime.Add(-time.Second))
			}

			spawnAndWait(t, producer, Job{InvocationID: "inv", LogPath: logs[0]})

			body, rep := DecodeSidecar(t, p.AnalyzerSidecarFile(testDay, "inv"))
			require.NotEmpty(t, rep.Tasks, "the log's tasks are kept either way")
			assert.Equal(t, tc.wantPartial, rep.Partial)
			assert.Equal(t, tc.ownPlan, len(rep.Dependencies) > 0, "only the log's own plan is joined")

			if tc.wantPartial == "" {
				assert.NotContains(t, string(body), `"partial"`)

				return
			}

			for _, task := range rep.Tasks {
				assert.Empty(t, task.ExecutionReason, task.Key)
			}
		})
	}
}

func TestProducer_LogsOwnManifestIgnoresANewerOne(t *testing.T) {
	sample, err := os.ReadFile(filepath.Join("..", "..", "xcactivitylog", "testdata", "sample.xcactivitylog"))
	require.NoError(t, err)
	t.Setenv(buildanalyzer.EnvSnapshotRoot, t.TempDir())

	producer, p := newTestProducer(t, nil)
	dd := t.TempDir()
	logs := writeLogs(t, dd, "build.xcactivitylog")
	require.NoError(t, os.WriteFile(logs[0], sample, 0o600))
	logMTime := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(logs[0], logMTime, logMTime))
	writeBuildData(t, dd, logMTime.Add(38*time.Millisecond), logMTime.Add(-time.Second))
	writePlan(t, dd, sampleBuildDescription, ownManifest, logMTime.Add(-time.Second))

	spawnAndWait(t, producer, Job{InvocationID: "inv", LogPath: logs[0]})

	rep := readSidecar(t, p, "inv")
	assert.Empty(t, rep.Partial)
	assert.Equal(t, sampleBuildDescription, rep.Build.BuildDescriptionHash)

	var joined []string
	for _, task := range rep.Tasks {
		if task.Planned {
			joined = append(joined, task.Key)
		}
	}
	assert.Equal(t, []string{"Own"}, joined, "the log's own manifest is joined, not the newer one")
}

// sampleBuildDescription is the build description sample.xcactivitylog names.
const sampleBuildDescription = "edd98fcade2eb33aa542593a7cd8b696"

const ownManifest = `{"commands":{"Own":{"tool":"shell","description":"Own task"}}}`

func TestProducer_PicksNewestLogUnderDerivedData(t *testing.T) {
	run := &fakeRun{}
	producer, _ := newTestProducer(t, run.run)
	dd := t.TempDir()
	logs := writeLogs(t, dd, "older.xcactivitylog", "newest.xcactivitylog")

	spawnAndWait(t, producer, Job{InvocationID: "inv-dd", DerivedData: dd})

	calls := run.recorded()
	require.Len(t, calls, 1)
	assert.Equal(t, logs[1], calls[0].logPath)
	assert.Equal(t, dd, calls[0].opts.DerivedDataPath)
}

func TestProducer_NotBeforeSkipsAPreviousBuildsLog(t *testing.T) {
	tests := []struct {
		name     string
		coarse   bool
		offset   time.Duration
		wantRuns int
	}{
		{name: "newest log predates the run", offset: time.Second},
		{name: "newest log sealed just before the run", offset: 300 * time.Millisecond},
		{name: "newest log written during the run", offset: -time.Second, wantRuns: 1},
		{name: "whole-second mtime predates the run", coarse: true, offset: time.Second},
		{name: "whole-second mtime of a log sealed in the run's second", coarse: true, offset: 700 * time.Millisecond, wantRuns: 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			run := &fakeRun{}
			producer, p := newTestProducer(t, run.run)
			dd := t.TempDir()
			logs := writeLogs(t, dd, "previous.xcactivitylog")
			stamp := time.Now().Add(-time.Hour).Truncate(time.Second)
			if !tc.coarse {
				stamp = stamp.Add(500 * time.Millisecond)
			}
			require.NoError(t, os.Chtimes(logs[0], stamp, stamp))
			require.Equal(t, stamp, modTime(t, logs[0]))

			spawnAndWait(t, producer, Job{InvocationID: "inv", DerivedData: dd, NotBefore: stamp.Add(tc.offset)})

			assert.Len(t, run.recorded(), tc.wantRuns)
			if tc.wantRuns == 0 {
				_, err := os.Stat(p.AnalyzerSidecarFile(testDay, "inv"))
				assert.True(t, os.IsNotExist(err), "a previous build's log must not land under this invocation")
			}
		})
	}
}

func TestProducer_SkipsWhenDerivedDataHasNoLog(t *testing.T) {
	run := &fakeRun{}
	producer, _ := newTestProducer(t, run.run)

	spawnAndWait(t, producer, Job{InvocationID: "inv-empty", DerivedData: t.TempDir()})

	assert.Empty(t, run.recorded())
}

func TestProducer_LogOutsideBuildLogsDirRunsWithoutGuard(t *testing.T) {
	run := &fakeRun{}
	producer, _ := newTestProducer(t, run.run)
	logPath := filepath.Join(t.TempDir(), "Logs", "Test", "test.xcactivitylog")

	spawnAndWait(t, producer, Job{InvocationID: "inv-test", LogPath: logPath})

	calls := run.recorded()
	require.Len(t, calls, 1)
	assert.Equal(t, logPath, calls[0].logPath)
}

func TestProducer_RunIsBoundedByJobTimeout(t *testing.T) {
	var (
		remaining   time.Duration
		hasDeadline bool
	)
	producer, _ := newTestProducer(t, func(ctx context.Context, _ string, _ buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error) {
		var deadline time.Time
		deadline, hasDeadline = ctx.Deadline()
		remaining = time.Until(deadline)

		return buildanalyzer.Report{}, nil, nil
	})
	logs := writeLogs(t, t.TempDir(), "only.xcactivitylog")

	spawnAndWait(t, producer, Job{InvocationID: "inv-timeout", LogPath: logs[0], Timeout: 5 * time.Second})

	require.True(t, hasDeadline)
	assert.Greater(t, remaining, time.Duration(0))
	assert.LessOrEqual(t, remaining, 5*time.Second)
}

func TestProducer_WaitCoversEveryInFlightJob(t *testing.T) {
	gate := make(chan struct{})
	var released sync.Once
	release := func() { released.Do(func() { close(gate) }) }
	t.Cleanup(release)

	producer, _ := newTestProducer(t, func(context.Context, string, buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error) {
		<-gate

		return buildanalyzer.Report{}, nil, nil
	})
	dd := t.TempDir()
	logs := writeLogs(t, dd, "only.xcactivitylog")

	producer.Spawn(Job{InvocationID: "inv-1", LogPath: logs[0]})
	producer.Spawn(Job{InvocationID: "inv-2", DerivedData: dd})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	assert.False(t, producer.Wait(ctx), "jobs still running: the wait must end at its deadline")

	release()
	assert.True(t, producer.Wait(context.Background()))
}

func TestProducer_WaitCoversJobInBuildDBGrace(t *testing.T) {
	run := &fakeRun{}
	producer, _ := newTestProducer(t, run.run)
	logs := writeLogs(t, t.TempDir(), "only.xcactivitylog")

	producer.Spawn(Job{InvocationID: "inv-grace", LogPath: logs[0], BuildDBGrace: true})

	ctx, cancel := context.WithTimeout(context.Background(), buildDBGraceDelay/10)
	defer cancel()
	assert.False(t, producer.Wait(ctx), "a job sleeping out its grace is still in flight")

	assert.True(t, producer.Wait(context.Background()))
	assert.Len(t, run.recorded(), 1)
}

func TestProducer_PanicInRunStillReleasesWait(t *testing.T) {
	producer, _ := newTestProducer(t, func(context.Context, string, buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error) {
		panic("boom")
	})
	logs := writeLogs(t, t.TempDir(), "only.xcactivitylog")

	spawnAndWait(t, producer, Job{InvocationID: "inv-panic", LogPath: logs[0]})
}

func TestProducer_NilIsNoOp(t *testing.T) {
	var producer *Producer

	producer.Spawn(Job{InvocationID: "inv"})
	assert.True(t, producer.Wait(context.Background()))
}

func TestProducer_RunsAtMostTwoJobsAtOnce(t *testing.T) {
	var (
		mu            sync.Mutex
		running, peak int
		started       = make(chan struct{}, 3)
		gate          = make(chan struct{})
	)
	producer, _ := newTestProducer(t, func(context.Context, string, buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error) {
		mu.Lock()
		running++
		peak = max(peak, running)
		mu.Unlock()
		started <- struct{}{}
		<-gate
		mu.Lock()
		running--
		mu.Unlock()

		return buildanalyzer.Report{}, nil, nil
	})
	logs := writeLogs(t, t.TempDir(), "only.xcactivitylog")

	for i := range 3 {
		producer.Spawn(Job{InvocationID: fmt.Sprintf("inv-%d", i), LogPath: logs[0]})
	}
	<-started
	<-started
	select {
	case <-started:
		t.Fatal("a third run started while two held the slots")
	case <-time.After(100 * time.Millisecond):
	}

	close(gate)
	assert.True(t, producer.Wait(context.Background()))
	assert.Len(t, started, 1)
	assert.Equal(t, 2, peak)
}

func TestDescribe_HidesDeadlineText(t *testing.T) {
	got := describe(fmt.Errorf("buildanalyzer.Run: %w", context.DeadlineExceeded))

	assert.Equal(t, "buildanalyzer.Run: timed out", got)
}

type recordingLogger struct {
	log.Logger

	mu    sync.Mutex
	infos []string
}

func (r *recordingLogger) Infof(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.infos = append(r.infos, fmt.Sprintf(format, args...))
}

func (r *recordingLogger) Debugf(string, ...any) {}

func TestProducer_BuildDBTimeoutIsLoggedAtInfo(t *testing.T) {
	timeout := fmt.Errorf("classify: %w", context.DeadlineExceeded)
	for _, tc := range []struct {
		name      string
		warnings  []error
		unjoined  []string
		wantInfos int
	}{
		{"build.db stage timed out", []error{timeout}, []string{"build.db"}, 1},
		{"build.db read failed", []error{errors.New("build.db read failed: malformed")}, []string{"build.db"}, 0},
		{"build.db joined", []error{fmt.Errorf("prior snapshot unusable: %w", context.DeadlineExceeded)}, nil, 0},
		{"prior read and classify both timed out", []error{fmt.Errorf("prior snapshot unusable: %w", context.DeadlineExceeded), timeout}, []string{"build.db"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			producer, p := newTestProducer(t, func(context.Context, string, buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error) {
				return buildanalyzer.Report{Unjoined: tc.unjoined}, tc.warnings, nil
			})
			logger := &recordingLogger{}
			producer.Logger = logger
			logs := writeLogs(t, t.TempDir(), "only.xcactivitylog")

			spawnAndWait(t, producer, Job{InvocationID: "inv", LogPath: logs[0]})

			readSidecar(t, p, "inv")
			require.Len(t, logger.infos, tc.wantInfos)
			for _, info := range logger.infos {
				assert.Contains(t, info, "id=inv: build.db classification timed out")
				assert.NotContains(t, info, context.DeadlineExceeded.Error())
			}
		})
	}
}
