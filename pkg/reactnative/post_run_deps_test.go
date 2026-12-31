//go:build unit

package reactnative

import (
	"context"
	"errors"
	"os/exec"
	"testing"
	"time"

	"github.com/bitrise-io/go-utils/v2/log"
	utilsMocks "github.com/bitrise-io/go-utils/v2/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/analytics/multiplatform"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth/live"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/common"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/invocations"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/utils"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/pkg/common/childstats"
)

func TestRNInvocationDetailsURL_WithWorkspace(t *testing.T) {
	got := rnInvocationDetailsURL("ws-slug", "inv-id")
	assert.Equal(t,
		"https://app.bitrise.io/build-cache/ws-slug/invocations/react-native/inv-id",
		got,
	)
}

// depsForLocalLogTest builds a postRunDeps configured with a mock local
// logger and a silent test logger — enough surface to exercise
// appendLocalInvocationLog without touching the analytics client or ccache.
func depsForLocalLogTest(t *testing.T) (*postRunDeps, *localInvocationLoggerMock) {
	t.Helper()

	logMock := &utilsMocks.Logger{}
	for _, name := range []string{"TDebugf", "TInfof", "TDonef", "TErrorf", "TWarnf", "Errorf", "Warnf", "Debugf", "Infof"} {
		logMock.On(name, mock.Anything).Return()
		logMock.On(name, mock.Anything, mock.Anything).Return()
		logMock.On(name, mock.Anything, mock.Anything, mock.Anything).Return()
		logMock.On(name, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	}

	logger := &localInvocationLoggerMock{
		AppendFunc: func(invocations.Record) error { return nil },
	}

	return &postRunDeps{
		logger:      logMock,
		localLogger: logger,
	}, logger
}

func TestPostRunDeps_appendLocalInvocationLog_writesRecord(t *testing.T) {
	deps, logger := depsForLocalLogTest(t)

	metadata := common.CacheConfigMetadata{
		CLIVersion:   "v3.0.1",
		CIProvider:   "",
		HostMetadata: common.HostMetadata{Username: "dev-user"},
	}
	summary := childstats.Summary{}

	before := time.Now().UTC()
	deps.appendLocalInvocationLog("inv-42", "yarn build", metadata, summary, 750*time.Millisecond, nil)
	after := time.Now().UTC()

	calls := logger.AppendCalls()
	require.Len(t, calls, 1)

	rec := calls[0].Rec
	assert.Equal(t, "inv-42", rec.InvocationID)
	assert.Equal(t, "yarn build", rec.Command)
	assert.Equal(t, invocations.ToolRN, rec.Tool)
	assert.Empty(t, rec.ToolVersion)
	assert.Equal(t, "v3.0.1", rec.CLIVersion)
	assert.Equal(t, 0, rec.ExitCode)
	assert.Empty(t, rec.CIProvider)
	assert.True(t, rec.IsLocal())
	assert.Equal(t, "dev-user", rec.Username)
	assert.InDelta(t, 0.0, rec.HitRate, 0.001)

	// FinishedAt is time.Now() at emit — bounded by the surrounding window.
	assert.False(t, rec.FinishedAt.Before(before))
	assert.False(t, rec.FinishedAt.After(after))
	// StartedAt = FinishedAt - duration
	assert.Equal(t, rec.FinishedAt.Add(-750*time.Millisecond), rec.StartedAt)
}

func TestPostRunDeps_appendLocalInvocationLog_exitErrorPropagatesCode(t *testing.T) {
	deps, logger := depsForLocalLogTest(t)

	execCmd := exec.CommandContext(t.Context(), "bash", "-c", "exit 137")
	execErr := execCmd.Run()

	metadata := common.CacheConfigMetadata{CLIVersion: "v3.0.1"}
	deps.appendLocalInvocationLog("inv-x", "yarn build", metadata, childstats.Summary{}, time.Second, execErr)

	calls := logger.AppendCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, 137, calls[0].Rec.ExitCode)
}

func TestPostRunDeps_appendLocalInvocationLog_signalMapsTo128PlusN(t *testing.T) {
	deps, logger := depsForLocalLogTest(t)

	execErr := exec.CommandContext(t.Context(), "bash", "-c", "kill -TERM $$").Run()

	deps.appendLocalInvocationLog("inv-s", "yarn build", common.CacheConfigMetadata{}, childstats.Summary{}, time.Second, execErr)

	calls := logger.AppendCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, 143, calls[0].Rec.ExitCode)
}

func TestPostRunDeps_appendLocalInvocationLog_genericErrorMapsToOne(t *testing.T) {
	deps, logger := depsForLocalLogTest(t)

	metadata := common.CacheConfigMetadata{CLIVersion: "v3.0.1"}
	deps.appendLocalInvocationLog("inv-y", "yarn build", metadata, childstats.Summary{}, time.Second, errors.New("launch failed"))

	calls := logger.AppendCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, 1, calls[0].Rec.ExitCode)
}

func TestPostRunDeps_appendLocalInvocationLog_appendErrorIsNonFatal(t *testing.T) {
	deps, logger := depsForLocalLogTest(t)
	logger.AppendFunc = func(invocations.Record) error { return errors.New("disk full") }

	// Must not panic or crash — warn-only failure surface.
	deps.appendLocalInvocationLog("inv-z", "yarn build", common.CacheConfigMetadata{}, childstats.Summary{}, time.Second, nil)

	require.Len(t, logger.AppendCalls(), 1)
}

func TestPostRunDeps_appendLocalInvocationLog_ciProviderPropagates(t *testing.T) {
	deps, logger := depsForLocalLogTest(t)

	metadata := common.CacheConfigMetadata{CIProvider: "bitrise", CLIVersion: "v3.0.1"}
	deps.appendLocalInvocationLog("inv-ci", "yarn build", metadata, childstats.Summary{}, time.Second, nil)

	calls := logger.AppendCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, "bitrise", calls[0].Rec.CIProvider)
	assert.False(t, calls[0].Rec.IsLocal())
}

func TestPostRunDeps_appendLocalInvocationLog_hitRateFromSummary(t *testing.T) {
	deps, logger := depsForLocalLogTest(t)

	summary := childstats.Summary{ChildCount: 3, MeanHitRate: 0.62}
	deps.appendLocalInvocationLog("inv-hr", "yarn build", common.CacheConfigMetadata{}, summary, time.Second, nil)

	calls := logger.AppendCalls()
	require.Len(t, calls, 1)
	assert.InDelta(t, 0.62, calls[0].Rec.HitRate, 0.001)
}

func TestPostRunDeps_appendLocalInvocationLog_usernameFromEnvChain(t *testing.T) {
	// Exercise the real resolution chain: BITRISE_BUILD_CACHE_USERNAME must reach
	// Record.Username the way the wrapper does it in production.
	t.Setenv(auth.EnvUsername, "env-set-user")

	deps, logger := depsForLocalLogTest(t)

	envs := utils.AllEnvs()
	username, _ := live.Default(nil).ResolveUsername(envs)
	metadata := common.NewMetadata(envs, username, func(string, ...string) (string, error) { return "", nil }, utils.DefaultOsProxy{}, log.NewLogger())

	deps.appendLocalInvocationLog("inv-un", "yarn build", metadata, childstats.Summary{}, time.Second, nil)

	calls := logger.AppendCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, "env-set-user", calls[0].Rec.Username)
}

func TestPostRunDeps_run_resolveFailureSkipsAnalytics(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	clearAuthEnv(t)

	deps, localLogger := depsForLocalLogTest(t)
	deps.resolver = hermeticResolver()

	outcome := deps.run(context.Background(), "inv-id", []string{"yarn", "build"}, time.Second, nil)

	assert.Equal(t, buildOutcome{}, outcome)
	assert.Empty(t, localLogger.AppendCalls())
	deps.logger.(*utilsMocks.Logger).AssertCalled(t, "TWarnf", "Failed to resolve credentials for post-run hook: %v", mock.Anything)
}

func TestPostRunDeps_run_flushesXcodeBeforeAggregating(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BITRISE_BUILD_CACHE_BENCHMARK_PHASE_GRADLE", "baseline")

	deps, _ := depsForLocalLogTest(t)
	client := &invocationClientMock{PutInvocationFunc: func(multiplatform.Invocation) error { return nil }}
	deps.client = client

	var flushedFor []string
	deps.flushXcode = func(_ context.Context, parent string) {
		flushedFor = append(flushedFor, parent)
		require.NoError(t, childstats.NewWriter().Write(childstats.Entry{
			ChildInvocationID:  "xcode-child",
			ParentInvocationID: parent,
			BuildTool:          "xcode",
			HitRate:            0.8,
			Hits:               8,
			Total:              10,
		}))
	}

	outcome := deps.run(context.Background(), "rn-inv", []string{"yarn", "ios"}, time.Second, nil)

	assert.Equal(t, []string{"rn-inv"}, flushedFor)
	assert.Equal(t, 1, outcome.ChildInvocations)
	require.Len(t, client.PutInvocationCalls(), 1)
	assert.InDelta(t, 0.8, client.PutInvocationCalls()[0].Inv.HitRate, 0.001)
}

func TestPostRunDeps_sendAndLogInvocation_localLogGetsRedactedCommand(t *testing.T) {
	const declared = "decl4red-s3cret-value"
	deps, logger := depsForLocalLogTest(t)
	client := &invocationClientMock{PutInvocationFunc: func(multiplatform.Invocation) error { return nil }}
	deps.client = client
	metadata := common.CacheConfigMetadata{Envs: map[string]string{"BITRISE_SECRET_ENV_KEY_LIST": "S", "S": declared}}

	deps.sendAndLogInvocation(context.Background(), multiplatform.InvocationRunStats{InvocationID: "inv-1", Command: "yarn " + declared}, metadata, childstats.Summary{}, time.Second, nil)

	require.Len(t, logger.AppendCalls(), 1)
	got := logger.AppendCalls()[0].Rec.Command
	assert.NotContains(t, got, declared)
	assert.Equal(t, client.PutInvocationCalls()[0].Inv.Command, got)
}
