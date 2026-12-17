package reactnative

import (
	"context"
	"errors"
	osexec "os/exec"
	"strings"
	"time"

	"github.com/bitrise-io/go-utils/v2/log"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/analytics/multiplatform"
	authpkg "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth/live"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/browse"
	ccacheanalytics "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/ccache/analytics"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/common"
	machineconfig "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/machine"
	xcelerateconfig "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/xcelerate"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/exec"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/invocations"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/utils"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/invocationlog"
	ccachepkg "github.com/bitrise-io/bitrise-build-cache-cli/v3/pkg/ccache"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/pkg/common/childstats"
)

// ---------------------------------------------------------------------------
// Private — post-run analytics
// ---------------------------------------------------------------------------

// MsgRNInvocationSaved is the log line emitted after the BE confirms the
// React Native wrapper invocation was persisted. Format args: pre-formatted
// URL pointing at the per-invocation details page in the Bitrise app.
// Use rnInvocationDetailsURL to build the URL — the workspace slug is
// required for the page to render (without it the route 404s for
// react-native, see ACI-4923).
const MsgRNInvocationSaved = "React Native invocation saved. Visit 👉 %s"

// rnInvocationDetailsURL returns the public details URL for a React Native
// invocation. The workspace slug is required: the route 404s without it for
// the react-native build-tool (gradle / xcode happen to redirect through
// session, but RN does not). Callers must only invoke this once the runner
// has confirmed activation is complete and the workspace slug is set.
func rnInvocationDetailsURL(workspaceSlug, invocationID string) string {
	link, _ := browse.BuildURL(browse.BuildURLParams{
		WorkspaceID:  workspaceSlug,
		InvocationID: invocationID,
		BuildTool:    "react-native",
	})

	return link
}

//go:generate moq -stub -out post_run_deps_local_log_mock_test.go . localInvocationLogger
//go:generate moq -stub -out post_run_deps_invocation_client_mock_test.go . invocationClient

type localInvocationLogger interface {
	Append(rec invocations.Record) error
}

// invocationClient is the analytics-send surface used by postRunDeps. The real
// implementation is *ccacheanalytics.Client; tests inject a stub to assert the
// opt-out gate's observable behaviour without a live analytics backend.
type invocationClient interface {
	PutInvocation(inv multiplatform.Invocation) error
}

// postRunDeps handles post-run analytics: invocation reporting, ccache stats
// collection, and invocation relation registration.
type postRunDeps struct {
	logger   log.Logger
	resolver *live.Resolver
	username string

	// localLogger appends the wrapper's parent record to the shared local
	// invocation log. If nil, resolveLocalLogger builds paths.Default +
	// invocations.NewWriter at call time (production default).
	localLogger localInvocationLogger

	// osProxy drives analytics opt-out gating. If nil, utils.DefaultOsProxy{}
	// is used (production default).
	osProxy utils.OsProxy

	// client overrides the lazy-resolved analytics client. Nil in production:
	// run() builds a client from the resolver. Tests inject a stub to assert
	// the opt-out gate's observable behaviour without a live backend.
	client invocationClient

	// nil → flushWrapperlessXcode.
	flushXcode func(ctx context.Context, parentInvocationID string)
}

// Ample for a bucket close incl. xcactivitylog parse; no longer than the 10 s IDE-quit flush it pre-empts.
const wrapperlessFlushTimeout = 10 * time.Second

// The credential is resolved in run: a brokered JWT resolved before the build can expire during it.
func newPostRunDeps(logger log.Logger, resolver *live.Resolver) *postRunDeps {
	username, _ := resolver.ResolveUsername(utils.AllEnvs())

	return &postRunDeps{
		logger:   logger,
		resolver: resolver,
		username: username,
	}
}

// run collects ccache stats, aggregates child invocation hit rates into
// the wrapper invocation, and sends the wrapper analytics. ccache collection
// runs first so its ledger entry can contribute to the aggregated hit rate.
func (d *postRunDeps) run(ctx context.Context, wrapperInvocationID string, args []string, duration time.Duration, execErr error) buildOutcome {
	var outcome buildOutcome

	metadata := d.getMetadata()

	command := parseCommand(args)
	fullCommand := ""
	if len(args) > 0 {
		fullCommand = strings.Join(args, " ")
	}

	// Mirror the activate-side skip: when Gradle is in benchmark baseline,
	// activate-react-native deliberately does not write ccache config (see
	// Activator.activateCppIfApplicable). Attempting to load the helper here
	// would fail with a scary ENOENT WARN even though the skip is intentional.
	// Stop-gap until ccache grows its own benchmark phase support (ACI-4926).
	if common.ReadBenchmarkPhaseFile(common.BuildToolGradle, d.logger) == common.BenchmarkPhaseBaseline {
		d.logger.Debugf("Skipping ccache stats collection: Gradle is in benchmark baseline mode.")
	} else {
		helper, helperErr := ccachepkg.NewStorageHelper(ccachepkg.StorageHelperParams{
			ParentInvocationID: wrapperInvocationID,
		})
		if helperErr != nil {
			d.logger.TWarnf("Failed to create storage helper for ccache stats collection: %v", helperErr)
		} else {
			helper.CollectAndSendStats(ctx, "", "")
		}
	}

	d.resolveFlushXcode()(ctx, wrapperInvocationID)

	agg := childstats.NewAggregator(wrapperInvocationID)
	agg.Logger = d.logger
	summary, aggErr := agg.Compute()
	switch {
	case aggErr != nil:
		d.logger.TWarnf("Failed to aggregate child invocation hit rates: %v", aggErr)
	case summary.ChildCount > 0:
		d.logger.TInfof(
			"Cache hit rate (avg of %d child invocations): %.1f%%",
			summary.ChildCount, summary.MeanHitRate*100,
		)

		if summary.TotalCount > 0 {
			d.logger.TInfof(
				"Cache hit rate (total ratio %d/%d across child invocations): %.1f%%",
				summary.TotalHits, summary.TotalCount, summary.WeightedHitRate*100,
			)
		}

		if summary.BaselineCount > 0 {
			d.logger.TWarnf(
				"%d of %d child invocations ran in baseline benchmark mode (cache disabled) — they pull the average down.",
				summary.BaselineCount, summary.ChildCount,
			)
		}

		if summary.NoActivityCount > 0 {
			d.logger.TInfof(
				"%d child invocation(s) excluded from the aggregate: no cache activity.",
				summary.NoActivityCount,
			)
		}

		if summary.FailedCount > 0 {
			d.logger.TInfof(
				"%d of %d child invocations reported a failure (informational; wrapper success is driven by the wrapped process exit code).",
				summary.FailedCount, summary.ChildCount,
			)
		}
	case summary.NoActivityCount > 0:
		// All children present but none had activity — log it so the user
		// understands why no aggregate hit rate is shown.
		d.logger.TInfof(
			"All %d child invocation(s) had no cache activity; skipping combined hit rate.",
			summary.NoActivityCount,
		)
	}

	// Wrapper Success follows the wrapped process's exit code only. We used to
	// also fail the wrapper when any child reported Failed=true, but child
	// failure flags are noisy (e.g. ccache marks a run failed on user-side
	// compile errors that don't affect ccache itself) and made successful
	// builds report as failed wrappers. FailedCount stays in the summary for
	// observability; the only signal that flips Success here is execErr.
	wrapperSuccess := execErr == nil

	outcome.ChildInvocations = summary.ChildCount + summary.NoActivityCount + summary.SkippedCount

	if machineconfig.ProjectOptedOut(d.resolveOsProxy(), d.logger) {
		d.logger.TInfof("[project-mode] opt-in active, no marker; skipping React Native invocation analytics")
	} else {
		stats := multiplatform.InvocationRunStats{
			InvocationDate: time.Now().Add(-duration),
			InvocationID:   wrapperInvocationID,
			Duration:       duration,
			Command:        command,
			FullCommand:    fullCommand,
			Success:        wrapperSuccess,
			Error:          execErr,
			BuildTool:      "react-native",
			Wrapper:        "bitrise-build-cache-cli react-native",
			HitRate:        summary.MeanHitRate,
		}
		if d.sendAndLogInvocation(ctx, stats, metadata, summary, duration, execErr) {
			outcome.InvocationSaveFailed = true
		}
	}

	if err := agg.Cleanup(); err != nil {
		d.logger.TWarnf("Failed to clean up child stats ledger: %v", err)
	}

	return outcome
}

// sendAndLogInvocation sends the wrapper's analytics invocation and appends
// the local log record. Returns true when the PUT failed (so the caller can
// mark outcome.InvocationSaveFailed); the local-log append is warn-only.
// A resolver/client build failure is also warn-only and treated as a non-send:
// outcome.InvocationSaveFailed stays false, matching main's pre-opt-out
// behaviour when the resolver returned nothing.
func (d *postRunDeps) sendAndLogInvocation(
	ctx context.Context,
	stats multiplatform.InvocationRunStats,
	metadata common.CacheConfigMetadata,
	summary childstats.Summary,
	duration time.Duration,
	execErr error,
) bool {
	cred, client, ok := d.resolveClientAndCred(ctx)
	if !ok {
		return false
	}

	inv := multiplatform.NewInvocation(stats, cred, metadata)

	sendFailed := false
	if err := client.PutInvocation(*inv); err != nil {
		d.logger.TWarnf("Failed to send run invocation analytics: %v", err)
		sendFailed = true
	} else {
		// BE confirmed the invocation was stored — surface the details URL
		// so users can jump to it from the build log.
		d.logger.TInfof(MsgRNInvocationSaved, rnInvocationDetailsURL(cred.WorkspaceID, stats.InvocationID))
	}

	d.appendLocalInvocationLog(stats.InvocationID, stats.Command, metadata, summary, duration, execErr)

	return sendFailed
}

// resolveClientAndCred returns a credential + analytics client for the
// post-run analytics emit. If d.client is set (test override), the resolver is
// not consulted and cred is empty. On production, resolve + build-client
// failures warn and return ok=false so the caller skips the emit.
func (d *postRunDeps) resolveClientAndCred(ctx context.Context) (authpkg.Credential, invocationClient, bool) {
	if d.client != nil {
		return authpkg.Credential{}, d.client, true
	}

	cred, origin, err := d.resolver.Resolve(ctx, utils.AllEnvs())
	if err != nil {
		d.logger.TWarnf("Failed to resolve credentials for post-run hook: %v", err)

		return authpkg.Credential{}, nil, false
	}

	client, err := ccacheanalytics.NewClient(common.MultiplatformAnalyticsURL(utils.AllEnvs()), authpkg.GradleToken(cred, origin), d.logger)
	if err != nil {
		d.logger.TWarnf("Failed to create analytics client for post-run hook: %v", err)

		return authpkg.Credential{}, nil, false
	}

	return cred, client, true
}

// ---------------------------------------------------------------------------
// Private — postRunDeps methods
// ---------------------------------------------------------------------------

func (d *postRunDeps) resolveOsProxy() utils.OsProxy {
	if d.osProxy != nil {
		return d.osProxy
	}

	return utils.DefaultOsProxy{}
}

func (d *postRunDeps) resolveFlushXcode() func(context.Context, string) {
	if d.flushXcode != nil {
		return d.flushXcode
	}

	return d.flushWrapperlessXcode
}

func (d *postRunDeps) flushWrapperlessXcode(ctx context.Context, parentInvocationID string) {
	xcelerateconfig.FlushWrapperlessParent(ctx, d.logger, d.resolveOsProxy(), parentInvocationID, wrapperlessFlushTimeout)
}

func (d *postRunDeps) getMetadata() common.CacheConfigMetadata {
	envs := utils.AllEnvs()

	return common.NewMetadata(envs, d.username, func(name string, args ...string) (string, error) {
		out, err := osexec.CommandContext(context.Background(), name, args...).Output() //nolint:gosec

		return string(out), err
	}, utils.DefaultOsProxy{}, d.logger)
}

// appendLocalInvocationLog writes the wrapper's parent record to the shared
// local invocation log. Failure is warn-only; the analytics emit above already
// covers the CI-observable path, and the local log is purely a debug aid.
func (d *postRunDeps) appendLocalInvocationLog(
	wrapperInvocationID string,
	command string,
	metadata common.CacheConfigMetadata,
	summary childstats.Summary,
	duration time.Duration,
	execErr error,
) {
	logger := d.resolveLocalLogger()
	if logger == nil {
		return
	}

	finishedAt := time.Now().UTC()

	rec := invocations.Record{
		InvocationID: wrapperInvocationID,
		Command:      command,
		Tool:         invocations.ToolRN,
		CLIVersion:   metadata.CLIVersion,
		StartedAt:    finishedAt.Add(-duration),
		FinishedAt:   finishedAt,
		ExitCode:     exitCodeFromErr(execErr),
		CIProvider:   metadata.CIProvider,
		Username:     metadata.HostMetadata.Username,
	}
	if summary.ChildCount > 0 {
		rec.HitRate = summary.MeanHitRate
	}

	if err := logger.Append(rec); err != nil {
		d.logger.Warnf("Failed to append local invocation log: %v", err)
	}
}

func (d *postRunDeps) resolveLocalLogger() localInvocationLogger {
	if d.localLogger != nil {
		return d.localLogger
	}

	appender := invocationlog.Default(d.logger)
	if appender == nil {
		return nil
	}

	return appender
}

func exitCodeFromErr(err error) int {
	if err == nil {
		return 0
	}

	var exitErr *osexec.ExitError
	if errors.As(err, &exitErr) {
		return exec.ShellExitCode(exitErr.ProcessState)
	}

	return 1
}

// ---------------------------------------------------------------------------
// Private — package-level helpers
// ---------------------------------------------------------------------------

//nolint:gochecknoglobals
var knownPackageManagers = map[string]bool{
	"yarn":     true,
	"npm":      true,
	"npx":      true,
	"expo":     true,
	"pnpm":     true,
	"fastlane": true,
}

//nolint:gochecknoglobals
var knownThreeTokenPrefixes = map[[2]string]bool{
	{"npm", "run"}:          true,
	{"npx", "react-native"}: true,
}

func parseCommand(args []string) string {
	if len(args) == 0 {
		return ""
	}

	if len(args) > 2 && knownThreeTokenPrefixes[[2]string{args[0], args[1]}] {
		return args[0] + " " + args[1] + " " + args[2]
	}

	if len(args) > 1 && knownPackageManagers[args[0]] {
		return args[0] + " " + args[1]
	}

	return args[0]
}
