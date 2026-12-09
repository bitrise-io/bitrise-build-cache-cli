//go:build unit

package buildanalyzer_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/builddb"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/buildplan"
)

func TestJoinClassify_EndToEnd(t *testing.T) {
	const (
		ld      = "Ld /Foo"
		compile = "CompileSwift Bar.swift"
		pngKey  = "P0:::CopyPNGFile Icon.png"
	)
	ldKey, compileKey := targetKey(2, "Foo", ld), targetKey(0, "Foo", compile)
	cachingQuery := logKey("SwiftCachingKeyQuery 1a2b", "Foo")
	report := buildanalyzer.Report{
		Build: buildanalyzer.BuildMeta{Title: "Build Foo"},
		Tasks: []buildanalyzer.Task{
			{Key: logKey(ld, "Foo"), Ran: true},
			{Key: cachingQuery, Ran: true},
		},
	}
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{
		ldKey:      {Tool: "linker", Description: ld, Outputs: []string{"/Foo"}},
		compileKey: {Tool: "swift-driver-compilation", Description: compile},
		pngKey:     {Tool: "shell", Description: "CopyPNGFile Icon.png"},
	}}
	buildanalyzer.JoinManifest(&report, manifest)
	snap := builddb.Snapshot{Iteration: 7, Rules: map[string]builddb.RuleResult{
		builddb.CommandKey(ldKey):      {Key: builddb.CommandKey(ldKey), Iteration: 7, Signature: []byte{0x11, 0x22}},
		builddb.CommandKey(compileKey): {Key: builddb.CommandKey(compileKey), Iteration: 2, Signature: []byte{0x33}},
	}}

	require.NoError(t, buildanalyzer.Classify(t.Context(), &report, snap))

	reasons := map[string]buildanalyzer.ExecutionReason{}
	for _, task := range report.Tasks {
		key := task.ManifestKey
		if key == "" {
			key = task.Key
		}
		reasons[key] = task.ExecutionReason
	}
	assert.Equal(t, map[string]buildanalyzer.ExecutionReason{
		ldKey:        buildanalyzer.ReasonRanThisBuild,
		compileKey:   buildanalyzer.ReasonSkippedUpToDate,
		pngKey:       buildanalyzer.ReasonNeverBuilt,
		cachingQuery: "",
	}, reasons)
}

func TestJoinClassify_ARowTakesItsOwnTargetsRule(t *testing.T) {
	const desc = "ExtractAppIntentsMetadata"
	foo, bar := targetKey(0, "Foo", desc), targetKey(0, "Bar", desc)
	report := buildanalyzer.Report{Tasks: []buildanalyzer.Task{{Key: logKey(desc, "Foo"), Ran: true}}}
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{
		foo: {Tool: "shell", Description: desc},
		bar: {Tool: "shell", Description: desc},
	}}
	buildanalyzer.JoinManifest(&report, manifest)
	snap := builddb.Snapshot{Iteration: 7, Rules: map[string]builddb.RuleResult{
		builddb.CommandKey(foo): {Key: builddb.CommandKey(foo), Iteration: 7},
		builddb.CommandKey(bar): {Key: builddb.CommandKey(bar), Iteration: 3},
	}}

	require.NoError(t, buildanalyzer.Classify(t.Context(), &report, snap))

	reasons := map[string]buildanalyzer.ExecutionReason{}
	for _, task := range report.Tasks {
		reasons[task.ManifestKey] = task.ExecutionReason
	}
	assert.Equal(t, map[string]buildanalyzer.ExecutionReason{
		foo: buildanalyzer.ReasonRanThisBuild,
		bar: buildanalyzer.ReasonSkippedUpToDate,
	}, reasons)
}

func TestJoinClassify_SwiftSubEventsCarryTheirDriversRule(t *testing.T) {
	const desc = "SwiftDriver Compilation App normal arm64 com.apple.xcode.tools.swift.compiler"
	driver := targetKey(0, "App", desc)
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{
			{Key: logKey(`SwiftCompile normal arm64 Compiling\ A.swift /tmp/A.swift`, "App"), Ran: true},
			{Key: logKey(`SwiftCompile normal arm64 Compiling\ B.swift /tmp/B.swift`, "App"), Ran: true},
		},
	}
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{
		driver: {Tool: "swift-driver-compilation", Description: desc},
	}}
	buildanalyzer.JoinManifest(&report, manifest)
	snap := builddb.Snapshot{Iteration: 4, Rules: map[string]builddb.RuleResult{
		builddb.CommandKey(driver): {Key: builddb.CommandKey(driver), Iteration: 4, Signature: []byte{0x0c}},
	}}

	require.NoError(t, buildanalyzer.Classify(t.Context(), &report, snap))

	for _, task := range report.Tasks {
		assert.Equal(t, driver, task.ManifestKey, task.Key)
		assert.Equal(t, buildanalyzer.ReasonRanThisBuild, task.ExecutionReason, task.Key)
		assert.Equal(t, int64(4), task.Iteration, task.Key)
		assert.Equal(t, "0c", task.Signature, task.Key)
	}
}
