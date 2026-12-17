package buildanalyzer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/builddb"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/buildplan"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/prefixmap"
)

// RunOptions are what the host knows of the build beyond its log.
type RunOptions struct {
	// Roots are the host's; PlanRoots fills in the rest. Roots.DerivedDataPath is the DerivedData Run
	// reads; when empty, the one the log sits in.
	Roots prefixmap.Roots
	// HashBudget bounds the input file hashing, within half the input files stage; zero or less is 5 s.
	HashBudget time.Duration
	// Scheme and Command are copied onto Report.Build.
	Scheme  string
	Command string
	// MaskText rewrites each kept diagnostic's message and failed task's output, newlines normalized, before
	// the cut and NormalizePaths; nil keeps them.
	MaskText func(string) string
}

// PartialReason says why Run left build data out of a Report.
type PartialReason string

const (
	// PartialLogUnreadable — no log at the path, or not one Run could read; nothing else is joined.
	PartialLogUnreadable PartialReason = "log-unreadable"
	// PartialLogTimeout — reading the log ran out of time.
	PartialLogTimeout PartialReason = "log-timeout"
	// PartialLogLayoutUnsupported — the log's section tree did not decode, so it was read flat: no task status or diagnostics.
	PartialLogLayoutUnsupported PartialReason = "log-layout-unsupported"
	// PartialBuildPlanMissing — there is no DerivedData, or the plan the log names is not in it; or the
	// log names none and the DerivedData has none, the newest was last used before the build started,
	// or the log has no build times to tell by.
	PartialBuildPlanMissing PartialReason = "build-plan-missing"
	// PartialBuildPlanUnreadable — the plan's manifest.json could not be read; or XCBuildData could not
	// be listed, or the newest plan's dir stat'ed, for a reason other than not existing.
	PartialBuildPlanUnreadable PartialReason = "build-plan-unreadable"
	// PartialBuildPlanTimeout — reading the plan ran out of time.
	PartialBuildPlanTimeout PartialReason = "build-plan-timeout"
	// PartialNewerBuildData — a later build wrote build.db, or used the newest plan standing in for an unnamed one.
	PartialNewerBuildData PartialReason = "newer-build-data"
	// PartialBuildDBMissing — the DerivedData has no build.db.
	PartialBuildDBMissing PartialReason = "build-db-missing"
	// PartialBuildDBUnpaired — the build did not write build.db since it started, or the log has no
	// build times to tell by.
	PartialBuildDBUnpaired PartialReason = "build-db-unpaired"
	// PartialBuildDBInFlux — builddb.ErrInFlux: a build is writing build.db, or one, maybe the log's own,
	// stopped mid-write.
	PartialBuildDBInFlux PartialReason = "build-db-in-flux"
	// PartialBuildDBUnsupportedSchema — builddb.ErrUnsupportedSchema.
	PartialBuildDBUnsupportedSchema PartialReason = "build-db-unsupported-schema"
	// PartialBuildDBUnreadable — build.db could not be read for another reason.
	PartialBuildDBUnreadable PartialReason = "build-db-unreadable"
	// PartialBuildDBTimeout — reading build.db, or classifying, ran out of time.
	PartialBuildDBTimeout PartialReason = "build-db-timeout"
	// PartialInputFilesTimeout — listing the input files ran out of time.
	PartialInputFilesTimeout PartialReason = "input-files-timeout"
)

// Run reads the log at logPath, joins the plan it names and the build.db its build left, lists the
// plan's input files and normalizes the report's paths. A stage that fails or runs out of its share
// of ctx's deadline makes the report partial and skips the stages that need it: Partial names the
// first, Unjoined what was left out, and a warning says why. A log read flat has no task status,
// diagnostics, output or llbuild keys, and its Partial hides a later stage's. Run fails only when
// ctx has ended before NormalizePaths, which, last, may finish past ctx's deadline.
// The warnings are for the host's log, not for upload: their host paths are not normalized.
func Run(ctx context.Context, logPath string, opts RunOptions) (Report, []error, error) {
	if err := ctx.Err(); err != nil {
		return Report{}, nil, fmt.Errorf("buildanalyzer.Run: %w", err)
	}

	r := newRunner(ctx, opts)
	if logPath != "" {
		if abs, err := filepath.Abs(logPath); err == nil {
			logPath = abs
		}
	}

	roots := opts.Roots
	roots.DerivedDataPath = cmp.Or(roots.DerivedDataPath, paths.DerivedDataFromManifestPath(logPath))

	logRead := r.readLog(ctx, logPath)
	plan, planned := r.joinPlan(ctx, roots.DerivedDataPath, logRead)
	snap, paired := r.joinBuildDB(ctx, roots.DerivedDataPath, planned)
	roots = PlanRoots(plan.path, roots)
	r.listInputFiles(ctx, snap, plan, roots, paired)

	if err := ctx.Err(); err != nil {
		return Report{}, r.warnings, fmt.Errorf("buildanalyzer.Run: %w", err)
	}

	build := &r.report.Build
	build.Scheme, build.Command, build.DerivedDataPath = opts.Scheme, opts.Command, roots.DerivedDataPath
	r.report.Unjoined = r.unjoined()
	r.report.NormalizePaths(roots)

	return r.report, r.warnings, nil
}

// Private — run stages

// runReserve is the percent of the run's time no stage gets, left for a step no stage deadline stops
// that overran the stages' end, and for the report's assembly.
const runReserve = 10

// Each stage's share of the stages' time, in percent, counted from its start; no stage runs past the
// stages' end, so one that overran shortens the ones after it.
const (
	logShare        = 20
	planShare       = 10
	buildDBShare    = 30
	inputFilesShare = 40
)

// pairingSlack covers a build.db or plan write landing just after the log's end, and whole-second mtimes.
const pairingSlack = time.Second

const (
	unjoinedDiagnostics = "diagnostics"
	unjoinedManifest    = "manifest"
	unjoinedBuildDB     = "build.db"
	unjoinedInputFiles  = "inputFiles"
)

type runner struct {
	// budget is the stages' time, and end when it runs out; zero when the run has no deadline.
	budget time.Duration
	end    time.Time
	opts   RunOptions

	report   Report
	warnings []error

	diagnosticsJoined, manifestJoined, buildDBJoined, inputFilesJoined bool
}

type buildPlan struct {
	path     string
	manifest buildplan.Manifest
}

func newRunner(ctx context.Context, opts RunOptions) *runner {
	r := &runner{opts: opts}
	if deadline, ok := ctx.Deadline(); ok {
		total := time.Until(deadline)
		reserve := total / 100 * runReserve
		r.budget, r.end = total-reserve, deadline.Add(-reserve)
	}

	return r
}

func (r *runner) stage(ctx context.Context, share int64) (context.Context, context.CancelFunc) {
	if r.end.IsZero() {
		return context.WithCancel(ctx)
	}

	deadline := time.Now().Add(r.budget / 100 * time.Duration(share))
	if deadline.After(r.end) {
		deadline = r.end
	}

	return context.WithDeadline(ctx, deadline)
}

func (r *runner) degrade(reason PartialReason, err error) {
	r.report.Partial = cmp.Or(r.report.Partial, reason)
	r.warnings = append(r.warnings, err)
}

func (r *runner) readLog(ctx context.Context, logPath string) bool {
	ctx, cancel := r.stage(ctx, logShare)
	defer cancel()

	report, flat, err := readReport(ctx, logPath, r.opts.MaskText)
	if err != nil {
		r.report.Tasks = []Task{}
		r.degrade(stageReason(err, PartialLogUnreadable, PartialLogTimeout), err)

		return false
	}

	r.report = report
	if flat != nil {
		r.degrade(PartialLogLayoutUnsupported, fmt.Errorf("read the log flat, without its nesting: %w", flat))
	} else {
		r.diagnosticsJoined = true
	}

	return true
}

// joinPlan returns the plan's path, though its manifest is not joined, when it is the build's.
func (r *runner) joinPlan(ctx context.Context, derivedData string, logRead bool) (buildPlan, bool) {
	if !logRead {
		return buildPlan{}, false
	}

	ctx, cancel := r.stage(ctx, planShare)
	defer cancel()

	path, reason, err := locatePlan(derivedData, r.report.Build)
	if reason != "" {
		r.degrade(reason, err)

		return buildPlan{}, false
	}

	manifest, err := buildplan.ReadManifest(ctx, path)
	if err != nil {
		r.degrade(stageReason(err, PartialBuildPlanUnreadable, PartialBuildPlanTimeout), err)

		return buildPlan{path: path}, false
	}

	JoinManifest(&r.report, manifest)
	r.report.Build.PlanHash = strings.TrimSuffix(filepath.Base(filepath.Dir(path)), paths.XcodeBuildDataDirSuffix)
	r.manifestJoined = true

	return buildPlan{path: path, manifest: manifest}, true
}

// locatePlan returns the plan the log names, else the newest when the build used it; with a reason,
// the error says why it returned none.
func locatePlan(derivedData string, build BuildMeta) (string, PartialReason, error) {
	if derivedData == "" {
		return "", PartialBuildPlanMissing, errors.New("no DerivedData: the log is in none and none was given")
	}

	if build.BuildDescriptionHash != "" {
		path, err := buildplan.ManifestFor(derivedData, build.BuildDescriptionHash)
		switch {
		case err != nil:
			return "", PartialBuildPlanUnreadable, fmt.Errorf("the log's plan: %w", err)
		case path == "":
			return "", PartialBuildPlanMissing, fmt.Errorf("the log's plan %s is not in %s", build.BuildDescriptionHash, paths.XcodeBuildDataDir(derivedData))
		}

		return path, "", nil
	}

	if build.StartedAt.IsZero() || build.FinishedAt.IsZero() {
		return "", PartialBuildPlanMissing, errors.New("the log names no plan, nor has the build times to date the newest by")
	}

	path, err := buildplan.Locate(derivedData)
	switch {
	case err != nil:
		return "", PartialBuildPlanUnreadable, fmt.Errorf("the newest plan: %w", err)
	case path == "":
		return "", PartialBuildPlanMissing, fmt.Errorf("the log names no plan, and %s has none", paths.XcodeBuildDataDir(derivedData))
	}

	if reason, err := pairPlan(filepath.Dir(path), build); reason != "" {
		return "", reason, err
	}

	return path, "", nil
}

// pairPlan returns why the newest plan, in dir, is not the one the log's build used.
func pairPlan(dir string, build BuildMeta) (PartialReason, error) {
	info, err := os.Stat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return PartialBuildPlanMissing, fmt.Errorf("stat %s: %w", dir, err)
	case err != nil:
		return PartialBuildPlanUnreadable, fmt.Errorf("stat %s: %w", dir, err)
	}

	// A build touches the plan it uses, even one held in memory, as it starts.
	switch used := info.ModTime(); {
	case used.After(build.FinishedAt.Add(pairingSlack)):
		return PartialNewerBuildData, fmt.Errorf("the newest plan %s was last used at %s, after the build finished at %s", dir, stamp(used), stamp(build.FinishedAt))
	case used.Before(build.StartedAt.Add(-pairingSlack)):
		return PartialBuildPlanMissing, fmt.Errorf("the newest plan %s was last used at %s, before the build started at %s", dir, stamp(used), stamp(build.StartedAt))
	}

	return "", nil
}

// joinBuildDB classifies the report against build.db, returning it when it is the build's own.
func (r *runner) joinBuildDB(ctx context.Context, derivedData string, planned bool) (builddb.Snapshot, bool) {
	if !planned {
		return builddb.Snapshot{}, false
	}

	ctx, cancel := r.stage(ctx, buildDBShare)
	defer cancel()

	path, err := builddb.Locate(derivedData)
	switch {
	case err != nil:
		r.degrade(PartialBuildDBUnreadable, err)

		return builddb.Snapshot{}, false
	case path == "":
		r.degrade(PartialBuildDBMissing, fmt.Errorf("no build.db in %s", paths.XcodeBuildDataDir(derivedData)))

		return builddb.Snapshot{}, false
	}

	snap, err := builddb.Read(ctx, path)
	if err != nil {
		r.degrade(buildDBReason(err), err)

		return builddb.Snapshot{}, false
	}

	// builddb.Read saw no write during the read, so a stat after it dates the rows read, or a later write.
	written, wal, err := builddb.WrittenAt(path)
	if err != nil {
		r.degrade(PartialBuildDBUnreadable, err)

		return builddb.Snapshot{}, false
	}

	if reason, err := pairBuildDB(written, wal, r.report.Build); reason != "" {
		r.degrade(reason, err)

		return builddb.Snapshot{}, false
	}

	r.classify(ctx, snap)

	return snap, true
}

func (r *runner) classify(ctx context.Context, snap builddb.Snapshot) {
	r.report.Build.Iteration = snap.Iteration
	if err := Classify(ctx, &r.report, snap); err != nil {
		r.degrade(PartialBuildDBTimeout, err)

		return
	}

	r.buildDBJoined = true
}

func (r *runner) listInputFiles(ctx context.Context, snap builddb.Snapshot, plan buildPlan, roots prefixmap.Roots, paired bool) {
	if !paired {
		return
	}

	ctx, cancel := r.stage(ctx, inputFilesShare)
	defer cancel()

	opts := InputFileOptions{Roots: roots, Container: buildplan.Container(plan.path)}
	opts.HashBudget = r.hashBudget(ctx)
	if err := ListInputFiles(ctx, &r.report, snap, plan.manifest, opts); err != nil {
		r.degrade(PartialInputFilesTimeout, err)

		return
	}

	r.inputFilesJoined = true
}

// hashBudget leaves the stage's second half for the rows: past HashBudget they stay, unhashed.
// ListInputFiles counts it from its call, right after.
func (r *runner) hashBudget(ctx context.Context) time.Duration {
	budget := r.opts.HashBudget
	if budget <= 0 {
		budget = defaultHashBudget
	}

	if deadline, ok := ctx.Deadline(); ok {
		budget = max(min(budget, time.Until(deadline)/2), time.Nanosecond)
	}

	return budget
}

func (r *runner) unjoined() []string {
	var out []string
	for _, part := range []struct {
		name   string
		joined bool
	}{
		{unjoinedDiagnostics, r.diagnosticsJoined},
		{unjoinedManifest, r.manifestJoined},
		{unjoinedBuildDB, r.buildDBJoined},
		{unjoinedInputFiles, r.inputFilesJoined},
	} {
		if !part.joined {
			out = append(out, part.name)
		}
	}

	return out
}

func stageReason(err error, failed, timedOut PartialReason) PartialReason {
	if ranOut(err) {
		return timedOut
	}

	return failed
}

func buildDBReason(err error) PartialReason {
	switch {
	case ranOut(err):
		return PartialBuildDBTimeout
	case errors.Is(err, builddb.ErrInFlux):
		return PartialBuildDBInFlux
	case errors.Is(err, builddb.ErrUnsupportedSchema):
		return PartialBuildDBUnsupportedSchema
	default:
		return PartialBuildDBUnreadable
	}
}

// ranOut reports whether err ends in a stage's deadline, a read's own, or ctx's cancel.
func ranOut(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// pairBuildDB returns why build.db is not the one the log's build left; a -wal can hold uncommitted frames, so it only dates a later write.
func pairBuildDB(written, wal time.Time, build BuildMeta) (PartialReason, error) {
	latest := written
	if wal.After(latest) {
		latest = wal
	}

	switch {
	case build.StartedAt.IsZero() || build.FinishedAt.IsZero():
		return PartialBuildDBUnpaired, errors.New("the log has no build times to pair build.db by")
	case latest.After(build.FinishedAt.Add(pairingSlack)):
		return PartialNewerBuildData, fmt.Errorf("build.db was written at %s, after the build finished at %s", stamp(latest), stamp(build.FinishedAt))
	case written.Before(build.StartedAt.Add(-pairingSlack)):
		// llbuild commits every build it runs, so this one stopped before reaching it.
		return PartialBuildDBUnpaired, fmt.Errorf("build.db was last written at %s, before the build started at %s", stamp(written), stamp(build.StartedAt))
	}

	return "", nil
}

func stamp(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}
