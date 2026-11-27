package buildanalyzer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// RunOptions bundles the inputs Run needs to orchestrate the four analyzer
// stages. A zero RunOptions auto-discovers everything via derived-data climb
// from logPath.
type RunOptions struct {
	// DerivedDataPath overrides the derived-data climb from logPath. Empty
	// means: strip `<DD>/Logs/Build/UUID.xcactivitylog` down to <DD>.
	DerivedDataPath string
	// ExplicitManifest short-circuits LocateManifest when non-empty.
	ExplicitManifest string
	// ExplicitBuildDB short-circuits LocateBuildDB (and snapshot pick) when
	// non-empty, and is classified against even on a partial Report.
	ExplicitBuildDB string
	// DiagMode selects the diagnostics source. Zero value (empty string) is
	// coerced to DiagModeAuto to match the `xcode analyze` default.
	DiagMode DiagMode
	// SnapshotStoreRoot overrides DefaultSnapshotRoot. Empty = default.
	SnapshotStoreRoot string
	// DisableSnapshot forces the live-DB path even when a matching snapshot
	// exists (debugging switch; mirrors `xcode analyze --no-snapshot`).
	DisableSnapshot bool
	// Scheme is copied onto Report.Build.Scheme; the SLF-parsed Title stays.
	Scheme string
	// Command is copied onto Report.Build.Command.
	Command string
	// Partial marks a later build's data in the DerivedData; it skips its build.db, and the manifest unless it is the log's own.
	Partial PartialReason
	// FallbackPartial applies as Partial when the log names no plan and the newest one stands in.
	FallbackPartial PartialReason
}

// Run composes ReadReport → JoinManifest (best-effort) → Classify (best-effort)
// → AttachDiagnostics (opts-gated) into a single call shared by the `xcode
// analyze` CLI and the wrapper / wrapperless sidecar hooks. Honors ctx.Done()
// between stages. Non-fatal errors from the manifest / classifier stages come
// back through the returned Warnings slice so hooks can surface them to a
// debug logger and the CLI can still print its stderr fallback strings
// without changing user-visible output.
func Run(ctx context.Context, logPath string, opts RunOptions) (Report, []error, error) {
	if logPath == "" {
		return Report{}, nil, errors.New("buildanalyzer.Run: logPath is required")
	}

	if err := ctx.Err(); err != nil {
		return Report{}, nil, fmt.Errorf("buildanalyzer.Run: %w", err)
	}

	report, err := ReadReport(logPath)
	if err != nil {
		return Report{}, nil, fmt.Errorf("read report %s: %w", logPath, err)
	}

	report.Build.Scheme = opts.Scheme
	report.Build.Command = opts.Command

	derivedData := opts.DerivedDataPath
	if derivedData == "" {
		derivedData = DerivedDataFromLogPath(logPath)
	}

	manifest := opts.ExplicitManifest
	if manifest == "" {
		manifest = buildDescriptionManifest(derivedData, report.Build.BuildDescriptionHash)
	}

	// A partial Report skips the DerivedData's build.db, which every plan shares; plans are content-addressed, so the log's own still joins.
	var joinManifest bool
	switch {
	case manifest != "": // the log's own plan, or the caller's
		report.Partial, joinManifest = opts.Partial, true
	case report.Build.BuildDescriptionHash != "" && hasBuildData(derivedData): // the log's plan is gone
		report.Partial = PartialBuildPlanMissing
	default: // the newest plan stands in
		report.Partial = cmp.Or(opts.Partial, opts.FallbackPartial)
		joinManifest = report.Partial == ""
	}

	warnings, err := joinBuildData(ctx, &report, derivedData, manifest, joinManifest, opts)
	if err != nil {
		return report, warnings, err
	}

	mode := opts.DiagMode
	if mode == "" {
		mode = DiagModeAuto
	}

	AttachDiagnostics(&report, derivedData, mode)

	return report, warnings, nil
}

// Private — stage wrappers that mirror the CLI's soft-fail semantics without
// taking a stderr writer. Both return nil on happy-path or no-source-available;
// errors flow back as warnings the caller can log or format.

func joinBuildData(ctx context.Context, report *Report, derivedData, manifest string, joinManifest bool, opts RunOptions) ([]error, error) {
	var warnings []error

	if err := ctx.Err(); err != nil {
		return warnings, fmt.Errorf("buildanalyzer.Run: %w", err)
	}

	var manifestJoined, buildDBJoined bool

	if joinManifest {
		var warn error
		if manifestJoined, warn = joinManifestStage(report, derivedData, manifest); warn != nil {
			warnings = append(warnings, warn)
		}
	}

	if err := ctx.Err(); err != nil {
		return warnings, fmt.Errorf("buildanalyzer.Run: %w", err)
	}

	if report.Partial == "" || opts.ExplicitBuildDB != "" {
		var warn error
		if buildDBJoined, warn = classifyStage(report, derivedData, opts); warn != nil { //nolint:contextcheck // ReadBuildDB owns its own 30s timeout
			warnings = append(warnings, warn)
		}
	}

	if err := ctx.Err(); err != nil {
		return warnings, fmt.Errorf("buildanalyzer.Run: %w", err)
	}

	if !manifestJoined {
		report.Unjoined = append(report.Unjoined, "manifest")
	}
	if !buildDBJoined {
		report.Unjoined = append(report.Unjoined, "build.db")
	}

	return warnings, nil
}

func joinManifestStage(report *Report, derivedData, explicit string) (bool, error) {
	path, err := resolveManifestPath(explicit, derivedData)
	if err != nil {
		return false, err
	}

	if path == "" {
		return false, nil
	}

	manifest, err := ReadManifest(path)
	if err != nil {
		return false, fmt.Errorf("manifest.json read failed: %w", err)
	}

	JoinManifest(report, manifest)

	return true, nil
}

func classifyStage(report *Report, derivedData string, opts RunOptions) (bool, error) {
	livePath, err := resolveBuildDBPath(opts.ExplicitBuildDB, derivedData)
	if err != nil {
		return false, err
	}

	currentPath, priorPath := pickClassifySources(report, livePath, opts, derivedData)
	if currentPath == "" {
		return false, nil
	}

	snap, err := ReadSnapshotPair(currentPath, priorPath)
	if err != nil {
		if priorPath != "" && snap.Rules != nil {
			Classify(report, snap)

			return true, fmt.Errorf("prior snapshot read failed: %w", err)
		}

		return false, fmt.Errorf("build.db read failed: %w", err)
	}

	Classify(report, snap)

	return true, nil
}

// pickClassifySources mirrors cmd/xcode/analyze.go's precedence logic. Explicit
// --build-db / empty derived-data / DisableSnapshot short-circuits to the live
// DB. Otherwise, the snapshot store wins.
func pickClassifySources(report *Report, livePath string, opts RunOptions, derivedData string) (string, string) {
	if opts.ExplicitBuildDB != "" || opts.DisableSnapshot || derivedData == "" {
		return livePath, ""
	}

	buildHex, err := resolveBuildHexForLog(derivedData)
	if err != nil || buildHex == "" {
		return livePath, ""
	}

	storeRoot := opts.SnapshotStoreRoot
	if storeRoot == "" {
		storeRoot = DefaultSnapshotRoot()
	}

	current, prior, ok := PickSnapshotForLog(storeRoot, buildHex, report.Build.FinishedAt)
	if !ok {
		return livePath, ""
	}

	return current.Path, prior.Path
}

func resolveManifestPath(explicit, derivedData string) (string, error) {
	if explicit != "" {
		return filepath.Clean(explicit), nil
	}

	if derivedData == "" {
		return "", nil
	}

	path, err := LocateManifest(derivedData)
	if err != nil {
		return "", fmt.Errorf("locate manifest.json under %s: %w", derivedData, err)
	}

	return path, nil
}

func resolveBuildDBPath(explicit, derivedData string) (string, error) {
	if explicit != "" {
		return filepath.Clean(explicit), nil
	}

	if derivedData == "" {
		return "", nil
	}

	path, err := LocateBuildDB(derivedData)
	if err != nil {
		return "", fmt.Errorf("locate build.db under %s: %w", derivedData, err)
	}

	return path, nil
}

func resolveBuildHexForLog(derivedData string) (string, error) {
	manifest, err := LocateManifest(derivedData)
	if err != nil {
		return "", fmt.Errorf("locate manifest for build-hex: %w", err)
	}

	if manifest == "" {
		return "", nil
	}

	dir := filepath.Dir(manifest)
	base := filepath.Base(dir)

	return strings.TrimSuffix(base, ".xcbuilddata"), nil
}

// DerivedDataFromLogPath climbs `<DD>/Logs/Build/UUID.xcactivitylog` down to
// `<DD>`. Returns "" when the input shape does not match — callers then run
// log-only with no manifest / DB stages.
func DerivedDataFromLogPath(logPath string) string {
	if logPath == "" {
		return ""
	}

	parent := filepath.Dir(logPath)
	if filepath.Base(parent) != "Build" {
		return ""
	}

	logsDir := filepath.Dir(parent)
	if filepath.Base(logsDir) != "Logs" {
		return ""
	}

	return filepath.Dir(logsDir)
}
