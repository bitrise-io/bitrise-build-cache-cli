//go:build unit

package xcode

import (
	"context"
	"errors"
	"testing"
	"time"

	utilsMocks "github.com/bitrise-io/go-utils/v2/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/common"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/xcelerate"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/invocations"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/analyzersidecar"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/xcodeargs"
	xcodeargsMocks "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/xcodeargs/mocks"
)

type fakeXcodeRunner struct {
	stats xcodeargs.RunStats
}

func (f *fakeXcodeRunner) Run(_ context.Context, _ []string) xcodeargs.RunStats {
	return f.stats
}

func runnerForLocalLogTest(t *testing.T, runStats xcodeargs.RunStats, ciProvider string) (*XcodebuildRunner, *localInvocationLoggerMock) {
	t.Helper()

	logMock := &utilsMocks.Logger{}
	for _, name := range []string{"TDebugf", "TInfof", "TDonef", "TErrorf", "Errorf", "Warnf", "Debugf", "Infof"} {
		logMock.On(name, mock.Anything).Return()
		logMock.On(name, mock.Anything, mock.Anything).Return()
		logMock.On(name, mock.Anything, mock.Anything, mock.Anything).Return()
		logMock.On(name, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	}

	xcodeArgProvider := xcodeargsMocks.XcodeArgsMock{
		HasBuildActionFunc: func() bool { return true },
		ArgsFunc:           func(_ map[string]string) []string { return nil },
		CommandFunc:        func() string { return "xcodebuild -workspace Foo.xcworkspace" },
		ShortCommandFunc:   func() string { return "xcodebuild" },
	}
	xcodeRunner := &fakeXcodeRunner{stats: runStats}

	localLogger := &localInvocationLoggerMock{
		AppendFunc: func(invocations.Record) error { return nil },
	}

	return &XcodebuildRunner{
		Config:        xcelerate.Config{},
		Metadata:      common.CacheConfigMetadata{CIProvider: ciProvider, CLIVersion: "v2.8.6"},
		InvocationID:  "test-inv",
		Logger:        logMock,
		CacheLogger:   logMock,
		XcodeRunner:   xcodeRunner,
		XcodeArgs:     &xcodeArgProvider,
		invocationAPI: &stubInvocationSaver{},
		relationAPI:   &relationSenderMock{},
		localLogger:   localLogger,
	}, localLogger
}

func TestXcodebuildRunner_appendLocalInvocationLog_writesRecord(t *testing.T) {
	start := time.Date(2026, 6, 25, 13, 14, 15, 0, time.UTC)
	runStats := xcodeargs.RunStats{
		StartTime:        start,
		DurationMS:       1500,
		ExitCode:         0,
		Success:          true,
		XcodeVersion:     "16.0",
		XcodeBuildNumber: "16A123",
		CacheStats:       xcodeargs.CompCacheStats{Hits: 3, TotalTasks: 4},
	}

	sut, logger := runnerForLocalLogTest(t, runStats, "")

	_ = sut.Run(context.Background())

	calls := logger.AppendCalls()
	require.Len(t, calls, 1)

	got := calls[0].Rec
	assert.Equal(t, "test-inv", got.InvocationID)
	assert.Equal(t, invocations.ToolXcode, got.Tool)
	assert.Equal(t, "16.0", got.ToolVersion)
	assert.Equal(t, "v2.8.6", got.CLIVersion)
	assert.Equal(t, start, got.StartedAt)
	assert.Equal(t, start.Add(1500*time.Millisecond), got.FinishedAt)
	assert.Equal(t, 0, got.ExitCode)
	assert.Empty(t, got.CIProvider)
	assert.True(t, got.IsLocal())
	assert.InDelta(t, 0.75, got.HitRate, 0.001)
}

func TestXcodebuildRunner_appendLocalInvocationLog_recordsCIProvider(t *testing.T) {
	runStats := xcodeargs.RunStats{StartTime: time.Now().UTC(), Success: true}

	sut, logger := runnerForLocalLogTest(t, runStats, "bitrise")

	_ = sut.Run(context.Background())

	calls := logger.AppendCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, "bitrise", calls[0].Rec.CIProvider)
	assert.False(t, calls[0].Rec.IsLocal())
}

func TestXcodebuildRunner_appendLocalInvocationLog_appendErrorIsNonFatal(t *testing.T) {
	runStats := xcodeargs.RunStats{StartTime: time.Now().UTC(), Success: true, ExitCode: 7}

	sut, logger := runnerForLocalLogTest(t, runStats, "")
	logger.AppendFunc = func(invocations.Record) error { return errors.New("disk full") }

	stats := sut.Run(context.Background())
	assert.Equal(t, 7, stats.ExitCode)
}

var analyzerTestStart = time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)

func runnerWithAnalyzerSidecar(t *testing.T) (*XcodebuildRunner, *analyzerSidecarProducerMock, string) {
	t.Helper()

	sut, _ := runnerForLocalLogTest(t, xcodeargs.RunStats{StartTime: analyzerTestStart, Success: true}, "")
	dd := t.TempDir()
	sut.XcodeArgs.(*xcodeargsMocks.XcodeArgsMock).DerivedDataPathFunc = func() string { return dd }

	sidecar := &analyzerSidecarProducerMock{
		WaitFunc: func(context.Context) bool { return true },
	}
	sut.analyzerSidecar = sidecar

	return sut, sidecar, dd
}

func TestXcodebuildRunner_spawnAnalyzerSidecar_spawnsJobOnce(t *testing.T) {
	sut, sidecar, dd := runnerWithAnalyzerSidecar(t)
	sut.XcodeArgs.(*xcodeargsMocks.XcodeArgsMock).SchemeFunc = func() string { return "MyScheme" }
	sut.XcodeArgs.(*xcodeargsMocks.XcodeArgsMock).ShortCommandFunc = func() string { return "build [MyScheme]" }

	_ = sut.Run(context.Background())

	calls := sidecar.SpawnCalls()
	require.Len(t, calls, 1)

	job := calls[0].Job
	assert.Equal(t, "test-inv", job.InvocationID)
	assert.Equal(t, dd, job.DerivedData)
	assert.Empty(t, job.LogPath, "the analyzer picks the newest log under DerivedData")
	assert.Equal(t, analyzerTestStart, job.NotBefore, "a log older than the run is a previous build's")
	assert.Equal(t, "MyScheme", job.Scheme, "scheme must mirror XcodeArgs.Scheme()")
	assert.Equal(t, "build [MyScheme]", job.Command, "command must mirror inv.Command (XcodeArgs.ShortCommand())")
	assert.False(t, job.BuildDBGrace)
	assert.Equal(t, analyzerSidecarWaitCap, job.Timeout, "the run must not outlive the wait")
}

func TestXcodebuildRunner_spawnAnalyzerSidecar_noDerivedData_skipsSpawn(t *testing.T) {
	sut, sidecar, _ := runnerWithAnalyzerSidecar(t)
	sut.XcodeArgs.(*xcodeargsMocks.XcodeArgsMock).DerivedDataPathFunc = func() string { return "" }

	_ = sut.Run(context.Background())

	assert.Empty(t, sidecar.SpawnCalls(), "no DerivedData → no analyzer work")
	assert.Empty(t, sidecar.WaitCalls(), "nothing spawned → nothing to wait for")
}

func TestXcodebuildRunner_spawnAnalyzerSidecar_followsTheDerivedDataXcodebuildGot(t *testing.T) {
	for _, tc := range []struct {
		name      string
		config    xcelerate.Config
		wantSpawn bool
	}{
		{name: "injected managed DerivedData", config: xcelerate.Config{BuildCacheEnabled: true}, wantSpawn: true},
		{name: "cache off, nothing injected", config: xcelerate.Config{BuildCacheEnabled: false}},
		{name: "prefix mapping off, nothing injected", config: xcelerate.Config{BuildCacheEnabled: true, DisablePrefixMapping: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sut, sidecar, _ := runnerWithAnalyzerSidecar(t)
			sut.Config = tc.config
			sut.Paths = paths.FromHome(t.TempDir())
			args := sut.XcodeArgs.(*xcodeargsMocks.XcodeArgsMock)
			args.DerivedDataPathFunc = func() string { return "" }
			args.ProjectDirFunc = func() string { return "/work/app" }
			args.AcceptsDerivedDataPathFunc = func() bool { return true }

			_ = sut.Run(context.Background())

			if !tc.wantSpawn {
				assert.Empty(t, sidecar.SpawnCalls())

				return
			}
			require.Len(t, sidecar.SpawnCalls(), 1)
			assert.Contains(t, sidecar.SpawnCalls()[0].Job.DerivedData, "/.bitrise/cache/xcode-dd/")
		})
	}
}

func TestXcodebuildRunner_Run_waitsForAnalyzerSidecar(t *testing.T) {
	sut, sidecar, _ := runnerWithAnalyzerSidecar(t)

	var deadlines []time.Duration
	sidecar.WaitFunc = func(ctx context.Context) bool {
		deadline, ok := ctx.Deadline()
		require.True(t, ok, "the wait must be bounded")
		deadlines = append(deadlines, time.Until(deadline))

		return true
	}

	_ = sut.Run(context.Background())

	require.Len(t, deadlines, 1, "a finished sidecar ends the wait at the first check")
	assert.LessOrEqual(t, deadlines[0], analyzerSidecarNoticeAfter)
	sut.Logger.(*utilsMocks.Logger).AssertNotCalled(t, "TInfof", MsgFinishingBuildAnalysis)
}

func TestXcodebuildRunner_Run_slowAnalyzerSidecarIsAnnouncedAndCapped(t *testing.T) {
	sut, sidecar, _ := runnerWithAnalyzerSidecar(t)

	var deadlines []time.Duration
	sidecar.WaitFunc = func(ctx context.Context) bool {
		deadline, ok := ctx.Deadline()
		require.True(t, ok, "the wait must be bounded")
		require.NoError(t, ctx.Err(), "a cancelled build ctx must not cut the wait short")
		deadlines = append(deadlines, time.Until(deadline))

		return false
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_ = sut.Run(ctx)

	require.Len(t, deadlines, 2)
	assert.LessOrEqual(t, deadlines[0], analyzerSidecarNoticeAfter)
	assert.Greater(t, deadlines[1], analyzerSidecarNoticeAfter)
	assert.LessOrEqual(t, deadlines[1], analyzerSidecarWaitCap)
	sut.Logger.(*utilsMocks.Logger).AssertCalled(t, "TInfof", MsgFinishingBuildAnalysis)
}

func TestXcodebuildRunner_spawnAnalyzerSidecar_afterInvocationSave(t *testing.T) {
	sut, sidecar, _ := runnerWithAnalyzerSidecar(t)
	saver := &countingInvocationSaver{}
	sut.invocationAPI = saver

	putsAtSpawn := int32(-1)
	sidecar.SpawnFunc = func(analyzersidecar.Job) {
		putsAtSpawn = saver.putCalls.Load()
	}

	_ = sut.Run(context.Background())

	assert.Equal(t, int32(1), putsAtSpawn, "sidecar must spawn after the invocation PUT")
}
