//go:build unit

package buildanalyzer_test

import (
	"encoding/hex"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcactivitylog/slf/slftest"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/buildplan"
)

func TestReadReport_Synthesized(t *testing.T) {
	const (
		base = 812533954.0
		hash = "aa9ccd877f32332a658e475ae8d30b1c"
	)
	start := time.Unix(978307200+812533954, 0).UTC()

	path := slftest.WriteLog(t, "build.xcactivitylog", slftest.BuildLog(t, "Build CasProbe", base, base+10, []slftest.Section{
		slftest.CreateBuildDescription(hash, base),
		{
			Title:     "Compile Foo.swift",
			Signature: "SwiftCompile normal arm64 Foo.swift (in target 'CasProbe' from project 'CasProbe')",
			Started:   base + 1,
			Stopped:   base + 2.5,
		},
		{
			Title:     "Link Foo",
			Signature: "Ld /Foo.app/Foo normal arm64 (in target 'Foo' from project 'Foo')",
			Started:   base + 3,
			Stopped:   base + 4,
		},
	}))

	report, err := buildanalyzer.ReadReport(path, nil)
	require.NoError(t, err)

	assert.Equal(t, buildanalyzer.Report{
		Build: buildanalyzer.BuildMeta{
			Title:                "Build CasProbe",
			StartedAt:            start,
			FinishedAt:           start.Add(10 * time.Second),
			Duration:             10 * time.Second,
			BuildDescriptionHash: hash,
			TaskStatusKnown:      true,
		},
		Tasks: []buildanalyzer.Task{
			{Key: "CreateBuildDescription", Tool: "CreateBuildDescription", StartedAt: start, Ran: true},
			{
				Key:       "SwiftCompile normal arm64 Foo.swift (in target 'CasProbe' from project 'CasProbe')",
				Target:    "CasProbe",
				Tool:      "SwiftCompile",
				StartedAt: start.Add(time.Second),
				Duration:  1500 * time.Millisecond,
				Ran:       true,
			},
			{
				Key:       "Ld /Foo.app/Foo normal arm64 (in target 'Foo' from project 'Foo')",
				Target:    "Foo",
				Tool:      "Ld",
				StartedAt: start.Add(3 * time.Second),
				Duration:  time.Second,
				Ran:       true,
			},
		},
	}, report)
}

func TestReadReport_JoinsByTheSectionsLLBuildKey(t *testing.T) {
	const (
		base    = 812533954.0
		intents = "ExtractAppIntentsMetadata"
		row     = intents + " (in target 'Shared' from project 'TwoSDK')"
	)
	simulator, macos := twoSDKKeys(intents)
	keyed := func(key string) string { return hex.EncodeToString(append([]byte{0x00}, key...)) }
	path := slftest.WriteLog(t, "build.xcactivitylog", slftest.BuildLog(t, "Build TwoSDK", base, base+10, []slftest.Section{
		{Title: intents, Signature: row, Started: base + 1, Stopped: base + 2, XCBuildSignature: keyed(macos)},
		{Title: intents, Signature: row, Started: base + 3, Stopped: base + 4, XCBuildSignature: keyed(simulator)},
	}))

	report, err := buildanalyzer.ReadReport(path, nil)
	require.NoError(t, err)
	buildanalyzer.JoinManifest(&report, buildplan.Manifest{Commands: map[string]buildplan.Command{
		simulator: {Tool: "shell", Description: intents},
		macos:     {Tool: "shell", Description: intents},
	}})

	require.Len(t, report.Tasks, 2)
	assert.Equal(t, macos, report.Tasks[0].ManifestKey)
	assert.Equal(t, simulator, report.Tasks[1].ManifestKey)
}

// A per-file or file-less row names no key, so it takes the key scope of the batch or emit-module section holding it.
func TestReadReport_ASectionWithoutAKeyJoinsItsParentsScopesDriver(t *testing.T) {
	const (
		base    = 812533954.0
		clause  = " (in target 'Shared' from project 'TwoSDK')"
		batch   = `SwiftCompile normal arm64 Compiling\ Shared.swift /src/Shared.swift`
		emit    = `SwiftEmitModule normal arm64 Emitting\ module\ for\ Shared`
		perFile = "SwiftCompile normal arm64 /src/Shared.swift"
		noFile  = "SwiftCompile normal arm64"
	)
	keyed := func(sdk, signature string) string {
		return hex.EncodeToString(append([]byte{0x00}, sharedKey(0, sdk, strings.ReplaceAll(signature, `\ `, " "))...))
	}
	job := func(sdk, signature, child string) slftest.Section {
		return slftest.Section{
			Title:            signature,
			Signature:        signature + clause,
			Started:          base + 1,
			Stopped:          base + 2,
			XCBuildSignature: keyed(sdk, signature),
			Children:         []slftest.Section{{Title: child, Signature: child + clause, Started: base + 1, Stopped: base + 2}},
		}
	}
	sections := make([]slftest.Section, 0, 4)
	for _, sdk := range []string{macosSDK, simulatorSDK} {
		sections = append(sections, job(sdk, batch, perFile), job(sdk, emit, noFile))
	}
	path := slftest.WriteLog(t, "build.xcactivitylog", slftest.BuildLog(t, "Build TwoSDK", base, base+10, sections))

	report, err := buildanalyzer.ReadReport(path, nil)
	require.NoError(t, err)
	buildanalyzer.JoinManifest(&report, buildplan.Manifest{Commands: sharedDrivers()})

	require.Len(t, report.Tasks, 8, "every driver joins a row")
	plain := "SwiftDriver Compilation Shared normal arm64 com.apple.xcode.tools.swift.compiler"
	reqs := "SwiftDriver Compilation Requirements Shared normal arm64 com.apple.xcode.tools.swift.compiler"
	for i, want := range []string{
		sharedKey(2, macosSDK, plain), sharedKey(2, macosSDK, plain), sharedKey(2, macosSDK, reqs), sharedKey(2, macosSDK, reqs),
		sharedKey(2, simulatorSDK, plain), sharedKey(2, simulatorSDK, plain), sharedKey(2, simulatorSDK, reqs), sharedKey(2, simulatorSDK, reqs),
	} {
		assert.Equal(t, want, report.Tasks[i].ManifestKey, report.Tasks[i].Key)
	}
}

func TestReadReport_ASectionWhoseKeyHasNoScopeJoinsItsParentsScopesDriver(t *testing.T) {
	const (
		base    = 812533954.0
		clause  = " (in target 'Shared' from project 'TwoSDK')"
		batch   = `SwiftCompile normal arm64 Compiling\ Shared.swift /src/Shared.swift`
		perFile = "SwiftCompile normal arm64 /src/Shared.swift"
	)
	keyed := func(sdk, description string) string {
		return hex.EncodeToString(append([]byte{0x00}, sharedKey(0, sdk, description)...))
	}
	sections := make([]slftest.Section, 0, 2)
	for _, sdk := range []string{macosSDK, simulatorSDK} {
		sections = append(sections, slftest.Section{
			Title:            batch,
			Signature:        batch + clause,
			Started:          base + 1,
			Stopped:          base + 2,
			XCBuildSignature: keyed(sdk, strings.ReplaceAll(batch, `\ `, " ")),
			Children: []slftest.Section{{
				Title: perFile, Signature: perFile + clause, Started: base + 1, Stopped: base + 2,
				XCBuildSignature: keyed(sdk, "SwiftCompile normal arm64 a signature its key does not end"),
			}},
		})
	}
	path := slftest.WriteLog(t, "build.xcactivitylog", slftest.BuildLog(t, "Build TwoSDK", base, base+10, sections))

	report, err := buildanalyzer.ReadReport(path, nil)
	require.NoError(t, err)
	buildanalyzer.JoinManifest(&report, buildplan.Manifest{Commands: sharedDrivers()})

	plain := "SwiftDriver Compilation Shared normal arm64 com.apple.xcode.tools.swift.compiler"
	require.GreaterOrEqual(t, len(report.Tasks), 4)
	for i, want := range []string{sharedKey(2, macosSDK, plain), sharedKey(2, macosSDK, plain), sharedKey(2, simulatorSDK, plain), sharedKey(2, simulatorSDK, plain)} {
		assert.Equal(t, want, report.Tasks[i].ManifestKey, report.Tasks[i].Key)
	}
}

func TestReadReport_NoCommands(t *testing.T) {
	path := slftest.WriteLog(t, "empty.xcactivitylog", slftest.BuildLog(t, "Build Empty", 812533954, 812533955, nil))

	report, err := buildanalyzer.ReadReport(path, nil)
	require.NoError(t, err)

	assert.Equal(t, "Build Empty", report.Build.Title)
	assert.Nil(t, report.Tasks)
}

func TestReadReport_MissingFile(t *testing.T) {
	_, err := buildanalyzer.ReadReport(filepath.Join(t.TempDir(), "nope.xcactivitylog"), nil)
	require.ErrorIs(t, err, fs.ErrNotExist)
}

func TestReadReport_TargetAndToolOfTheSignature(t *testing.T) {
	const base = 812533954.0
	type targetTool struct{ target, tool string }
	signatures := map[string]targetTool{
		"ExtractAppIntentsMetadata (in target 'Lowe's' from project 'Store')":                                                       {"Lowe's", "ExtractAppIntentsMetadata"},
		"ExtractAppIntentsMetadata (in target 'Lowe's')":                                                                            {"Lowe's", "ExtractAppIntentsMetadata"},
		"ExtractAppIntentsMetadata (in target 'Store')":                                                                             {"Store", "ExtractAppIntentsMetadata"},
		`SwiftDriver\ Compilation Store normal arm64 com.apple.xcode.tools.swift.compiler (in target 'Store' from project 'Store')`: {"Store", "SwiftDriver"},
		"CreateBuildDirectory /dd/Build/Products":                                                                                   {"", "CreateBuildDirectory"},
	}

	sections := make([]slftest.Section, 0, len(signatures))
	for signature := range signatures {
		sections = append(sections, slftest.Section{Title: signature, Signature: signature, Started: base, Stopped: base + 1, UUID: "AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE"})
	}
	path := slftest.WriteLog(t, "targets.xcactivitylog", slftest.BuildLog(t, "Build Store", base, base+2, sections))

	report, err := buildanalyzer.ReadReport(path, nil)
	require.NoError(t, err)

	require.Len(t, report.Tasks, len(signatures))
	for _, task := range report.Tasks {
		got := targetTool{task.Target, task.Tool}
		assert.Equal(t, signatures[task.Key], got, task.Key)
	}
}

// TestReadReport_RealSample reads the xcactivitylog package's CasProbe fixture
// (logFormatVersion 13), shared to avoid committing a second real log.
func TestReadReport_RealSample(t *testing.T) {
	path := filepath.Join("..", "..", "xcactivitylog", "testdata", "sample.xcactivitylog")
	require.FileExists(t, path)

	report, err := buildanalyzer.ReadReport(path, nil)
	require.NoError(t, err)

	assert.Equal(t, "Build CasProbe", report.Build.Title)
	assert.Equal(t, "edd98fcade2eb33aa542593a7cd8b696", report.Build.BuildDescriptionHash)
	require.Len(t, report.Tasks, 340)
	assert.Equal(t, "SwiftDriver CasProbe normal arm64 com.apple.xcode.tools.swift.compiler (in target 'CasProbe' from project 'CasProbe')", report.Tasks[314].Key)
	assert.Equal(t, "CasProbe", report.Tasks[314].Target)
	assert.Equal(t, "SwiftDriver", report.Tasks[314].Tool)

	for _, task := range report.Tasks {
		assert.True(t, task.Ran, task.Key)
	}
}
