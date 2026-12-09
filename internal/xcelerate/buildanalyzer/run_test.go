//go:build unit

package buildanalyzer_test

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcactivitylog/slf/slftest"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/prefixmap"
)

const (
	// runStart and runFinish bracket the fixture log's build, in CF absolute seconds.
	runStart  = 812533954.0
	runFinish = runStart + 2

	ownPlan    = "aa9ccd877f32332a658e475ae8d30b1c"
	newestPlan = "ffffffffffffffffffffffffffffffff"
)

func TestRun_JoinsTheLogsBuildAndNormalizesIt(t *testing.T) {
	for name, timeout := range map[string]time.Duration{"no deadline": 0, "a deadline": time.Minute} {
		t.Run(name, func(t *testing.T) {
			fx := newRunFixture(t, true)
			ctx := t.Context()
			if timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, timeout)
				defer cancel()
			}

			assertJoinedAndNormalized(ctx, t, fx)
		})
	}
}

func assertJoinedAndNormalized(ctx context.Context, t *testing.T, fx runFixture) {
	t.Helper()

	report, warnings, err := buildanalyzer.Run(ctx, fx.log, buildanalyzer.RunOptions{
		Roots:   prefixmap.Roots{Home: filepath.Dir(fx.dd)},
		Scheme:  "App",
		Command: "build [App / Debug]",
	})

	require.NoError(t, err)
	assert.Empty(t, warnings)
	assert.Empty(t, report.Partial)
	assert.Empty(t, report.Unjoined)
	assert.Equal(t, buildanalyzer.Prior{Status: buildanalyzer.PriorNone}, report.Prior)
	assert.Equal(t, "App", report.Build.Scheme)
	assert.Equal(t, "build [App / Debug]", report.Build.Command)
	assert.Equal(t, prefixmap.HomeName+"/"+filepath.Base(fx.dd), report.Build.DerivedDataPath)
	assert.Equal(t, ownPlan, report.Build.PlanHash)
	assert.Equal(t, map[string]buildanalyzer.ExecutionReason{
		"CreateBuildDescription":                                    "",
		"SwiftCompile A.swift (in target 'App' from project 'App')": "",
		"Own":     buildanalyzer.ReasonRanUnlogged,
		"OwnLink": buildanalyzer.ReasonSkippedUpToDate,
	}, reasons(report))
	assert.Equal(t, []buildanalyzer.InputFile{{Path: prefixmap.ProjectName + "/A.swift", Readers: 1, Missing: true}}, report.InputFiles)

	body, err := json.Marshal(report)
	require.NoError(t, err)
	assert.NotContains(t, string(body), `"partial"`)
	assert.NotContains(t, string(body), `"unjoined"`)
	assert.Contains(t, string(body), `"prior":{"status":"none"}`)
	assert.NotContains(t, string(body), filepath.Dir(fx.dd))
}

func TestRun_ThePlanAndThePairingDecideTheJoins(t *testing.T) {
	const (
		missing  = buildanalyzer.PartialBuildPlanMissing
		newer    = buildanalyzer.PartialNewerBuildData
		unpaired = buildanalyzer.PartialBuildDBUnpaired
	)

	all := []string{"manifest", "build.db", "inputFiles"}
	planOnly := []string{"build.db", "inputFiles"}

	tests := []struct {
		name         string
		unnamed      bool
		noOwnPlan    bool
		newestAge    time.Duration
		dbAge        time.Duration
		edit         func(t *testing.T, fx runFixture)
		outsideDD    bool
		wantPartial  buildanalyzer.PartialReason
		wantPlan     string
		wantUnjoined []string
	}{
		{name: "the log's own plan, though another is newer", wantPlan: "Own"},
		{
			name: "the log's own plan, though a later build used it", wantPlan: "Own",
			edit: func(t *testing.T, fx runFixture) {
				t.Helper()
				later := cfTime(runFinish).Add(5 * time.Second)
				require.NoError(t, os.Chtimes(filepath.Dir(planManifest(fx.dd, ownPlan)), later, later))
			},
		},
		{name: "the log's own plan is gone", noOwnPlan: true, wantPartial: missing, wantUnjoined: all},
		{name: "no plan named, the newest stands in", unnamed: true, wantPlan: "Newest"},
		{name: "no plan named, the newest used within the slack after the build", unnamed: true, newestAge: 900 * time.Millisecond, wantPlan: "Newest"},
		{name: "no plan named, a later build used the newest", unnamed: true, newestAge: 2 * time.Second, wantPartial: newer, wantUnjoined: all},
		{name: "no plan named, the newest used within the slack before the build", unnamed: true, newestAge: -2900 * time.Millisecond, wantPlan: "Newest"},
		{name: "no plan named, the newest last used before the build", unnamed: true, newestAge: -3100 * time.Millisecond, wantPartial: missing, wantUnjoined: all},
		{name: "build.db written within the slack after the build", dbAge: 900 * time.Millisecond, wantPlan: "Own"},
		{name: "build.db written by a later build", dbAge: 2 * time.Second, wantPartial: newer, wantPlan: "Own", wantUnjoined: planOnly},
		{name: "build.db written within the slack before the build", dbAge: -2500 * time.Millisecond, wantPlan: "Own"},
		{name: "build.db not written since the build started", dbAge: -4 * time.Second, wantPartial: unpaired, wantPlan: "Own", wantUnjoined: planOnly},
		{
			name: "build.db mid-write", wantPartial: buildanalyzer.PartialBuildDBInFlux, wantPlan: "Own", wantUnjoined: planOnly,
			edit: func(t *testing.T, fx runFixture) {
				t.Helper()
				require.NoError(t, os.WriteFile(fx.db+"-journal", []byte("x"), 0o600))
			},
		},
		{
			name: "build.db of another schema", wantPartial: buildanalyzer.PartialBuildDBUnsupportedSchema, wantPlan: "Own", wantUnjoined: planOnly,
			edit: func(t *testing.T, fx runFixture) {
				t.Helper()
				require.NoError(t, os.Remove(fx.db))
				writeRunBuildDB(t, fx.db, 16, 2, ownRows(fx, 42, nil))
			},
		},
		{
			name: "build.db not a database", wantPartial: buildanalyzer.PartialBuildDBUnreadable, wantPlan: "Own", wantUnjoined: planOnly,
			edit: func(t *testing.T, fx runFixture) {
				t.Helper()
				require.NoError(t, os.WriteFile(fx.db, []byte("not a sqlite file"), 0o600))
			},
		},
		{
			name: "no build.db", wantPartial: buildanalyzer.PartialBuildDBMissing, wantPlan: "Own", wantUnjoined: planOnly,
			edit: func(t *testing.T, fx runFixture) {
				t.Helper()
				require.NoError(t, os.Remove(fx.db))
			},
		},
		{
			name: "the plan's manifest unreadable", wantPartial: buildanalyzer.PartialBuildPlanUnreadable, wantUnjoined: all,
			edit: func(t *testing.T, fx runFixture) {
				t.Helper()
				require.NoError(t, os.WriteFile(planManifest(fx.dd, ownPlan), []byte("{"), 0o600))
			},
		},
		{name: "the log outside a DerivedData", outsideDD: true, wantPartial: missing, wantUnjoined: all},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fx := newRunFixture(t, !tc.unnamed)
			if tc.noOwnPlan {
				require.NoError(t, os.RemoveAll(filepath.Dir(planManifest(fx.dd, ownPlan))))
			}
			// By default the newest plan was used as the build started.
			writePlan(t, fx.dd, newestPlan, "Newest", cfTime(runFinish).Add(cmp.Or(tc.newestAge, -1500*time.Millisecond)))
			stampRunBuildDB(t, fx.db, tc.dbAge)
			if tc.edit != nil {
				tc.edit(t, fx)
			}

			logPath := fx.log
			if tc.outsideDD {
				logPath = filepath.Join(t.TempDir(), "build.xcactivitylog")
				require.NoError(t, os.Rename(fx.log, logPath))
			}

			report, warnings, err := buildanalyzer.Run(t.Context(), logPath, buildanalyzer.RunOptions{})
			require.NoError(t, err)

			assert.Equal(t, tc.wantPartial, report.Partial)
			assert.Equal(t, tc.wantUnjoined, report.Unjoined)
			assert.Equal(t, joinedPlan(tc.wantPlan), planned(report))
			assert.Equal(t, map[string]string{"": "", "Own": ownPlan, "Newest": newestPlan}[tc.wantPlan], report.Build.PlanHash)
			if tc.wantUnjoined == nil {
				assert.Empty(t, warnings)
			} else {
				assert.Len(t, warnings, 1, "a warning says why")
			}

			classified := tc.wantPlan != "" && tc.wantPartial == ""
			for _, task := range report.Tasks {
				assert.Equal(t, classified && task.ManifestKey != "", task.ExecutionReason != "", task.Key)
			}
			assert.Equal(t, classified, report.InputFiles != nil)
		})
	}
}

func TestRun_ThePriorStatus(t *testing.T) {
	tests := []struct {
		name string
		// prior writes the prior build.db, returning its path; nil gives none.
		prior             func(t *testing.T, fx runFixture) string
		wantStatus        buildanalyzer.PriorStatus
		wantDetail        string
		wantPartial       buildanalyzer.PartialReason
		wantSigChanged    bool
		wantBuildDBJoined bool
		wantWarnings      int
	}{
		{name: "none given", wantStatus: buildanalyzer.PriorNone, wantBuildDBJoined: true},
		{
			name: "the build.db the build started from", wantStatus: buildanalyzer.PriorJoined, wantSigChanged: true, wantBuildDBJoined: true,
			prior: func(t *testing.T, fx runFixture) string {
				t.Helper()

				return writePrior(t, 1, ownRows(fx, 41, nil))
			},
		},
		{
			name: "an iteration not the one before", wantStatus: buildanalyzer.PriorNotPreceding, wantBuildDBJoined: true, wantWarnings: 1,
			wantDetail: "prior iteration 3 is not the one before build iteration 2",
			prior: func(t *testing.T, fx runFixture) string {
				t.Helper()

				return writePrior(t, 3, ownRows(fx, 41, nil))
			},
		},
		{
			name: "a kept row that differs", wantStatus: buildanalyzer.PriorNotPreceding, wantBuildDBJoined: true, wantWarnings: 1,
			wantDetail: "1 kept row differs from the prior's",
			prior: func(t *testing.T, fx runFixture) string {
				t.Helper()

				return writePrior(t, 1, ownRows(fx, 41, []byte{11}))
			},
		},
		{
			name: "unreadable", wantStatus: buildanalyzer.PriorUnreadable, wantBuildDBJoined: true, wantWarnings: 1,
			wantDetail: prefixmap.DerivedDataName + "/prior.db",
			prior: func(t *testing.T, fx runFixture) string {
				t.Helper()

				return filepath.Join(fx.dd, "prior.db")
			},
		},
		{
			name: "build.db unchanged since", wantStatus: buildanalyzer.PriorUnchanged, wantPartial: buildanalyzer.PartialBuildDBUnpaired, wantWarnings: 1,
			prior: func(t *testing.T, fx runFixture) string {
				t.Helper()
				path := filepath.Join(t.TempDir(), "prior.db")
				body, err := os.ReadFile(fx.db)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(path, body, 0o600))

				return path
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fx := newRunFixture(t, true)
			var opts buildanalyzer.RunOptions
			if tc.prior != nil {
				opts.PriorBuildDB = tc.prior(t, fx)
			}

			report, warnings, err := buildanalyzer.Run(t.Context(), fx.log, opts)
			require.NoError(t, err)

			assert.Equal(t, tc.wantStatus, report.Prior.Status)
			assert.Len(t, warnings, tc.wantWarnings)
			if tc.wantDetail == "" {
				assert.Empty(t, report.Prior.Detail)
			} else {
				assert.Contains(t, report.Prior.Detail, tc.wantDetail)
				assert.NotContains(t, report.Prior.Detail, fx.dd)
			}
			assert.Equal(t, tc.wantPartial, report.Partial)
			assert.Equal(t, tc.wantBuildDBJoined, !slices.Contains(report.Unjoined, "build.db"))

			own := taskByKey(t, report, "Own")
			assert.Equal(t, tc.wantSigChanged, own.SignatureChanged)
			assert.Equal(t, tc.wantBuildDBJoined, own.ExecutionReason != "")
		})
	}
}

func TestRun_AnUnreadableLogLeavesOnlyWhatTheHostKnows(t *testing.T) {
	fx := newRunFixture(t, true)
	notGzip := filepath.Join(paths.XcodeBuildLogsDir(fx.dd), "corrupt.xcactivitylog")
	require.NoError(t, os.WriteFile(notGzip, []byte("not gzip"), 0o600))

	tests := []struct {
		name    string
		logPath string
		roots   prefixmap.Roots
	}{
		{name: "missing", logPath: filepath.Join(paths.XcodeBuildLogsDir(fx.dd), "missing.xcactivitylog")},
		{name: "not gzip", logPath: notGzip},
		{name: "none found", roots: prefixmap.Roots{DerivedDataPath: fx.dd}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.roots.Home = filepath.Dir(fx.dd)

			report, warnings, err := buildanalyzer.Run(t.Context(), tc.logPath, buildanalyzer.RunOptions{Roots: tc.roots, PriorBuildDB: fx.db})
			require.NoError(t, err)

			assert.Equal(t, buildanalyzer.PartialLogUnreadable, report.Partial)
			assert.Equal(t, []string{"manifest", "build.db", "inputFiles"}, report.Unjoined)
			assert.Len(t, warnings, 1)
			assert.Equal(t, prefixmap.HomeName+"/"+filepath.Base(fx.dd), report.Build.DerivedDataPath)

			body, err := json.Marshal(report)
			require.NoError(t, err)
			assert.Contains(t, string(body), `"tasks":[]`)
			for _, absent := range []string{`"prior"`, `"startedAt"`, `"finishedAt"`, `"planHash"`} {
				assert.NotContains(t, string(body), absent)
			}
		})
	}
}

func TestRun_ThePriorIsNotReadForAnUnpairedBuildDB(t *testing.T) {
	for name, age := range map[string]time.Duration{"a later build's": 2 * time.Second, "not written since the build started": -4 * time.Second} {
		t.Run(name, func(t *testing.T) {
			fx := newRunFixture(t, true)
			stampRunBuildDB(t, fx.db, age)
			want, _, err := buildanalyzer.Run(t.Context(), fx.log, buildanalyzer.RunOptions{})
			require.NoError(t, err)

			same := filepath.Join(t.TempDir(), "same.db")
			body, err := os.ReadFile(fx.db)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(same, body, 0o600))

			for kind, prior := range map[string]string{"unreadable": filepath.Join(t.TempDir(), "prior.db"), "build.db itself": same} {
				report, warnings, err := buildanalyzer.Run(t.Context(), fx.log, buildanalyzer.RunOptions{PriorBuildDB: prior})
				require.NoError(t, err)

				assert.Equal(t, want.Partial, report.Partial, kind)
				assert.Zero(t, report.Prior, kind)
				assert.Len(t, warnings, 1, kind)
			}
		})
	}
}

func TestRun_AnUnreadablePlanStillNamesTheProject(t *testing.T) {
	fx := newRunFixture(t, true)
	require.NoError(t, os.WriteFile(planManifest(fx.dd, ownPlan), []byte("{"), 0o600))

	report, _, err := buildanalyzer.Run(t.Context(), fx.log, buildanalyzer.RunOptions{
		Command: "build -project " + filepath.Join(fx.project, "App.xcodeproj"),
	})

	require.NoError(t, err)
	assert.Equal(t, buildanalyzer.PartialBuildPlanUnreadable, report.Partial)
	assert.Empty(t, report.Build.PlanHash)
	assert.Equal(t, "build -project "+prefixmap.ProjectName+"/App.xcodeproj", report.Build.Command)
}

func TestRun_ARelativeLogPathNamesItsDerivedData(t *testing.T) {
	fx := newRunFixture(t, true)
	rel, err := filepath.Rel(fx.dd, fx.log)
	require.NoError(t, err)
	t.Chdir(fx.dd)

	report, _, err := buildanalyzer.Run(t.Context(), rel, buildanalyzer.RunOptions{Roots: prefixmap.Roots{Home: filepath.Dir(fx.dd)}})

	require.NoError(t, err)
	assert.Empty(t, report.Partial)
	assert.Equal(t, prefixmap.HomeName+"/"+filepath.Base(fx.dd), report.Build.DerivedDataPath)
}

func TestRun_AStepThatOverranLeavesTheReserve(t *testing.T) {
	fx := newRunFixture(t, true)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()

	// Opening a FIFO prior does not stop: it overruns the build.db stage and the stages' end, 4.5 s in.
	prior := filepath.Join(t.TempDir(), "prior.db")
	releaseFIFOAt(t, prior, deadline.Add(-250*time.Millisecond))

	report, warnings, err := buildanalyzer.Run(ctx, fx.log, buildanalyzer.RunOptions{PriorBuildDB: prior})

	require.NoError(t, err)
	assert.Equal(t, buildanalyzer.PartialBuildDBTimeout, report.Partial)
	assert.Equal(t, []string{"build.db", "inputFiles"}, report.Unjoined, "the input files stage starts past the stages' end")
	assert.NotEqual(t, buildanalyzer.PriorJoined, report.Prior.Status)
	assert.NotEmpty(t, warnings)
}

func TestRun_FailsWhenItsDeadlinePassesMidRun(t *testing.T) {
	fx := newRunFixture(t, true)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	deadline, _ := ctx.Deadline()

	logPath := filepath.Join(paths.XcodeBuildLogsDir(fx.dd), "fifo.xcactivitylog")
	releaseFIFOAt(t, logPath, deadline.Add(250*time.Millisecond))

	_, warnings, err := buildanalyzer.Run(ctx, logPath, buildanalyzer.RunOptions{})

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Len(t, warnings, 1)
}

func TestRun_FailsOnlyWhenCtxEnds(t *testing.T) {
	fx := newRunFixture(t, true)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, _, err := buildanalyzer.Run(ctx, fx.log, buildanalyzer.RunOptions{})

	require.ErrorIs(t, err, context.Canceled)
}

// Private — test helpers.

// runFixture is a DerivedData holding one build's log, its plan and build.db, and the project the
// plan's build request names.
type runFixture struct {
	dd, project, log, db string
}

// newRunFixture writes a build whose log names the plan when named; build.db, at iteration 2, ran Own
// this build and OwnLink the build before, and Own read the missing project file A.swift.
func newRunFixture(t *testing.T, named bool) runFixture {
	t.Helper()

	fx := runFixture{dd: t.TempDir(), project: t.TempDir()}

	writePlan(t, fx.dd, ownPlan, "Own", cfTime(runFinish).Add(-2*time.Minute))
	request := fmt.Sprintf(`{"containerPath": %q}`, filepath.Join(fx.project, "App.xcodeproj"))
	planDir := filepath.Dir(planManifest(fx.dd, ownPlan))
	info, err := os.Stat(planDir)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(planDir, paths.XcodeBuildRequestFileName), []byte(request), 0o600))
	require.NoError(t, os.Chtimes(planDir, info.ModTime(), info.ModTime()))

	tasks := []slftest.Section{{
		Title:     "Compile A",
		Signature: "SwiftCompile A.swift (in target 'App' from project 'App')",
		Started:   runStart,
		Stopped:   runStart + 1,
		UUID:      "ABABABAB-BBBB-CCCC-DDDD-EEEEEEEEEEEE",
	}}
	if named {
		tasks = append(tasks, slftest.CreateBuildDescription(ownPlan, runStart))
	}

	require.NoError(t, os.MkdirAll(paths.XcodeBuildLogsDir(fx.dd), 0o755))
	fx.log = filepath.Join(paths.XcodeBuildLogsDir(fx.dd), "build.xcactivitylog")
	require.NoError(t, os.WriteFile(fx.log, slftest.BuildLog(t, "Build App", runStart, runFinish, tasks), 0o600))

	fx.db = filepath.Join(paths.XcodeBuildDataDir(fx.dd), paths.XcodeBuildDBFileName)
	writeRunBuildDB(t, fx.db, 17, 2, ownRows(fx, 42, nil))
	stampRunBuildDB(t, fx.db, 0)

	return fx
}

// ownRows are the fixture build's rows: Own's at iteration 2 with signature ownSignature, and
// OwnLink's kept from iteration 1, its value linkValue when set.
func ownRows(fx runFixture, ownSignature int64, linkValue []byte) []runRow {
	source := "N" + filepath.Join(fx.project, "A.swift")

	return []runRow{
		{key: source, builtAt: 1, value: []byte{3}},
		{key: "COwn", builtAt: 2, signature: ownSignature, deps: []string{source}},
		{key: "COwnLink", builtAt: 1, signature: 7, value: linkValue},
	}
}

func writePrior(t *testing.T, iteration int64, rows []runRow) string {
	t.Helper()

	for i := range rows {
		rows[i].builtAt = min(rows[i].builtAt, iteration)
	}

	path := filepath.Join(t.TempDir(), "prior.db")
	writeRunBuildDB(t, path, 17, iteration, rows)

	return path
}

// stampRunBuildDB dates build.db age after the build finished, 10 ms before it when zero.
func stampRunBuildDB(t *testing.T, path string, age time.Duration) {
	t.Helper()

	at := cfTime(runFinish).Add(cmp.Or(age, -10*time.Millisecond))
	require.NoError(t, os.Chtimes(path, at, at))
}

// writePlan writes <dd>'s <hash>.xcbuilddata/manifest.json holding commands key and key+"Link",
// and dates the dir mtime.
func writePlan(t *testing.T, dd, hash, key string, mtime time.Time) {
	t.Helper()

	path := planManifest(dd, hash)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	body := fmt.Sprintf(`{"commands":{
		%[1]q:{"tool":"shell","description":"%[1]s task","outputs":["%[1]s.o"]},
		"%[1]sLink":{"tool":"linker","description":"%[1]s link","inputs":["%[1]s.o"]}}}`, key)
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	require.NoError(t, os.Chtimes(filepath.Dir(path), mtime, mtime))
}

func planManifest(dd, hash string) string {
	return filepath.Join(paths.XcodeBuildDataDir(dd), hash+paths.XcodeBuildDataDirSuffix, paths.XcodeBuildManifestFileName)
}

// runRow is a rule row; a nil value is a SuccessfulCommand's kind byte alone.
type runRow struct {
	key       string
	builtAt   int64
	signature int64
	value     []byte
	deps      []string
}

// writeRunBuildDB lays out llbuild's build.db schema at path, its rows computed when built.
func writeRunBuildDB(t *testing.T, path string, version, iteration int64, rows []runRow) {
	t.Helper()

	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	db, err := sql.Open("sqlite", "file:"+path)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.ExecContext(t.Context(), `
CREATE TABLE info (id INTEGER PRIMARY KEY, version INTEGER, client_version INTEGER, iteration INTEGER);
CREATE TABLE key_names (id INTEGER PRIMARY KEY, key STRING UNIQUE);
CREATE TABLE rule_results (key_id INTEGER PRIMARY KEY, value BLOB, signature INTEGER, built_at INTEGER, computed_at INTEGER, start REAL, end REAL, dependencies BLOB);`)
	require.NoError(t, err)

	_, err = db.ExecContext(t.Context(), "INSERT INTO info(id, version, client_version, iteration) VALUES (0, ?, 9, ?)", version, iteration)
	require.NoError(t, err)

	ids := make(map[string]int64, len(rows))
	for i, row := range rows {
		ids[row.key] = int64(i + 1)
	}

	for _, row := range rows {
		var deps []byte
		for _, dep := range row.deps {
			deps = binary.LittleEndian.AppendUint64(deps, uint64(ids[dep])<<2) //nolint:gosec // small positive id
		}

		value := row.value
		if value == nil {
			value = []byte{10}
		}

		_, err = db.ExecContext(t.Context(), "INSERT INTO key_names(id, key) VALUES (?, ?)", ids[row.key], row.key)
		require.NoError(t, err)
		_, err = db.ExecContext(t.Context(),
			"INSERT INTO rule_results(key_id, value, signature, built_at, computed_at, start, end, dependencies) VALUES (?, ?, ?, ?, ?, 0, 0, ?)",
			ids[row.key], value, row.signature, row.builtAt, row.builtAt, deps)
		require.NoError(t, err)
	}
}

// releaseFIFOAt makes path a FIFO, whose open for reading blocks until at, or the reader's open if
// later, when it is opened for writing and closed; the test's end stops the wait.
func releaseFIFOAt(t *testing.T, path string, at time.Time) {
	t.Helper()

	require.NoError(t, syscall.Mkfifo(path, 0o600))
	ctx := t.Context()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for wait := time.Until(at); ; wait = 10 * time.Millisecond {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}

			// ENXIO: no reader has the FIFO open yet.
			f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
			if err == nil {
				_ = f.Close()
			}
			if !errors.Is(err, syscall.ENXIO) {
				return
			}
		}
	}()
	t.Cleanup(func() { <-done })
}

func cfTime(abs float64) time.Time {
	return time.Unix(978307200, 0).UTC().Add(time.Duration(abs * float64(time.Second)))
}

func reasons(report buildanalyzer.Report) map[string]buildanalyzer.ExecutionReason {
	out := map[string]buildanalyzer.ExecutionReason{}
	for _, task := range report.Tasks {
		out[task.Key] = task.ExecutionReason
	}

	return out
}

func planned(report buildanalyzer.Report) []string {
	var keys []string
	for _, task := range report.Tasks {
		if task.Planned {
			keys = append(keys, task.Key)
		}
	}

	return keys
}

func joinedPlan(key string) []string {
	if key == "" {
		return nil
	}

	return []string{key, key + "Link"}
}

func taskByKey(t *testing.T, report buildanalyzer.Report, key string) buildanalyzer.Task {
	t.Helper()

	for _, task := range report.Tasks {
		if task.Key == key {
			return task
		}
	}

	return buildanalyzer.Task{}
}
