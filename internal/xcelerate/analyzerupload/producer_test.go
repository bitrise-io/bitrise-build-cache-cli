//go:build unit

package analyzerupload

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcactivitylog/slf/slftest"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/analytics"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/prefixmap"
)

func TestProducer_UploadsTheJobsReport(t *testing.T) {
	putter, sent := capturingPutter(nil)
	p, logger := newTestProducer(t, putter, Budgets{}, reportRun(testReport()))

	spawnAndWait(t, p, Job{InvocationID: "inv-1", LogPath: existingLog(t)})

	calls := putter.PutInvocationDetailsCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, "inv-1", calls[0].InvocationID)
	want, err := json.Marshal(testReport())
	require.NoError(t, err)
	assert.JSONEq(t, string(want), sent()[0])
	assert.Equal(t, []string{"Invocation details uploaded id=inv-1"}, logger.lines("INFO"))
	assert.Empty(t, logger.lines("WARN"))
}

func TestProducer_PassesTheJobToRun(t *testing.T) {
	run := &fakeRun{}
	p, _ := newTestProducer(t, okPutter(), Budgets{}, run.run)
	roots := prefixmap.Roots{Home: "/Users/someone", ProjectDir: "/src/App", DerivedDataPath: "/dd", ProjectTempDir: "/tmp/p"}
	logPath := existingLog(t)

	spawnAndWait(t, p, Job{InvocationID: "inv-1", LogPath: logPath, Roots: roots, Scheme: "App", Command: "build [App / Debug]"})

	calls := run.recorded()
	require.Len(t, calls, 1)
	assert.Equal(t, logPath, calls[0].logPath)
	opts := calls[0].opts
	require.NotNil(t, opts.MaskText)
	opts.MaskText = nil
	assert.Equal(t, buildanalyzer.RunOptions{Roots: roots, Scheme: "App", Command: "build [App / Debug]"}, opts)
}

func TestProducer_MasksAFailedTasksTextBeforeRunCutsIt(t *testing.T) {
	const (
		passphrase = "vault-alpha-0001 vault-bravo-0002 vault-charlie-0003"
		base       = 812533954.0
	)
	logPath := slftest.WriteLog(t, "build.xcactivitylog", slftest.BuildLog(t, "Build App", base, base+10, []slftest.Section{{
		Title:     "Run script",
		Signature: "PhaseScriptExecution Run /dd/Script.sh (in target 'App' from project 'App')",
		Started:   base + 1,
		Stopped:   base + 2,
		Ints:      []int64{1, 0, 0, 0},
		Text:      strings.Repeat("a", 5000) + " " + passphrase + " " + strings.Repeat("b", 4096-len(passphrase)/2),
	}}))
	putter, sent := capturingPutter(nil)
	p, _ := newTestProducer(t, putter, Budgets{}, buildanalyzer.Run)
	p.envs = map[string]string{EnvSecretKeyList: "PASSPHRASE", "PASSPHRASE": passphrase}

	spawnAndWait(t, p, Job{InvocationID: "inv-1", LogPath: logPath, Roots: prefixmap.Roots{Home: "/Users/u"}})

	require.Len(t, sent(), 1)
	var got buildanalyzer.Report
	require.NoError(t, json.Unmarshal([]byte(sent()[0]), &got))
	require.True(t, got.Tasks[0].OutputTruncated)
	assert.True(t, strings.HasPrefix(got.Tasks[0].Output, "[REDACTED] b"), got.Tasks[0].Output)
	assert.NotContains(t, got.Tasks[0].Output, "vault-charlie-0003")
}

func TestProducer_UploadsARedactedCopy(t *testing.T) {
	const home = "/Users/someone"
	rep := buildanalyzer.Report{Tasks: []buildanalyzer.Task{{Key: "t", Args: []string{home + "/x", "file://" + home + "/y", "--sig=declared-secret"}}}}
	putter, sent := capturingPutter(nil)
	envs := map[string]string{EnvSecretKeyList: "SIGNING", "SIGNING": "declared-secret"}
	p, _ := newTestProducer(t, putter, Budgets{}, reportRun(rep))
	p.envs = envs

	spawnAndWait(t, p, Job{InvocationID: "inv-1", LogPath: existingLog(t), Roots: prefixmap.Roots{Home: home}})

	require.Len(t, sent(), 1)
	var got buildanalyzer.Report
	require.NoError(t, json.Unmarshal([]byte(sent()[0]), &got))
	assert.Equal(t, []string{"/^home/x", "file:///^home/y", "--sig=[REDACTED]"}, got.Tasks[0].Args)
	assert.Equal(t, []string{home + "/x", "file://" + home + "/y", "--sig=declared-secret"}, rep.Tasks[0].Args, "Run's own report is left as it is")
}

func TestProducer_ScrubsTheProcessHomeWhenTheJobNamesNone(t *testing.T) {
	const home = "/Users/some one"
	t.Setenv("HOME", home)
	rep := buildanalyzer.Report{Build: buildanalyzer.BuildMeta{Scheme: home + "/App"}, Tasks: []buildanalyzer.Task{{Key: "t", Args: []string{"file:///Users/some%20one/y"}}}}
	putter, sent := capturingPutter(nil)
	p, _ := newTestProducer(t, putter, Budgets{}, reportRun(rep))

	spawnAndWait(t, p, Job{InvocationID: "inv-1", LogPath: existingLog(t)})

	require.Len(t, sent(), 1)
	var got buildanalyzer.Report
	require.NoError(t, json.Unmarshal([]byte(sent()[0]), &got))
	assert.Equal(t, "/^home/App", got.Build.Scheme)
	assert.Equal(t, []string{"file:///^home/y"}, got.Tasks[0].Args)
}

func TestProducer_UploadsAPartialReportAsIs(t *testing.T) {
	putter, sent := capturingPutter(nil)
	p, logger := newTestProducer(t, putter, Budgets{}, reportRun(buildanalyzer.Report{Partial: buildanalyzer.PartialNewerBuildData, Unjoined: []string{"build.db"}}))

	spawnAndWait(t, p, Job{InvocationID: "inv-1", LogPath: existingLog(t)})

	require.Len(t, sent(), 1)
	assert.Contains(t, sent()[0], `"partial":"newer-build-data"`)
	assert.True(t, logger.debugHas("(partial: newer-build-data)"))
	assert.Equal(t, []string{"Invocation details uploaded id=inv-1"}, logger.lines("INFO"))
}

func TestProducer_UploadsALogReadFlat(t *testing.T) {
	putter, sent := capturingPutter(nil)
	p, _ := newTestProducer(t, putter, Budgets{}, reportRun(buildanalyzer.Report{
		Partial:  buildanalyzer.PartialLogLayoutUnsupported,
		Unjoined: []string{"diagnostics"},
		Tasks:    []buildanalyzer.Task{{Key: "Ld /App", Ran: true}},
	}))

	spawnAndWait(t, p, Job{InvocationID: "inv-1", LogPath: existingLog(t)})

	require.Len(t, sent(), 1)
	assert.Contains(t, sent()[0], `"partial":"log-layout-unsupported"`)
	assert.Contains(t, sent()[0], `"unjoined":["diagnostics"]`)
}

func TestProducer_SkipsAJobWithoutInvocationID(t *testing.T) {
	run := &fakeRun{}
	putter := okPutter()
	p, logger := newTestProducer(t, putter, Budgets{}, run.run)

	spawnAndWait(t, p, Job{LogPath: existingLog(t)})

	assert.Empty(t, run.recorded())
	assert.Empty(t, putter.PutInvocationDetailsCalls())
	assert.True(t, logger.debugHas("no invocation ID"))
}

func TestProducer_RunFailureIsASkip(t *testing.T) {
	putter := okPutter()
	p, logger := newTestProducer(t, putter, Budgets{}, func(context.Context, string, buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error) {
		return buildanalyzer.Report{}, []error{errors.New("read build.db: in flux")}, fmt.Errorf("buildanalyzer.Run: %w", context.DeadlineExceeded)
	})

	spawnAndWait(t, p, Job{InvocationID: "inv-1", LogPath: existingLog(t)})

	assert.Empty(t, putter.PutInvocationDetailsCalls())
	assert.True(t, logger.debugHas("skipped id=inv-1: analysis failed: buildanalyzer.Run: timed out"))
	assert.True(t, logger.debugHas("analysis warning id=inv-1: read build.db: in flux"))
	assert.Equal(t, []string{"Invocation details skipped id=inv-1: analysis failed"}, logger.lines("INFO"))
	assert.Empty(t, logger.lines("WARN"))
}

func TestProducer_WaitCoversRunningAndSlotWaitingJobs(t *testing.T) {
	gate, release := newGate(t)
	p, _ := newTestProducer(t, okPutter(), Budgets{}, gatedRun(gate, nil))

	for i := range 3 {
		p.Spawn(Job{InvocationID: fmt.Sprintf("inv-%d", i), LogPath: existingLog(t)})
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	assert.False(t, p.Wait(ctx), "jobs still running: the wait must end at its deadline")

	release()
	waitIdle(t, p)
}

func TestProducer_WaitCoversAJobSpawnedWhileAnotherRuns(t *testing.T) {
	gate, release := newGate(t)
	putter := okPutter()
	p, _ := newTestProducer(t, putter, Budgets{}, gatedRun(gate, nil))
	p.Spawn(Job{InvocationID: "inv-1", LogPath: existingLog(t)})

	waited := make(chan bool)
	go func() { waited <- p.Wait(context.Background()) }()
	p.Spawn(Job{InvocationID: "inv-2", LogPath: existingLog(t)})
	release()

	assert.True(t, await(t, waited))
	assert.Len(t, putter.PutInvocationDetailsCalls(), 2)
}

func TestProducer_SpawnNeverBlocks(t *testing.T) {
	gate, release := newGate(t)
	started := make(chan string, 3)
	p, _ := newTestProducer(t, okPutter(), Budgets{}, gatedRun(gate, started))
	p.Spawn(Job{InvocationID: "inv-1", LogPath: existingLog(t), Scheme: "inv-1"})
	p.Spawn(Job{InvocationID: "inv-2", LogPath: existingLog(t), Scheme: "inv-2"})
	await(t, started)
	await(t, started)

	job := Job{InvocationID: "inv-3", LogPath: existingLog(t), Scheme: "inv-3"}
	spawned := make(chan struct{})
	go func() {
		p.Spawn(job)
		close(spawned)
	}()
	await(t, spawned)

	release()
	waitIdle(t, p)
}

func TestProducer_NilIsNoOp(t *testing.T) {
	var p *Producer

	p.Spawn(Job{InvocationID: "inv-1", LogPath: existingLog(t)})
	p.StopBy(time.Now())
	assert.True(t, p.Wait(context.Background()))
}

func TestProducer_RunsAtMostTwoJobsAtOnce(t *testing.T) {
	gate, release := newGate(t)
	var (
		mu            sync.Mutex
		running, peak int
	)
	started := make(chan string, 3)
	p, _ := newTestProducer(t, okPutter(), Budgets{}, func(ctx context.Context, logPath string, opts buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error) {
		mu.Lock()
		running++
		peak = max(peak, running)
		mu.Unlock()
		defer func() {
			mu.Lock()
			running--
			mu.Unlock()
		}()

		return gatedRun(gate, started)(ctx, logPath, opts)
	})

	for i := range 3 {
		id := fmt.Sprintf("inv-%d", i)
		p.Spawn(Job{InvocationID: id, LogPath: existingLog(t), Scheme: id})
	}
	await(t, started)
	await(t, started)
	select {
	case id := <-started:
		t.Fatalf("%s started while two jobs held the slots", id)
	case <-time.After(100 * time.Millisecond):
	}

	release()
	waitIdle(t, p)
	assert.Len(t, started, 1, "the third job runs once a slot frees")
	assert.Equal(t, 2, peak)
}

func TestProducer_SlotHeldThroughUpload(t *testing.T) {
	gate, release := newGate(t)
	putter := &detailsPutterMock{PutInvocationDetailsFunc: func(context.Context, string, any) error {
		<-gate

		return nil
	}}
	run := &fakeRun{}
	p, _ := newTestProducer(t, putter, Budgets{}, run.run)

	for i := range 3 {
		p.Spawn(Job{InvocationID: fmt.Sprintf("inv-%d", i), LogPath: existingLog(t)})
	}
	require.Eventually(t, func() bool { return len(putter.PutInvocationDetailsCalls()) == 2 }, 2*time.Second, time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	assert.Len(t, run.recorded(), 2, "a third analysis must not start while two uploads hold the slots")

	release()
	waitIdle(t, p)
	assert.Len(t, run.recorded(), 3)
}

func TestProducer_WaitingJobGivesUpAtItsAnalysisDeadline(t *testing.T) {
	run := &fakeRun{}
	putter := okPutter()
	p, logger := newTestProducer(t, putter, Budgets{Analysis: 50 * time.Millisecond}, run.run)
	p.slots <- struct{}{}
	p.slots <- struct{}{}

	p.Spawn(Job{InvocationID: "inv-3", LogPath: existingLog(t)})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.True(t, p.Wait(ctx), "the job outlived its analysis deadline waiting for a slot")
	<-p.slots
	<-p.slots

	assert.Empty(t, run.recorded())
	assert.Empty(t, putter.PutInvocationDetailsCalls())
	assert.Equal(t, []string{"Invocation details skipped id=inv-3: no free analysis slot"}, logger.lines("INFO"))
	assert.True(t, logger.debugHas("skipped id=inv-3: no free analysis slot within 50ms"))
}

func TestProducer_ASpentAnalysisBudgetDropsTheJobEvenWithAFreeSlot(t *testing.T) {
	run := &fakeRun{}
	p, logger := newTestProducer(t, okPutter(), Budgets{Analysis: time.Nanosecond}, run.run)

	for i := range 20 {
		spawnAndWait(t, p, Job{InvocationID: fmt.Sprintf("inv-%d", i), LogPath: existingLog(t)})
	}

	assert.Empty(t, run.recorded())
	assert.True(t, logger.debugHas("skipped id=inv-0: no free analysis slot"))
}

func TestProducer_AnalysisDeadlineCountsFromSpawn(t *testing.T) {
	for name, tc := range map[string]struct {
		budgets  Budgets
		slotWait bool
		want     time.Duration
	}{
		"default":         {want: 60 * time.Second},
		"set":             {budgets: Budgets{Analysis: 5 * time.Second}, want: 5 * time.Second},
		"after slot wait": {budgets: Budgets{Analysis: 5 * time.Second}, slotWait: true, want: 5 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			gate, release := newGate(t)
			started := make(chan string, 3)
			deadlines := make(chan time.Time, 1)
			p, _ := newTestProducer(t, okPutter(), tc.budgets, func(ctx context.Context, logPath string, opts buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error) {
				if opts.Scheme == "probe" {
					deadline, _ := ctx.Deadline()
					deadlines <- deadline

					return buildanalyzer.Report{}, nil, nil
				}

				return gatedRun(gate, started)(ctx, logPath, opts)
			})
			if tc.slotWait {
				p.Spawn(Job{InvocationID: "inv-1", LogPath: existingLog(t)})
				p.Spawn(Job{InvocationID: "inv-2", LogPath: existingLog(t)})
				await(t, started)
				await(t, started)
			}

			spawned := time.Now()
			p.Spawn(Job{InvocationID: "probe", LogPath: existingLog(t), Scheme: "probe"})
			returned := time.Now()
			if tc.slotWait {
				time.Sleep(300 * time.Millisecond)
			}
			release()
			waitIdle(t, p)

			deadline := await(t, deadlines)
			assert.LessOrEqual(t, deadline.Sub(returned), tc.want)
			assert.Greater(t, deadline.Sub(spawned), tc.want-time.Second)
		})
	}
}

func TestProducer_RecoversAPanic(t *testing.T) {
	for name, tc := range map[string]struct {
		run    runFunc
		putter *detailsPutterMock
	}{
		"in Run": {run: func(context.Context, string, buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error) {
			panic("boom at /Users/someone/x")
		}, putter: okPutter()},
		"in the upload": {run: reportRun(testReport()), putter: &detailsPutterMock{PutInvocationDetailsFunc: func(context.Context, string, any) error {
			panic("boom at /Users/someone/x")
		}}},
	} {
		t.Run(name, func(t *testing.T) {
			p, logger := newTestProducer(t, tc.putter, Budgets{}, tc.run)

			spawnAndWait(t, p, Job{InvocationID: "inv-1", LogPath: existingLog(t)})

			assert.Equal(t, []string{"Invocation details job panicked id=inv-1"}, logger.lines("WARN"))
			assert.True(t, logger.debugHas("boom at /Users/someone/x"))
		})
	}
}

func TestProducer_PanicReleasesTheSlot(t *testing.T) {
	putter := okPutter()
	p, _ := newTestProducer(t, putter, Budgets{Analysis: time.Second}, func(_ context.Context, _ string, opts buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error) {
		if opts.Scheme == "panic" {
			panic("boom")
		}

		return testReport(), nil, nil
	})

	for i := range 3 {
		p.Spawn(Job{InvocationID: fmt.Sprintf("inv-%d", i), LogPath: existingLog(t), Scheme: "panic"})
	}
	waitIdle(t, p)
	p.Spawn(Job{InvocationID: "inv-ok", LogPath: existingLog(t)})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.True(t, p.Wait(ctx))
	assert.Equal(t, []string{"inv-ok"}, putIDs(putter))
}

func TestNewProducer_LogsTheMaskedSecretCount(t *testing.T) {
	logger := &recordingLogger{}

	NewProducer(okPutter(), map[string]string{EnvSecretKeyList: "A,B", "A": "secret-one", "B": "secret-two"}, logger, Budgets{})

	assert.Equal(t, []string{"Invocation details: masking 2 declared secret values"}, logger.lines("DEBUG"))
}

func TestProducer_UsesTheJobsLogPathAsIs(t *testing.T) {
	run := &fakeRun{}
	p, _ := newTestProducer(t, okPutter(), Budgets{}, run.run)
	dd := t.TempDir()
	writeLogs(t, dd, "newer.xcactivitylog")
	own := existingLog(t)

	spawnAndWait(t, p, Job{InvocationID: "inv-1", LogPath: own, NotBefore: time.Now().Add(time.Hour), Roots: prefixmap.Roots{DerivedDataPath: dd}})

	calls := run.recorded()
	require.Len(t, calls, 1)
	assert.Equal(t, own, calls[0].logPath)
}

func TestProducer_SkipsAMissingLogPath(t *testing.T) {
	run := &fakeRun{}
	putter := okPutter()
	p, logger := newTestProducer(t, putter, Budgets{}, run.run)
	missing := filepath.Join(t.TempDir(), "gone.xcactivitylog")

	spawnAndWait(t, p, Job{InvocationID: "inv-1", LogPath: missing})

	assert.Empty(t, run.recorded())
	assert.Empty(t, putter.PutInvocationDetailsCalls())
	assert.Equal(t, []string{"Invocation details skipped id=inv-1: build log missing or unreadable"}, logger.lines("INFO"))
	assert.True(t, logger.debugHas("skipped id=inv-1: stat the build log: "))
}

func TestProducer_SkipsALogRunCannotRead(t *testing.T) {
	putter := okPutter()
	logPath := existingLog(t)
	p, logger := newTestProducer(t, putter, Budgets{}, func(_ context.Context, path string, _ buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error) {
		assert.NoError(t, os.Remove(path)) //nolint:testifylint // on the job goroutine, where FailNow is unsupported

		return buildanalyzer.Report{Tasks: []buildanalyzer.Task{}, Partial: buildanalyzer.PartialLogUnreadable, Unjoined: []string{"diagnostics", "manifest", "build.db", "inputFiles"}},
			[]error{errors.New("open " + path + ": no such file or directory")}, nil
	})

	spawnAndWait(t, p, Job{InvocationID: "inv-1", LogPath: logPath})

	assert.Empty(t, putter.PutInvocationDetailsCalls())
	assert.Equal(t, []string{"Invocation details skipped id=inv-1: build log missing or unreadable"}, logger.lines("INFO"))
	assert.True(t, logger.debugHas("skipped id=inv-1: the analysis could not read the build log "+logPath))
	assert.True(t, logger.debugHas("analysis warning id=inv-1: open "+logPath))
}

func TestProducer_SkipsALogRunRanOutOfTimeReading(t *testing.T) {
	putter := okPutter()
	logPath := existingLog(t)
	p, logger := newTestProducer(t, putter, Budgets{}, reportRun(buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{}, Partial: buildanalyzer.PartialLogTimeout, Unjoined: []string{"diagnostics", "manifest", "build.db", "inputFiles"},
	}))

	spawnAndWait(t, p, Job{InvocationID: "inv-1", LogPath: logPath})

	assert.Empty(t, putter.PutInvocationDetailsCalls())
	assert.Equal(t, []string{"Invocation details skipped id=inv-1: analysis failed"}, logger.lines("INFO"))
	assert.True(t, logger.debugHas("skipped id=inv-1: the analysis ran out of time reading the build log "+logPath))
}

func TestProducer_PicksTheNewestLogUnderDerivedData(t *testing.T) {
	run := &fakeRun{}
	p, _ := newTestProducer(t, okPutter(), Budgets{}, run.run)
	dd := t.TempDir()
	logs := writeLogs(t, dd, "b-older.xcactivitylog", "a-newest.xcactivitylog")

	spawnAndWait(t, p, Job{InvocationID: "inv-1", Roots: prefixmap.Roots{DerivedDataPath: dd}})

	calls := run.recorded()
	require.Len(t, calls, 1)
	assert.Equal(t, logs[1], calls[0].logPath)
	assert.Equal(t, dd, calls[0].opts.Roots.DerivedDataPath)
}

func TestProducer_SkipsWithoutALog(t *testing.T) {
	emptyLogs := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(emptyLogs, "Logs", "Build"), 0o755))

	for name, tc := range map[string]struct {
		dd   string
		want string
	}{
		"no log path or DerivedData": {want: "no build log or DerivedData"},
		"no Logs/Build":              {dd: t.TempDir(), want: "find the newest build log"},
		"no log in Logs/Build":       {dd: emptyLogs, want: "no build log under"},
	} {
		t.Run(name, func(t *testing.T) {
			run := &fakeRun{}
			putter := okPutter()
			p, logger := newTestProducer(t, putter, Budgets{}, run.run)

			spawnAndWait(t, p, Job{InvocationID: "inv-1", Roots: prefixmap.Roots{DerivedDataPath: tc.dd}})

			assert.Empty(t, run.recorded())
			assert.Empty(t, putter.PutInvocationDetailsCalls())
			assert.True(t, logger.debugHas("skipped id=inv-1: "+tc.want))
			assert.Equal(t, []string{"Invocation details skipped id=inv-1: no build log"}, logger.lines("INFO"))
		})
	}
}

func TestProducer_NotBeforeSkipsAPreviousBuildsLog(t *testing.T) {
	for _, tc := range []struct {
		name     string
		coarse   bool
		offset   time.Duration
		wantRuns int
	}{
		{name: "newest log predates the build", offset: time.Second},
		{name: "newest log sealed just before the build", offset: 300 * time.Millisecond},
		{name: "newest log written during the build", offset: -time.Second, wantRuns: 1},
		{name: "whole-second mtime predates the build", coarse: true, offset: time.Second},
		{name: "whole-second mtime of a log sealed in the build's second", coarse: true, offset: 700 * time.Millisecond, wantRuns: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := &fakeRun{}
			p, logger := newTestProducer(t, okPutter(), Budgets{}, run.run)
			dd := t.TempDir()
			logs := writeLogs(t, dd, "previous.xcactivitylog")
			stamp := time.Now().Add(-time.Hour).Truncate(time.Second)
			if !tc.coarse {
				stamp = stamp.Add(500 * time.Millisecond)
			}
			require.NoError(t, os.Chtimes(logs[0], stamp, stamp))

			spawnAndWait(t, p, Job{InvocationID: "inv-1", NotBefore: stamp.Add(tc.offset), Roots: prefixmap.Roots{DerivedDataPath: dd}})

			assert.Len(t, run.recorded(), tc.wantRuns)
			if tc.wantRuns == 0 {
				assert.True(t, logger.debugHas("the newest build log predates the build"))
				assert.Equal(t, []string{"Invocation details skipped id=inv-1: build log predates the build"}, logger.lines("INFO"))
			}
		})
	}
}

func TestProducer_KeepsHostPathsAtDebug(t *testing.T) {
	dd := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dd, "b.xcactivitylog"), []byte("x"), 0o600))
	predated := t.TempDir()
	writeLogs(t, predated, "previous.xcactivitylog")
	const secret = "sk-live-0123456789abcdef"
	failWith := func(err error) detailsPutter {
		putter, _ := capturingPutter(err)

		return putter
	}

	for name, tc := range map[string]struct {
		job      Job
		run      runFunc
		putter   detailsPutter
		hostPath string
		secret   bool
		wantInfo string
	}{
		"Run warnings": {job: Job{LogPath: dd + "/b.xcactivitylog"}, run: func(context.Context, string, buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error) {
			return testReport(), []error{errors.New("read " + dd + "/build.db: in flux")}, nil
		}, wantInfo: "Invocation details uploaded id=inv-1"},
		"Run error": {job: Job{LogPath: dd + "/b.xcactivitylog"}, run: func(context.Context, string, buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error) {
			return buildanalyzer.Report{}, nil, errors.New("buildanalyzer.Run: open " + dd)
		}, wantInfo: "Invocation details skipped id=inv-1: analysis failed"},
		"panic value": {job: Job{LogPath: dd + "/b.xcactivitylog"}, run: func(context.Context, string, buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error) {
			panic("index out of range in " + dd)
		}},
		"missing log path":    {job: Job{LogPath: dd + "/gone.xcactivitylog"}, run: reportRun(testReport()), wantInfo: "Invocation details skipped id=inv-1: build log missing or unreadable"},
		"log Run cannot read": {job: Job{LogPath: dd + "/b.xcactivitylog"}, run: reportRun(buildanalyzer.Report{Partial: buildanalyzer.PartialLogUnreadable}), wantInfo: "Invocation details skipped id=inv-1: build log missing or unreadable"},
		"log read timed out":  {job: Job{LogPath: dd + "/b.xcactivitylog"}, run: reportRun(buildanalyzer.Report{Partial: buildanalyzer.PartialLogTimeout}), wantInfo: "Invocation details skipped id=inv-1: analysis failed"},
		"no Logs/Build":       {job: Job{Roots: prefixmap.Roots{DerivedDataPath: dd}}, run: reportRun(testReport()), wantInfo: "Invocation details skipped id=inv-1: no build log"},
		"predated newest log": {job: Job{NotBefore: time.Now(), Roots: prefixmap.Roots{DerivedDataPath: predated}}, run: reportRun(testReport()), hostPath: predated, wantInfo: "Invocation details skipped id=inv-1: build log predates the build"},
		"upload response body": {job: Job{LogPath: dd + "/b.xcactivitylog"}, run: reportRun(testReport()), secret: true, putter: failWith(&analytics.HTTPError{
			StatusCode: http.StatusInternalServerError, Body: []byte(`{"error":"open ` + dd + `/x: denied","token":"` + secret + `"}`),
		})},
		"upload transport error": {job: Job{LogPath: dd + "/b.xcactivitylog"}, run: reportRun(testReport()), secret: true, putter: failWith(
			errors.New(`failed to perform HTTP request: Put "https://analytics.invalid` + dd + `?token=` + secret + `": connection refused`),
		)},
	} {
		t.Run(name, func(t *testing.T) {
			p, logger := newTestProducer(t, cmp.Or(tc.putter, detailsPutter(okPutter())), Budgets{}, tc.run)
			tc.job.InvocationID = "inv-1"

			spawnAndWait(t, p, tc.job)

			hostPath := cmp.Or(tc.hostPath, dd)
			assert.True(t, logger.debugHas(hostPath), "the path is still logged at Debug")
			if tc.wantInfo != "" {
				assert.Equal(t, []string{tc.wantInfo}, logger.lines("INFO"))
			}
			if tc.secret {
				assert.True(t, logger.debugHas(secret), "the secret is still logged at Debug")
			}
			for _, e := range logger.all() {
				if e.level != "DEBUG" {
					assert.NotContains(t, e.line, hostPath, e.level)
					assert.NotContains(t, e.line, secret, e.level)
				}
			}
		})
	}
}

// Private — test helpers

// await fails the test rather than hang when ch yields nothing in time.
func await[T any](t *testing.T, ch <-chan T) T {
	t.Helper()

	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting on a channel")

		var zero T

		return zero
	}
}

// existingLog returns a build log on disk, as a Job's LogPath must name one.
func existingLog(t *testing.T) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "b.xcactivitylog")
	require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))

	return path
}

// writeLogs creates <dd>/Logs/Build/<name> for each name, a minute apart, oldest first.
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

	return testReport(), nil, nil
}

func (f *fakeRun) recorded() []recordedRun {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.calls)
}

func testReport() buildanalyzer.Report {
	return buildanalyzer.Report{
		Build: buildanalyzer.BuildMeta{Title: "Build Foo"},
		Tasks: []buildanalyzer.Task{{Key: "Ld /Foo", Target: "Foo", Tool: "linker"}},
	}
}

func reportRun(rep buildanalyzer.Report) runFunc {
	return func(context.Context, string, buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error) {
		return rep, nil, nil
	}
}

// gatedRun reports the job's Scheme on started, if set, then blocks until gate closes.
func gatedRun(gate <-chan struct{}, started chan<- string) runFunc {
	return func(_ context.Context, _ string, opts buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error) {
		if started != nil {
			started <- opts.Scheme
		}
		<-gate

		return testReport(), nil, nil
	}
}

func newGate(t *testing.T) (chan struct{}, func()) {
	t.Helper()

	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)

	return gate, release
}

func newTestProducer(t *testing.T, putter detailsPutter, budgets Budgets, run runFunc) (*Producer, *recordingLogger) {
	t.Helper()

	logger := &recordingLogger{}
	p := NewProducer(putter, nil, logger, budgets)
	p.runFn = run
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		p.Wait(ctx)
	})

	return p, logger
}

func spawnAndWait(t *testing.T, p *Producer, job Job) {
	t.Helper()

	p.Spawn(job)
	waitIdle(t, p)
}

// waitIdle fails the test rather than hang when a job never ends.
func waitIdle(t *testing.T, p *Producer) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.True(t, p.Wait(ctx))
}

func okPutter() *detailsPutterMock {
	return &detailsPutterMock{}
}

func capturingPutter(err error) (*detailsPutterMock, func() []string) {
	var (
		mu   sync.Mutex
		sent []string
	)
	putter := &detailsPutterMock{PutInvocationDetailsFunc: func(_ context.Context, _ string, report any) error {
		body, marshalErr := json.Marshal(report)
		if marshalErr != nil {
			return fmt.Errorf("marshal report: %w", marshalErr)
		}
		mu.Lock()
		sent = append(sent, string(body))
		mu.Unlock()

		return err
	}}

	return putter, func() []string {
		mu.Lock()
		defer mu.Unlock()

		return slices.Clone(sent)
	}
}

func putIDs(putter *detailsPutterMock) []string {
	calls := putter.PutInvocationDetailsCalls()
	ids := make([]string, 0, len(calls))
	for _, call := range calls {
		ids = append(ids, call.InvocationID)
	}

	return ids
}

type recordingLogger struct {
	mu      sync.Mutex
	entries []logEntry
}

type logEntry struct{ level, line string }

func (r *recordingLogger) addf(level, format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.entries = append(r.entries, logEntry{level: level, line: fmt.Sprintf(format, args...)})
}

func (r *recordingLogger) lines(level string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	var out []string
	for _, e := range r.entries {
		if e.level == level {
			out = append(out, e.line)
		}
	}

	return out
}

func (r *recordingLogger) debugHas(substr string) bool {
	return slices.ContainsFunc(r.lines("DEBUG"), func(line string) bool { return strings.Contains(line, substr) })
}

func (r *recordingLogger) all() []logEntry {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.entries)
}

func (r *recordingLogger) Infof(format string, args ...any)  { r.addf("INFO", format, args...) }
func (r *recordingLogger) Warnf(format string, args ...any)  { r.addf("WARN", format, args...) }
func (r *recordingLogger) Debugf(format string, args ...any) { r.addf("DEBUG", format, args...) }
func (r *recordingLogger) Errorf(format string, args ...any) { r.addf("ERROR", format, args...) }
func (r *recordingLogger) Printf(format string, args ...any) { r.addf("INFO", format, args...) }
func (r *recordingLogger) Donef(format string, args ...any)  { r.addf("INFO", format, args...) }
func (r *recordingLogger) TInfof(format string, args ...any) { r.addf("INFO", format, args...) }
func (r *recordingLogger) TWarnf(format string, args ...any) { r.addf("WARN", format, args...) }
func (r *recordingLogger) TPrintf(format string, args ...any) {
	r.addf("INFO", format, args...)
}
func (r *recordingLogger) TDonef(format string, args ...any)  { r.addf("INFO", format, args...) }
func (r *recordingLogger) TDebugf(format string, args ...any) { r.addf("DEBUG", format, args...) }
func (r *recordingLogger) TErrorf(format string, args ...any) { r.addf("ERROR", format, args...) }
func (r *recordingLogger) Println()                           {}
func (r *recordingLogger) EnableDebugLog(bool)                {}
