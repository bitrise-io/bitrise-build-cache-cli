//go:build unit

package buildanalyzer_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
)

func TestRun_HappyPath_LogOnly_NoManifestOrDB(t *testing.T) {
	const base = 812533954.0

	body := buildSynthLog(t, "Build RunHappy", base, base+2, []synthTask{{
		title:         "Compile Run",
		signature:     "SwiftCompile Run.swift (in target 'RunHappy' from project 'RunHappy')",
		started:       base,
		stopped:       base + 1,
		commandDetail: "swiftc Run.swift",
		uuid:          "AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE",
	}})
	path := writeSynthLog(t, "run-happy.xcactivitylog", body)

	report, warnings, err := buildanalyzer.Run(context.Background(), path, buildanalyzer.RunOptions{})
	require.NoError(t, err)
	assert.Empty(t, warnings, "log-only standalone path produces no warnings")
	require.Len(t, report.Tasks, 1)
	assert.Equal(t, "RunHappy", report.Tasks[0].Target)
}

func TestRun_LogOnlyDegrade_ManifestReadErrorIsWarning(t *testing.T) {
	const base = 812533954.0

	body := buildSynthLog(t, "Build Degrade", base, base+2, []synthTask{{
		title:         "Compile Degrade",
		signature:     "SwiftCompile D.swift (in target 'Degrade' from project 'Degrade')",
		started:       base,
		stopped:       base + 1,
		commandDetail: "swiftc D.swift",
		uuid:          "BBBBBBBB-BBBB-CCCC-DDDD-EEEEEEEEEEEE",
	}})
	path := writeSynthLog(t, "degrade.xcactivitylog", body)

	// Point ExplicitManifest at a file that does not exist: Run must NOT error.
	report, warnings, err := buildanalyzer.Run(context.Background(), path, buildanalyzer.RunOptions{
		ExplicitManifest: filepath.Join(t.TempDir(), "missing-manifest.json"),
		ExplicitBuildDB:  filepath.Join(t.TempDir(), "missing-build.db"),
	})
	require.NoError(t, err)
	require.Len(t, report.Tasks, 1, "log-only output is preserved")

	// Two warnings expected: manifest read + build.db read.
	require.GreaterOrEqual(t, len(warnings), 1, "manifest / db read failures land as warnings")
	for _, w := range warnings {
		assert.NotNil(t, w)
	}
}

func TestRun_CtxCancelBetweenStages_PropagatesError(t *testing.T) {
	const base = 812533954.0

	body := buildSynthLog(t, "Build CtxCancel", base, base+2, []synthTask{{
		title:         "Compile CtxCancel",
		signature:     "SwiftCompile C.swift (in target 'CtxCancel' from project 'CtxCancel')",
		started:       base,
		stopped:       base + 1,
		commandDetail: "swiftc C.swift",
		uuid:          "CCCCCCCC-BBBB-CCCC-DDDD-EEEEEEEEEEEE",
	}})
	path := writeSynthLog(t, "ctx-cancel.xcactivitylog", body)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, _, err := buildanalyzer.Run(ctx, path, buildanalyzer.RunOptions{})
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestRun_EmptyLogPathErrors(t *testing.T) {
	_, _, err := buildanalyzer.Run(context.Background(), "", buildanalyzer.RunOptions{})
	require.Error(t, err)
}

func TestRun_UnreadableLogErrors(t *testing.T) {
	_, _, err := buildanalyzer.Run(context.Background(), filepath.Join(t.TempDir(), "missing.xcactivitylog"), buildanalyzer.RunOptions{})
	require.Error(t, err)
}

func TestRun_PopulatesSchemeAndCommandFromOpts(t *testing.T) {
	const base = 812533954.0

	body := buildSynthLog(t, "Prepare packages", base, base+2, []synthTask{{
		title:         "Compile Scheme",
		signature:     "SwiftCompile S.swift (in target 'SchemeOpt' from project 'SchemeOpt')",
		started:       base,
		stopped:       base + 1,
		commandDetail: "swiftc S.swift",
		uuid:          "EEEEEEEE-BBBB-CCCC-DDDD-EEEEEEEEEEEE",
	}})
	path := writeSynthLog(t, "scheme-opts.xcactivitylog", body)

	tests := []struct {
		name        string
		opts        buildanalyzer.RunOptions
		wantScheme  string
		wantCommand string
	}{
		{
			name:        "scheme+command supplied overrides empty meta",
			opts:        buildanalyzer.RunOptions{Scheme: "MyScheme", Command: "build [MyScheme / Debug]"},
			wantScheme:  "MyScheme",
			wantCommand: "build [MyScheme / Debug]",
		},
		{
			name:        "scheme only",
			opts:        buildanalyzer.RunOptions{Scheme: "MyScheme"},
			wantScheme:  "MyScheme",
			wantCommand: "",
		},
		{
			name:        "command only",
			opts:        buildanalyzer.RunOptions{Command: "build"},
			wantScheme:  "",
			wantCommand: "build",
		},
		{
			name:        "neither set — fields stay empty, Title unchanged",
			opts:        buildanalyzer.RunOptions{},
			wantScheme:  "",
			wantCommand: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			report, _, err := buildanalyzer.Run(context.Background(), path, tc.opts)
			require.NoError(t, err)
			assert.Equal(t, tc.wantScheme, report.Build.Scheme, "scheme must mirror opts.Scheme")
			assert.Equal(t, tc.wantCommand, report.Build.Command, "command must mirror opts.Command")
			assert.Equal(t, "Prepare packages", report.Build.Title, "SLF-parsed Title stays untouched regardless of opts")
		})
	}
}

func TestRun_ClassifierBailIsWarning_NotFatal(t *testing.T) {
	const base = 812533954.0

	body := buildSynthLog(t, "Build ClassifyBail", base, base+2, []synthTask{{
		title:         "Compile C",
		signature:     "SwiftCompile C.swift (in target 'ClassifyBail' from project 'ClassifyBail')",
		started:       base,
		stopped:       base + 1,
		commandDetail: "swiftc C.swift",
		uuid:          "DDDDDDDD-BBBB-CCCC-DDDD-EEEEEEEEEEEE",
	}})
	path := writeSynthLog(t, "classify-bail.xcactivitylog", body)

	bogusDB := filepath.Join(t.TempDir(), "bogus.db")
	require.NoError(t, os.WriteFile(bogusDB, []byte("not a sqlite file"), 0o644))

	report, warnings, err := buildanalyzer.Run(context.Background(), path, buildanalyzer.RunOptions{
		ExplicitBuildDB: bogusDB,
		DisableSnapshot: true,
	})
	require.NoError(t, err)
	assert.Len(t, report.Tasks, 1)
	require.NotEmpty(t, warnings, "garbled build.db must warn, not fatal")
}

func TestRun_PlanAndPartialDecideTheJoins(t *testing.T) {
	const (
		base  = 812533954.0
		own   = "aa9ccd877f32332a658e475ae8d30b1c"
		newer = buildanalyzer.PartialNewerBuildData
		gone  = buildanalyzer.PartialBuildPlanMissing
	)

	type plan int
	const (
		matched plan = iota
		missing
		unnamed
	)

	tests := []struct {
		name             string
		plan             plan
		noDerivedData    bool
		noBuildData      bool
		explicitManifest bool
		explicitBuildDB  bool
		buildDBWriting   bool
		buildDBNotAfter  time.Duration
		partial          buildanalyzer.PartialReason
		fallbackPartial  buildanalyzer.PartialReason
		wantPartial      buildanalyzer.PartialReason
		wantJoined       string
		wantClassified   bool
	}{
		{name: "own plan", plan: matched, wantJoined: "Own", wantClassified: true},
		{name: "own plan ignores the fallback partial", plan: matched, fallbackPartial: newer, wantJoined: "Own", wantClassified: true},
		{name: "own plan, newer build data", plan: matched, partial: newer, wantPartial: newer, wantJoined: "Own"},
		{name: "own plan, newer build data and plan", plan: matched, partial: newer, fallbackPartial: newer, wantPartial: newer, wantJoined: "Own"},
		{name: "own plan, newer build data, explicit build.db", plan: matched, partial: newer, explicitBuildDB: true, wantPartial: newer, wantJoined: "Own", wantClassified: true},
		{name: "own plan missing", plan: missing, wantPartial: gone},
		{name: "own plan missing, newer plan", plan: missing, fallbackPartial: newer, wantPartial: gone},
		{name: "own plan missing, newer build data", plan: missing, partial: newer, wantPartial: gone},
		{name: "own plan missing, newer build data and plan", plan: missing, partial: newer, fallbackPartial: newer, wantPartial: gone},
		{name: "own plan missing, explicit build.db", plan: missing, explicitBuildDB: true, wantPartial: gone, wantClassified: true},
		{name: "own plan missing, explicit manifest", plan: missing, explicitManifest: true, wantJoined: "Own", wantClassified: true},
		{name: "unnamed plan", plan: unnamed, wantJoined: "Newest", wantClassified: true},
		{name: "unnamed plan, newer plan", plan: unnamed, fallbackPartial: newer, wantPartial: newer},
		{name: "unnamed plan, newer build data", plan: unnamed, partial: newer, wantPartial: newer},
		{name: "unnamed plan, newer build data and plan", plan: unnamed, partial: newer, fallbackPartial: newer, wantPartial: newer},
		{name: "unnamed plan, newer plan, explicit build.db", plan: unnamed, fallbackPartial: newer, explicitBuildDB: true, wantPartial: newer, wantClassified: true},
		{name: "own plan, build.db written past the bound", plan: matched, buildDBNotAfter: -time.Minute, wantPartial: newer, wantJoined: "Own"},
		{name: "own plan, build.db within the bound", plan: matched, buildDBNotAfter: time.Minute, wantJoined: "Own", wantClassified: true},
		{name: "own plan, build.db mid-write", plan: matched, buildDBWriting: true, wantPartial: newer, wantJoined: "Own"},
		{name: "unnamed plan, build.db mid-write", plan: unnamed, buildDBWriting: true, wantPartial: newer},
		{name: "named plan, DerivedData without XCBuildData", plan: missing, noBuildData: true},
		{name: "named plan, DerivedData without XCBuildData, explicit build.db", plan: missing, noBuildData: true, explicitBuildDB: true, wantClassified: true},
		{name: "named plan without DerivedData", plan: missing, noDerivedData: true, explicitBuildDB: true, wantClassified: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tasks := []synthTask{{
				title:         "Compile A",
				signature:     "SwiftCompile A.swift (in target 'App' from project 'App')",
				started:       base,
				stopped:       base + 1,
				commandDetail: "swiftc A.swift",
				uuid:          "ABABABAB-BBBB-CCCC-DDDD-EEEEEEEEEEEE",
			}}
			if tc.plan != unnamed {
				tasks = append(tasks, createBuildDescriptionTask(own, base))
			}
			path := writeSynthLog(t, "build.xcactivitylog", buildSynthLog(t, "Build App", base, base+2, tasks))

			dd := t.TempDir()
			now := time.Now()
			if !tc.noBuildData {
				if tc.plan != missing {
					writePlan(t, dd, own, "Own", now.Add(-time.Minute))
				}
				writePlan(t, dd, "ffffffffffffffffffffffffffffffff", "Newest", now)
				db := writeBuildDB(t, filepath.Join(dd, "Build", "Intermediates.noindex", "XCBuildData"))
				if tc.buildDBWriting {
					require.NoError(t, os.WriteFile(db+"-journal", []byte("x"), 0o644))
				}
			}

			opts := buildanalyzer.RunOptions{
				DerivedDataPath: dd,
				DisableSnapshot: true,
				Partial:         tc.partial,
				FallbackPartial: tc.fallbackPartial,
			}
			if tc.buildDBNotAfter != 0 {
				opts.BuildDBNotAfter = now.Add(tc.buildDBNotAfter)
			}
			if tc.noDerivedData {
				opts.DerivedDataPath = ""
			}
			if tc.explicitBuildDB {
				opts.ExplicitBuildDB = writeBuildDB(t, t.TempDir())
			}
			if tc.explicitManifest {
				elsewhere := t.TempDir()
				writePlan(t, elsewhere, own, "Own", now)
				opts.ExplicitManifest = filepath.Join(elsewhere, "Build", "Intermediates.noindex", "XCBuildData", own+".xcbuilddata", "manifest.json")
			}

			report, warnings, err := buildanalyzer.Run(context.Background(), path, opts)
			require.NoError(t, err)
			require.Empty(t, warnings)
			assert.Equal(t, tc.wantPartial, report.Partial)

			var joined []string
			for _, task := range report.Tasks {
				if task.Planned {
					joined = append(joined, task.Key)
				}
				assert.Equal(t, tc.wantClassified, task.ExecutionReason != "", task.Key)
			}
			var wantUnjoined []string
			if tc.wantJoined == "" {
				assert.Empty(t, joined)
				assert.Empty(t, report.Dependencies)
				wantUnjoined = append(wantUnjoined, "manifest")
			} else {
				assert.Equal(t, []string{tc.wantJoined, tc.wantJoined + "Link"}, joined)
				assert.NotEmpty(t, report.Dependencies)
			}
			if !tc.wantClassified {
				wantUnjoined = append(wantUnjoined, "build.db")
			}
			assert.Equal(t, wantUnjoined, report.Unjoined)

			body, err := json.Marshal(report)
			require.NoError(t, err)
			if tc.wantPartial == "" {
				assert.NotContains(t, string(body), `"partial"`)
			}
		})
	}
}

// writePlan writes <dd>'s <hash>.xcbuilddata/manifest.json holding commands key and key+"Link", stamped with mtime.
func writePlan(t *testing.T, dd, hash, key string, mtime time.Time) {
	t.Helper()

	dir := filepath.Join(dd, "Build", "Intermediates.noindex", "XCBuildData", hash+".xcbuilddata")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	manifest := filepath.Join(dir, "manifest.json")
	body := fmt.Sprintf(`{"commands":{
		%[1]q:{"tool":"shell","description":"%[1]s task","outputs":["%[1]s.o"]},
		"%[1]sLink":{"tool":"linker","description":"%[1]s link","inputs":["%[1]s.o"]}}}`, key)
	require.NoError(t, os.WriteFile(manifest, []byte(body), 0o644))
	require.NoError(t, os.Chtimes(manifest, mtime, mtime))
}

// writeBuildDB writes an llbuild build.db with no rules into dir, so Classify marks every task cold.
func writeBuildDB(t *testing.T, dir string) string {
	t.Helper()

	path := filepath.Join(dir, "build.db")
	db, err := sql.Open("sqlite", "file:"+path)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.ExecContext(context.Background(), `
CREATE TABLE info (id INTEGER PRIMARY KEY, version INTEGER, client_version INTEGER, iteration INTEGER);
CREATE TABLE key_names (id INTEGER PRIMARY KEY, key STRING UNIQUE);
CREATE TABLE rule_results (key_id INTEGER PRIMARY KEY, value BLOB, signature INTEGER, built_at INTEGER, computed_at INTEGER, start REAL, end REAL, dependencies BLOB);
INSERT INTO info(id, version, client_version, iteration) VALUES (0, 17, 9, 1);`)
	require.NoError(t, err)

	return path
}

func TestReport_PartialIsOmittedFromFullJSON(t *testing.T) {
	report := buildanalyzer.Report{Tasks: []buildanalyzer.Task{{Key: "k"}}}

	full, err := json.Marshal(report)
	require.NoError(t, err)
	assert.NotContains(t, string(full), `"partial"`)

	report.Partial = buildanalyzer.PartialNewerBuildData
	partial, err := json.Marshal(report)
	require.NoError(t, err)
	assert.Contains(t, string(partial), `"partial":"newer-build-data"`)
}
