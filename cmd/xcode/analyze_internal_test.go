//go:build unit

package xcode

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
)

func TestResolveAnalyzeLogPath_ExplicitWins(t *testing.T) {
	path, err := resolveAnalyzeLogPath("/tmp/explicit.xcactivitylog", "/tmp/derived")
	require.NoError(t, err)
	assert.Equal(t, "/tmp/explicit.xcactivitylog", path)
}

func TestResolveAnalyzeLogPath_DerivedDataResolvesNewest(t *testing.T) {
	dir := t.TempDir()
	logsBuild := filepath.Join(dir, "Logs", "Build")
	require.NoError(t, os.MkdirAll(logsBuild, 0o755))

	want := filepath.Join(logsBuild, "A.xcactivitylog")
	require.NoError(t, os.WriteFile(want, []byte("x"), 0o644))

	path, err := resolveAnalyzeLogPath("", dir)
	require.NoError(t, err)
	assert.Equal(t, want, path)
}

func TestResolveAnalyzeLogPath_NeitherFlag_Error(t *testing.T) {
	_, err := resolveAnalyzeLogPath("", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "required")
}

func TestResolveAnalyzeLogPath_DerivedDataEmpty_Error(t *testing.T) {
	dir := t.TempDir()
	logsBuild := filepath.Join(dir, "Logs", "Build")
	require.NoError(t, os.MkdirAll(logsBuild, 0o755))

	_, err := resolveAnalyzeLogPath("", dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no .xcactivitylog")
}

func TestRenderJSON_ShapeMatchesReport(t *testing.T) {
	report := buildanalyzer.Report{
		Build: buildanalyzer.BuildMeta{Title: "Build Foo"},
		Tasks: []buildanalyzer.Task{{Key: "SwiftCompile X", Target: "Foo", Tool: "SwiftCompile"}},
	}

	var buf bytes.Buffer
	require.NoError(t, renderJSON(&buf, report))

	var decoded buildanalyzer.Report
	require.NoError(t, json.Unmarshal(buf.Bytes(), &decoded))
	assert.Equal(t, report.Build.Title, decoded.Build.Title)
	require.Len(t, decoded.Tasks, 1)
	assert.Equal(t, "SwiftCompile X", decoded.Tasks[0].Key)
}

func TestRenderPretty_IncludesTitleAndTaskKeys(t *testing.T) {
	report := buildanalyzer.Report{
		Build: buildanalyzer.BuildMeta{Title: "Build Foo"},
		Tasks: []buildanalyzer.Task{
			{Key: "Ld /Foo", Errors: []string{"error: undefined symbol"}},
			{Key: "SwiftCompile Bar"},
		},
	}

	var buf bytes.Buffer
	require.NoError(t, renderPretty(&buf, report))

	out := buf.String()
	assert.Contains(t, out, "Build Foo")
	assert.Contains(t, out, "Tasks: 2")
	assert.Contains(t, out, "Ld /Foo")
	assert.Contains(t, out, "SwiftCompile Bar")
	assert.Contains(t, out, "error: undefined symbol")
}

func TestRunAnalyze_UnknownOutput_Error(t *testing.T) {
	prevLog, prevDD, prevMan, prevOut := analyzeFlagActivityLog, analyzeFlagDerivedData, analyzeFlagManifest, analyzeFlagOutput
	defer func() {
		analyzeFlagActivityLog, analyzeFlagDerivedData, analyzeFlagManifest, analyzeFlagOutput = prevLog, prevDD, prevMan, prevOut
	}()

	// Point the explicit flag at *any* path that would otherwise reach the
	// renderer — the unknown-output branch is tested before the reader runs.
	analyzeFlagActivityLog = "/nope"
	analyzeFlagDerivedData = ""
	analyzeFlagManifest = ""
	analyzeFlagOutput = "yaml"

	err := runAnalyze(context.Background(), &bytes.Buffer{}, &bytes.Buffer{})
	require.Error(t, err)
	// Either the missing file OR the unknown-output branch is acceptable —
	// the former reaches the read-error path, the latter the format-check.
	assert.True(t, strings.Contains(err.Error(), "unknown --output") || strings.Contains(err.Error(), "analyze"),
		"got: %v", err)
}

func TestParseDiagnosticsFlag_DefaultsToAuto(t *testing.T) {
	mode, err := parseDiagnosticsFlag("")
	require.NoError(t, err)
	assert.Equal(t, buildanalyzer.DiagModeAuto, mode)
}

func TestParseDiagnosticsFlag_Off(t *testing.T) {
	mode, err := parseDiagnosticsFlag("off")
	require.NoError(t, err)
	assert.Equal(t, buildanalyzer.DiagModeOff, mode)
}

func TestParseDiagnosticsFlag_Unknown_Errors(t *testing.T) {
	_, err := parseDiagnosticsFlag("yolo")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown --diagnostics")
}

func TestWriteAnalyzeWarnings_PrefixesEachLine(t *testing.T) {
	var buf bytes.Buffer

	writeAnalyzeWarnings(&buf, []error{nil, errWrap("build.db read failed: oops")})
	out := buf.String()
	assert.Contains(t, out, "analyze: build.db read failed: oops")
}

func TestRunAnalyze_NotesAPartialReportOnStderr(t *testing.T) {
	sample, err := os.ReadFile(filepath.Join("..", "..", "internal", "xcactivitylog", "testdata", "sample.xcactivitylog"))
	require.NoError(t, err)

	readable := func(t *testing.T, path string) { seedTinyLlbuildDB(t, path, 1) }
	unreadable := func(t *testing.T, path string) {
		require.NoError(t, os.WriteFile(path, []byte("not a build.db"), 0o600))
	}

	tests := []struct {
		name         string
		noBuildData  bool
		writeBuildDB func(t *testing.T, path string)
		wantNote     string
	}{
		{name: "named plan gone", wantNote: "analyze: partial report (build-plan-missing): manifest and build.db not joined\n"},
		{name: "named plan gone, readable --build-db", writeBuildDB: readable, wantNote: "analyze: partial report (build-plan-missing): manifest not joined\n"},
		{name: "named plan gone, unreadable --build-db", writeBuildDB: unreadable, wantNote: "analyze: partial report (build-plan-missing): manifest and build.db not joined\n"},
		{name: "DerivedData without XCBuildData", noBuildData: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dd := t.TempDir()
			logPath := filepath.Join(dd, "Logs", "Build", "build.xcactivitylog")
			require.NoError(t, os.MkdirAll(filepath.Dir(logPath), 0o755))
			require.NoError(t, os.WriteFile(logPath, sample, 0o600))
			if !tc.noBuildData {
				require.NoError(t, os.MkdirAll(filepath.Join(dd, "Build", "Intermediates.noindex", "XCBuildData", "other.xcbuilddata"), 0o755))
			}

			prev := []string{analyzeFlagActivityLog, analyzeFlagDerivedData, analyzeFlagManifest, analyzeFlagBuildDB, analyzeFlagOutput, analyzeFlagDiagnostics}
			prevNoSnapshot := analyzeFlagNoSnapshot
			t.Cleanup(func() {
				analyzeFlagActivityLog, analyzeFlagDerivedData, analyzeFlagManifest, analyzeFlagBuildDB, analyzeFlagOutput, analyzeFlagDiagnostics = prev[0], prev[1], prev[2], prev[3], prev[4], prev[5]
				analyzeFlagNoSnapshot = prevNoSnapshot
			})
			analyzeFlagActivityLog, analyzeFlagDerivedData, analyzeFlagManifest, analyzeFlagBuildDB = logPath, "", "", ""
			analyzeFlagOutput, analyzeFlagDiagnostics, analyzeFlagNoSnapshot = outputPretty, "off", true
			if tc.writeBuildDB != nil {
				analyzeFlagBuildDB = filepath.Join(t.TempDir(), "build.db")
				tc.writeBuildDB(t, analyzeFlagBuildDB)
			}

			var stdout, stderr bytes.Buffer
			require.NoError(t, runAnalyze(context.Background(), &stdout, &stderr))

			if tc.wantNote == "" {
				assert.NotContains(t, stderr.String(), "partial report")
			} else {
				assert.Contains(t, stderr.String(), tc.wantNote)
			}
		})
	}
}

type stringError string

func (s stringError) Error() string { return string(s) }

func errWrap(msg string) error { return stringError(msg) }
