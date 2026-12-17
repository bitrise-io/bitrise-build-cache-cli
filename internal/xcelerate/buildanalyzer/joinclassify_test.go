//go:build unit

package buildanalyzer_test

import (
	"slices"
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

func TestJoinClassify_AttributesALinkToTheDriverThatRebuiltItsInput(t *testing.T) {
	const (
		desc = "SwiftDriver Compilation App normal arm64 com.apple.xcode.tools.swift.compiler"
		ld   = "Ld /dd/App normal"
	)
	driver, link := targetKey(0, "App", desc), targetKey(2, "App", ld)
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{
			{Key: logKey(`SwiftCompile normal arm64 Compiling\ A.swift /src/A.swift`, "App"), Ran: true},
			{Key: logKey(`SwiftCompile normal arm64 Compiling\ B.swift /src/B.swift`, "App"), Ran: true},
			{Key: logKey(ld, "App"), Ran: true},
		},
	}
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{
		driver: {Tool: "swift-driver-compilation", Description: desc},
		link:   {Tool: "shell", Description: ld},
	}}
	buildanalyzer.JoinManifest(&report, manifest)
	changed := func(key string) builddb.RuleResult {
		return builddb.RuleResult{Key: key, Iteration: 4, ComputedAt: 4}
	}
	snap := builddb.Snapshot{
		Iteration: 4,
		Rules: map[string]builddb.RuleResult{
			builddb.CommandKey(driver): changed(builddb.CommandKey(driver)),
			builddb.CommandKey(link):   changed(builddb.CommandKey(link)),
			"N/src/A.swift":            changed("N/src/A.swift"),
			"N/obj/A.o":                changed("N/obj/A.o"),
		},
		Deps: map[string][]string{
			builddb.CommandKey(driver): {"N/src/A.swift"},
			"N/obj/A.o":                {builddb.CommandKey(driver)},
			builddb.CommandKey(link):   {"N/obj/A.o"},
		},
	}

	require.NoError(t, buildanalyzer.Classify(t.Context(), &report, snap))

	for _, task := range report.Tasks[:2] {
		assert.True(t, task.RootCause, task.Key)
	}
	firstSubEvent := report.Tasks[0].Key
	assert.False(t, report.Tasks[2].RootCause)
	assert.Equal(t, []string{firstSubEvent}, report.Tasks[2].ChangeCauseKeys, "the row that represents the driver")
	assert.Equal(t, []string{firstSubEvent}, report.RootCauseKeys, "the driver once, not once per sub-event")
}

func TestJoinClassify_NamesCausesByTheirTaskKeys(t *testing.T) {
	const (
		desc = "SwiftDriver Compilation Macros normal arm64 com.apple.xcode.tools.swift.compiler"
		ld   = "Ld /dd/App normal"
		sign = "CodeSign /dd/App"
	)
	scope := "P0:target-Macros-PACKAGE-TARGET:Macros-SDKROOT:"
	macos := scope + "macosx:SDK_VARIANT:macos:Debug:" + desc
	simulator := scope + "iphonesimulator27.2:SDK_VARIANT:iphonesimulator:Debug:" + desc
	gate := targetKey(0, "App", "Gate target-App-begin-compiling")
	link, codeSign := targetKey(2, "App", ld), targetKey(2, "App", sign)
	row := `SwiftDriver\ Compilation Macros normal arm64 com.apple.xcode.tools.swift.compiler (in target 'Macros' from project 'Macros')`
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{
			{Key: row, Ran: true},
			{Key: row, Ran: true},
			{Key: logKey(ld, "App"), Ran: true},
			{Key: logKey(sign, "App"), Ran: true},
		},
	}
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{
		macos:     {Tool: "swift-driver-compilation", Description: desc},
		simulator: {Tool: "swift-driver-compilation", Description: desc},
		gate:      {Tool: "phony"},
		link:      {Tool: "shell", Description: ld},
		codeSign:  {Tool: "shell", Description: sign},
	}}
	buildanalyzer.JoinManifest(&report, manifest)
	rules := map[string]builddb.RuleResult{}
	for _, key := range []string{builddb.CommandKey(macos), builddb.CommandKey(simulator), builddb.CommandKey(gate), builddb.CommandKey(link), builddb.CommandKey(codeSign), "N/macos.o", "N/sim.o", "N<gate>", "N/dd/App"} {
		rules[key] = builddb.RuleResult{Key: key, Iteration: 3, ComputedAt: 3}
	}
	snap := builddb.Snapshot{
		Iteration: 3,
		Rules:     rules,
		Deps: map[string][]string{
			"N/macos.o":                  {builddb.CommandKey(macos)},
			"N/sim.o":                    {builddb.CommandKey(simulator)},
			"N<gate>":                    {builddb.CommandKey(gate)},
			builddb.CommandKey(link):     {"N/macos.o", "N/sim.o", "N<gate>"},
			"N/dd/App":                   {builddb.CommandKey(link)},
			builddb.CommandKey(codeSign): {"N/dd/App"},
		},
	}

	require.NoError(t, buildanalyzer.Classify(t.Context(), &report, snap))

	linkTask, signTask := report.Tasks[2], report.Tasks[3]
	assert.Equal(t, []string{gate, simulator, macos}, linkTask.ChangeCauseKeys, "rows of one signature take their manifest keys, as does the Gate no task represents")
	assert.Equal(t, 3, linkTask.UpstreamChangedCount)
	assert.Equal(t, []string{logKey(ld, "App")}, signTask.ChangeCauseKeys)
	assert.Equal(t, []string{gate, simulator, macos}, report.RootCauseKeys)

	tasksByKey := map[string]int{}
	for _, task := range report.Tasks {
		tasksByKey[task.Key]++
	}
	for _, key := range slices.Concat(linkTask.ChangeCauseKeys, signTask.ChangeCauseKeys, report.RootCauseKeys) {
		want := 1
		if key == gate {
			want = 0
		}
		assert.Equal(t, want, tasksByKey[key], "%q names one task, the Gate none", key)
	}
}
