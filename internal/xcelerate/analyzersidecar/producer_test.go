//go:build unit

package analyzersidecar

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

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

func spawnAndWait(t *testing.T, p *Producer, job Job) {
	t.Helper()

	p.Spawn(job)
	require.True(t, p.Wait(context.Background()))
}

func readSidecar(t *testing.T, p paths.Paths, invocationID string) buildanalyzer.Report {
	t.Helper()

	body, err := os.ReadFile(p.AnalyzerSidecarFile(testDay, invocationID)) //nolint:gosec // test file
	require.NoError(t, err)

	var rep buildanalyzer.Report
	require.NoError(t, json.Unmarshal(body, &rep))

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

	rep := readSidecar(t, p, "inv-1")
	assert.Equal(t, "MyScheme", rep.Build.Scheme)
	assert.Equal(t, "build [MyScheme]", rep.Build.Command)
}

func TestProducer_SkipsLogSupersededInItsDerivedData(t *testing.T) {
	run := &fakeRun{}
	producer, p := newTestProducer(t, run.run)
	logs := writeLogs(t, t.TempDir(), "build-a.xcactivitylog", "build-b.xcactivitylog")

	spawnAndWait(t, producer, Job{InvocationID: "inv-a", LogPath: logs[0]})

	assert.Empty(t, run.recorded(), "build A must not be joined against build B's manifest and build.db")
	_, err := os.Stat(p.AnalyzerSidecarFile(testDay, "inv-a"))
	assert.True(t, os.IsNotExist(err))
}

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

func TestProducer_WaitCoversJobInWALGrace(t *testing.T) {
	run := &fakeRun{}
	producer, _ := newTestProducer(t, run.run)
	logs := writeLogs(t, t.TempDir(), "only.xcactivitylog")

	producer.Spawn(Job{InvocationID: "inv-grace", LogPath: logs[0], WALGrace: true})

	ctx, cancel := context.WithTimeout(context.Background(), walGraceDelay/10)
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
