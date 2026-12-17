//go:build unit

package xcode

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	utilsMocks "github.com/bitrise-io/go-utils/v2/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	machineconfig "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/machine"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/xcelerate"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/utils"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/analyzerupload"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/xcodeargs"
	xcodeargsMocks "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/xcodeargs/mocks"
)

//nolint:gochecknoglobals
var analyzerTestStart = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

const analyzerTestProjectDir = "/work/app"

// runnerWithAnalyzer returns a runner whose build saves and whose analyzer finishes at once; the switch is on unless a test turns it off.
func runnerWithAnalyzer(t *testing.T) (*XcodebuildRunner, *analyzerSpawnerMock) {
	t.Helper()
	t.Setenv(xcelerate.EnvDetailsUpload, "")
	t.Setenv("BITRISE_INVOCATION_ID", "")

	sut, _ := runnerForLocalLogTest(t, xcodeargs.RunStats{StartTime: analyzerTestStart, Success: true}, "")
	sut.Config.DetailsUploadEnabled = true
	sut.NoXcresult = true

	analyzer := &analyzerSpawnerMock{WaitFunc: func(context.Context) bool { return true }}
	sut.analyzer = analyzer

	return sut, analyzer
}

func argsMock(sut *XcodebuildRunner) *xcodeargsMocks.XcodeArgsMock {
	return sut.XcodeArgs.(*xcodeargsMocks.XcodeArgsMock) //nolint:forcetypeassert // set by runnerForLocalLogTest
}

func TestXcodebuildRunner_analyzer_spawnsOneJobAfterTheSavedPUT(t *testing.T) {
	sut, analyzer := runnerWithAnalyzer(t)
	saver := &countingInvocationSaver{}
	sut.invocationAPI = saver
	args := argsMock(sut)
	args.SchemeFunc = func() string { return "App" }
	args.ShortCommandFunc = func() string { return "build [App]" }
	args.ProjectDirFunc = func() string { return analyzerTestProjectDir }
	args.DerivedDataPathFunc = func() string { return "/work/dd" }
	args.ProjectTempDirFunc = func() string { return "/work/ptd" }

	putsAtSpawn := int32(-1)
	analyzer.SpawnFunc = func(analyzerupload.Job) { putsAtSpawn = saver.putCalls.Load() }

	_ = sut.Run(context.Background())

	require.Len(t, analyzer.SpawnCalls(), 1)
	assert.Equal(t, int32(1), putsAtSpawn, "the job must spawn after the invocation PUT")

	job := analyzer.SpawnCalls()[0].Job
	home, _ := os.UserHomeDir()
	assert.Equal(t, "test-inv", job.InvocationID)
	assert.Equal(t, analyzerTestStart, job.NotBefore, "a log older than the build is a previous build's")
	assert.Equal(t, "App", job.Scheme)
	assert.Equal(t, "build [App]", job.Command, "the command must be the invocation's short command")
	assert.Empty(t, job.LogPath, "the newest log under the DerivedData is the build's")
	assert.Equal(t, home, job.Roots.Home)
	assert.Equal(t, analyzerTestProjectDir, job.Roots.ProjectDir)
	assert.Equal(t, "/work/dd", job.Roots.DerivedDataPath)
	assert.Equal(t, "/work/ptd", job.Roots.ProjectTempDir)
}

func TestXcodebuildRunner_analyzer_rootsAreWhatXcodebuildGot(t *testing.T) {
	cases := []struct {
		name         string
		config       xcelerate.Config
		noPrefixMap  bool
		noManagedDD  bool
		userDD       string
		acceptsDD    bool
		wantManaged  bool
		wantPTDOnly  bool
		wantDD       string
		wantEmptyPTD bool
	}{
		{name: "managed DerivedData injected", config: xcelerate.Config{BuildCacheEnabled: true}, acceptsDD: true, wantManaged: true},
		{name: "user DerivedData wins", config: xcelerate.Config{BuildCacheEnabled: true}, acceptsDD: true, userDD: "/work/dd", wantDD: "/work/dd", wantPTDOnly: true},
		{name: "argv takes no -derivedDataPath", config: xcelerate.Config{BuildCacheEnabled: true}, wantPTDOnly: true},
		{name: "cache off", config: xcelerate.Config{}, acceptsDD: true, wantEmptyPTD: true},
		{name: "cache off, user DerivedData", config: xcelerate.Config{}, acceptsDD: true, userDD: "/work/dd", wantDD: "/work/dd", wantEmptyPTD: true},
		{name: "prefix mapping off", config: xcelerate.Config{BuildCacheEnabled: true, DisablePrefixMapping: true}, acceptsDD: true, wantEmptyPTD: true},
		{name: "--no-prefix-map, user DerivedData", config: xcelerate.Config{BuildCacheEnabled: true}, noPrefixMap: true, acceptsDD: true, userDD: "/work/dd", wantDD: "/work/dd", wantEmptyPTD: true},
		{name: "--no-managed-derived-data", config: xcelerate.Config{BuildCacheEnabled: true}, noManagedDD: true, acceptsDD: true, wantEmptyPTD: true},
		{name: "skip flags", config: xcelerate.Config{BuildCacheEnabled: true, BuildCacheSkipFlags: true}, acceptsDD: true, wantEmptyPTD: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sut, analyzer := runnerWithAnalyzer(t)
			tc.config.DetailsUploadEnabled = true
			sut.Config = tc.config
			sut.NoPrefixMap = tc.noPrefixMap
			sut.NoManagedDD = tc.noManagedDD
			p := paths.FromHome(t.TempDir())
			sut.Paths = p
			runner := &recordingXcodeRunner{stats: xcodeargs.RunStats{StartTime: analyzerTestStart, Success: true}}
			sut.XcodeRunner = runner
			args := argsMock(sut)
			args.ProjectDirFunc = func() string { return analyzerTestProjectDir }
			args.DerivedDataPathFunc = func() string { return tc.userDD }
			args.AcceptsDerivedDataPathFunc = func() bool { return tc.acceptsDD }
			args.ArgsFunc = func(additional map[string]string) []string {
				out := []string{"build"}
				for k, v := range additional {
					out = append(out, k+"="+v)
				}

				return out
			}

			_ = sut.Run(context.Background())

			require.Len(t, analyzer.SpawnCalls(), 1)
			roots := analyzer.SpawnCalls()[0].Job.Roots
			managedDD := p.XcodeManagedDerivedDataDir(workspaceSHA(analyzerTestProjectDir))
			managedPTD := p.XcodeManagedProjectTempDir(workspaceSHA(analyzerTestProjectDir))

			switch {
			case tc.wantManaged:
				assert.Equal(t, managedDD, roots.DerivedDataPath)
				assert.Equal(t, managedPTD, roots.ProjectTempDir)
				assert.Contains(t, runner.lastArgs, managedDD, "the managed DerivedData must be the one xcodebuild got")
			default:
				assert.Equal(t, tc.wantDD, roots.DerivedDataPath, "never a managed DerivedData xcodebuild was not given")
				assert.NotContains(t, runner.lastArgs, managedDD)
			}
			if tc.wantPTDOnly {
				assert.Equal(t, managedPTD, roots.ProjectTempDir)
				assert.Contains(t, runner.lastArgs, xcodeargs.ProjectTempDirKey+"="+managedPTD)
			}
			if tc.wantEmptyPTD {
				assert.Empty(t, roots.ProjectTempDir)
			}
		})
	}
}

func TestXcodebuildRunner_analyzer_switchOffChangesNothing(t *testing.T) {
	cacheHome := paths.FromHome(t.TempDir())
	run := func(t *testing.T, on bool) ([]string, *analyzerSpawnerMock, *utilsMocks.Logger) {
		t.Helper()

		sut, analyzer := runnerWithAnalyzer(t)
		sut.Config = xcelerate.Config{BuildCacheEnabled: true, DetailsUploadEnabled: on}
		sut.Paths = cacheHome
		sut.NoXcresult = false
		sut.xcresultParser = &fakeXcresultParser{}
		runner := &recordingXcodeRunner{stats: xcodeargs.RunStats{StartTime: analyzerTestStart, Success: true}}
		sut.XcodeRunner = runner
		args := argsMock(sut)
		args.ProjectDirFunc = func() string { return analyzerTestProjectDir }
		args.AcceptsDerivedDataPathFunc = func() bool { return true }
		args.ArgsFunc = func(map[string]string) []string { return []string{"build"} }

		_ = sut.Run(context.Background())

		return runner.lastArgs, analyzer, sut.Logger.(*utilsMocks.Logger) //nolint:forcetypeassert // set by runnerForLocalLogTest
	}

	offArgs, offAnalyzer, offLogger := run(t, false)
	onArgs, onAnalyzer, _ := run(t, true)

	assert.Equal(t, onArgs, offArgs, "the switch must not change xcodebuild's argv")
	assert.Len(t, onAnalyzer.SpawnCalls(), 1)
	assert.Empty(t, offAnalyzer.SpawnCalls())
	assert.Empty(t, offAnalyzer.StopByCalls())
	assert.Empty(t, offAnalyzer.WaitCalls())
	offLogger.AssertNotCalled(t, "TInfof", MsgFinishingBuildAnalysis)
}

func TestXcodebuildRunner_analyzer_envOverridesTheConfig(t *testing.T) {
	for _, tc := range []struct {
		config    bool
		env       string
		wantSpawn bool
	}{
		{config: false, env: "true", wantSpawn: true},
		{config: true, env: "false"},
	} {
		t.Run(fmt.Sprintf("config=%t env=%s", tc.config, tc.env), func(t *testing.T) {
			sut, analyzer := runnerWithAnalyzer(t)
			sut.Config.DetailsUploadEnabled = tc.config
			t.Setenv(xcelerate.EnvDetailsUpload, tc.env)

			_ = sut.Run(context.Background())

			assert.Equal(t, tc.wantSpawn, len(analyzer.SpawnCalls()) == 1)
		})
	}
}

func TestXcodebuildRunner_analyzer_noSpawnWithoutASavedInvocation(t *testing.T) {
	t.Run("PUT failed", func(t *testing.T) {
		sut, analyzer := runnerWithAnalyzer(t)
		sut.invocationAPI = &countingInvocationSaver{returnErr: errors.New("HTTP 500")}

		_ = sut.Run(context.Background())

		assert.Empty(t, analyzer.SpawnCalls())
		assert.Empty(t, analyzer.WaitCalls())
	})

	t.Run("project opted out", func(t *testing.T) {
		sut, analyzer := runnerWithAnalyzer(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		require.NoError(t, machineconfig.Write(
			machineconfig.Config{ProjectMode: machineconfig.ModeOptIn}, utils.DefaultOsProxy{}, paths.FromHome(home)))
		sut.OsProxy = &projectDirOsProxy{cwd: t.TempDir()}

		_ = sut.Run(context.Background())

		assert.Empty(t, analyzer.SpawnCalls())
	})

	t.Run("query action", func(t *testing.T) {
		sut, analyzer := runnerWithAnalyzer(t)
		argsMock(sut).HasBuildActionFunc = func() bool { return false }

		_ = sut.Run(context.Background())

		assert.Empty(t, analyzer.SpawnCalls())
	})
}

func TestXcodebuildRunner_analyzer_stopsBeforeTheExitDeadline(t *testing.T) {
	sut, analyzer := runnerWithAnalyzer(t)

	before := time.Now()
	_ = sut.Run(context.Background())
	after := time.Now()

	require.Len(t, analyzer.StopByCalls(), 1)
	stopBy := analyzer.StopByCalls()[0].Deadline
	assert.False(t, stopBy.Before(before.Add(analyzerExitWait-analyzerStopMargin)))
	assert.False(t, stopBy.After(after.Add(analyzerExitWait-analyzerStopMargin)))
}

func TestXcodebuildRunner_analyzer_fastAnalysisEndsTheWaitSilently(t *testing.T) {
	sut, analyzer := runnerWithAnalyzer(t)

	_ = sut.Run(context.Background())

	require.Len(t, analyzer.WaitCalls(), 1)
	sut.Logger.(*utilsMocks.Logger).AssertNotCalled(t, "TInfof", MsgFinishingBuildAnalysis) //nolint:forcetypeassert
}

func TestXcodebuildRunner_analyzer_slowAnalysisIsAnnouncedAndCutAtTheDeadline(t *testing.T) {
	setAnalyzerWait(t, 50*time.Millisecond, 400*time.Millisecond)
	sut, analyzer := runnerWithAnalyzer(t)
	analyzer.WaitFunc = func(ctx context.Context) bool {
		<-ctx.Done()

		return false
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	_ = sut.Run(ctx)
	elapsed := time.Since(start)

	require.Len(t, analyzer.WaitCalls(), 2, "one silent wait, one announced")
	sut.Logger.(*utilsMocks.Logger).AssertCalled(t, "TInfof", MsgFinishingBuildAnalysis) //nolint:forcetypeassert
	assert.GreaterOrEqual(t, elapsed, 350*time.Millisecond, "a cancelled build ctx must not cut the wait short")
	assert.Less(t, elapsed, 2*time.Second)
	assert.Zero(t, sut.analysisInterrupt)
}

// Xcode 26 writes a failed or cancelled build's log only with a result bundle, which self-enrich already injects.
func TestXcodebuildRunner_analyzer_selfEnrichKeepsTheResultBundle(t *testing.T) {
	for _, cacheOn := range []bool{false, true} {
		t.Run(fmt.Sprintf("cache=%t", cacheOn), func(t *testing.T) {
			sut, _ := runnerWithAnalyzer(t)
			sut.Config.BuildCacheEnabled = cacheOn
			sut.Paths = paths.FromHome(t.TempDir())
			sut.NoXcresult = false
			sut.xcresultParser = &fakeXcresultParser{}
			runner := &recordingXcodeRunner{stats: xcodeargs.RunStats{StartTime: analyzerTestStart, Success: true}}
			sut.XcodeRunner = runner
			argsMock(sut).ArgsFunc = func(map[string]string) []string { return []string{"build"} }

			_ = sut.Run(context.Background())

			assert.Contains(t, runner.lastArgs, ResultBundlePathFlag)
			assert.Contains(t, runner.lastArgs, sut.wrapperResultBundlePath())
		})
	}
}

const analyzerSignalChildEnv = "XCODE_ANALYZER_SIGNAL_CHILD"

// The child signals itself from inside the announced wait, so a broken trap kills the child, not the test binary.
func TestXcodebuildRunner_analyzer_signalEndsTheWaitAndReachesTheExitPath(t *testing.T) {
	if code := os.Getenv(analyzerSignalChildEnv); code != "" {
		runAnalyzerSignalChild(t, code)
	}

	parent := t.Name()
	for _, code := range []int{0, 65} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			cmd := exec.CommandContext(context.Background(), os.Args[0], "-test.run=^"+parent+"$") //nolint:gosec // re-runs this test binary
			cmd.Env = append(os.Environ(), analyzerSignalChildEnv+"="+strconv.Itoa(code))

			start := time.Now()
			out, err := cmd.CombinedOutput()
			elapsed := time.Since(start)

			exitCode := 0
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				status, ok := exitErr.Sys().(syscall.WaitStatus)
				require.True(t, ok)
				require.False(t, status.Signaled(), "the trap must catch the signal: %s", out)
				exitCode = status.ExitStatus()
			} else {
				require.NoError(t, err, string(out))
			}

			assert.Equal(t, code, exitCode, "the wrapper must exit with xcodebuild's code: %s", out)
			assert.Contains(t, string(out), "interrupt ended the build analysis wait", "the signal must reach the exit path")
			assert.Less(t, elapsed, 10*time.Second, "the signal must end the 30 s wait")
		})
	}
}

func runAnalyzerSignalChild(t *testing.T, codeEnv string) {
	t.Helper()

	code, err := strconv.Atoi(codeEnv)
	if err != nil {
		os.Exit(3)
	}

	stats := xcodeargs.RunStats{StartTime: analyzerTestStart, Success: code == 0, ExitCode: code}
	if code != 0 {
		stats.Error = errors.New("exit status " + codeEnv)
	}

	sut, analyzer := runnerWithAnalyzer(t)
	sut.XcodeRunner = &fakeXcodeRunner{stats: stats}
	var waits atomic.Int32
	analyzer.WaitFunc = func(ctx context.Context) bool {
		if waits.Add(1) == 2 {
			_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
		}
		<-ctx.Done()

		return false
	}
	analyzerNoticeAfter = 10 * time.Millisecond

	runStats := sut.Run(context.Background())

	logger := &utilsMocks.Logger{}
	logger.On("Debugf", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		fmt.Printf(args.String(0)+"\n", args.Get(1)) //nolint:forbidigo // read by the parent test
	}).Return()
	logger.On("Errorf", mock.Anything, mock.Anything).Return()
	exitAfterRun(logger, runStats, sut.analysisInterrupt)
	os.Exit(0)
}

func setAnalyzerWait(t *testing.T, notice, exit time.Duration) {
	t.Helper()

	origNotice, origExit := analyzerNoticeAfter, analyzerExitWait
	analyzerNoticeAfter, analyzerExitWait = notice, exit
	t.Cleanup(func() { analyzerNoticeAfter, analyzerExitWait = origNotice, origExit })
}
