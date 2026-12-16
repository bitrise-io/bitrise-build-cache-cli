//go:build unit

package buildanalyzer_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/buildplan"
)

// nukeGUID is the 64-hex target guid real manifest keys carry.
const nukeGUID = "3bebe025f6553e4f4763e06c2b1fbff0a44a791fbff50acbc3175a13e3689a81"

// targetKey builds a target-scoped manifest key in Xcode 26's shape.
func targetKey(priority int, target, description string) string {
	return fmt.Sprintf("P%d:target-%s-%s-SDKROOT:macosx27.2:SDK_VARIANT:macos:Debug:%s", priority, target, nukeGUID, description)
}

// logKey builds an activity-log section signature for a target's task.
func logKey(description, target string) string {
	return fmt.Sprintf("%s (in target '%s' from project 'Nuke')", description, target)
}

// projectLogKey is logKey for a target of the given project.
func projectLogKey(description, target, project string) string {
	return fmt.Sprintf("%s (in target '%s' from project '%s')", description, target, project)
}

// plannedKey is the Task.Key of a target's planned-only task.
func plannedKey(description, target string) string {
	return fmt.Sprintf("%s (in target '%s')", description, target)
}

func TestJoinManifest_MatchesByDescription_KeepsTool_FillsIO(t *testing.T) {
	const ld = "Ld /dd/Build/Products/Debug/Nuke.framework/Versions/A/Nuke normal"
	report := buildanalyzer.Report{
		Build: buildanalyzer.BuildMeta{Title: "Build Nuke"},
		Tasks: []buildanalyzer.Task{{Key: logKey(ld, "Nuke"), Tool: "Ld", Ran: true}},
	}
	manifest := buildplan.Manifest{
		Commands: map[string]buildplan.Command{
			targetKey(2, "Nuke", ld): {
				Tool:        "linker",
				Description: ld,
				Inputs:      []string{"/dd/Nuke.LinkFileList"},
				Outputs:     []string{"/dd/Build/Products/Debug/Nuke.framework/Versions/A/Nuke"},
			},
			"<all>": {Tool: "phony"},
		},
	}

	buildanalyzer.JoinManifest(&report, manifest)

	require.Len(t, report.Tasks, 1, "no planned-only tasks appended; the only described command matched")
	assert.True(t, report.Tasks[0].Planned)
	assert.True(t, report.Tasks[0].Ran)
	assert.Equal(t, "Ld", report.Tasks[0].Tool, "the action, not llbuild's tool label")
	assert.Equal(t, []string{"/dd/Nuke.LinkFileList"}, report.Tasks[0].Inputs)
	assert.Equal(t, []string{"/dd/Build/Products/Debug/Nuke.framework/Versions/A/Nuke"}, report.Tasks[0].Outputs)
}

func TestJoinManifest_AppendsPlannedNotRanTasks(t *testing.T) {
	const (
		ld     = "Ld /dd/Nuke normal"
		notRun = "PhaseScriptExecution Lint /dd/Script-1.sh"
	)
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{{Key: logKey(ld, "Nuke"), Ran: true}},
	}
	manifest := buildplan.Manifest{
		Commands: map[string]buildplan.Command{
			targetKey(2, "Nuke", ld): {Tool: "linker", Description: ld},
			targetKey(2, "Nuke", notRun): {
				Tool: "shell", Description: notRun, Args: []string{"/bin/sh", "-c", "/dd/Script-1.sh"},
				Inputs: []string{"/dd/Script-1.sh"}, Outputs: []string{"<execute-shell-script-Nuke>"},
			},
			"P0:::Gate WorkspaceHeaderMapVFSFilesWritten": {Tool: "phony"},
		},
	}

	buildanalyzer.JoinManifest(&report, manifest)

	require.Len(t, report.Tasks, 2, "ran + one planned-only; phony orchestration commands are skipped")
	planned := report.Tasks[1]
	assert.False(t, planned.Ran)
	assert.True(t, planned.Planned)
	assert.Equal(t, plannedKey(notRun, "Nuke"), planned.Key)
	assert.Equal(t, "PhaseScriptExecution", planned.Tool, "the description's first word, not llbuild's tool label")
	assert.Equal(t, 2, planned.Priority)
	assert.Equal(t, []string{"/dd/Script-1.sh"}, planned.Inputs)
	assert.Equal(t, []string{"<execute-shell-script-Nuke>"}, planned.Outputs)
	assert.Equal(t, []string{"/bin/sh", "-c", "/dd/Script-1.sh"}, planned.Args)

	encoded, err := json.Marshal(planned)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "startedAt")
	assert.NotContains(t, string(encoded), "duration")
}

func TestJoinManifest_DerivesDependencyEdgesFromFilePaths(t *testing.T) {
	const (
		writeA = "WriteAuxiliaryFile /dd/A.swiftconstvalues"
		writeB = "WriteAuxiliaryFile /dd/B.swiftconstvalues"
		ld     = "Ld /dd/Nuke normal"
	)
	report := buildanalyzer.Report{}
	manifest := buildplan.Manifest{
		Commands: map[string]buildplan.Command{
			targetKey(2, "Nuke", writeA): {Tool: "auxiliary-file", Description: writeA, Outputs: []string{"/dd/A.swiftconstvalues"}},
			targetKey(2, "Nuke", writeB): {Tool: "auxiliary-file", Description: writeB, Outputs: []string{"/dd/B.swiftconstvalues"}},
			targetKey(2, "Nuke", ld): {
				Tool: "linker", Description: ld,
				Inputs: []string{"/dd/A.swiftconstvalues", "/dd/B.swiftconstvalues"}, Outputs: []string{"/dd/Nuke"},
			},
		},
	}

	buildanalyzer.JoinManifest(&report, manifest)

	// Sorted on From.
	assert.Equal(t, []buildanalyzer.Dependency{
		{From: plannedKey(writeA, "Nuke"), To: plannedKey(ld, "Nuke")},
		{From: plannedKey(writeB, "Nuke"), To: plannedKey(ld, "Nuke")},
	}, report.Dependencies)
}

func TestJoinManifest_LinksDirectoryTreeInputsToTheCommandsThatWriteUnderThem(t *testing.T) {
	const (
		objects      = "/dd/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Objects-normal/arm64/"
		resources    = "/dd/Build/Products/Debug/Nuke.framework/Versions/A/Resources/"
		requirements = "SwiftDriver Compilation Requirements Nuke normal arm64 com.apple.xcode.tools.swift.compiler"
		copyABI      = "Copy /dd/Build/Products/Debug/Nuke.framework/Versions/A/Modules/Nuke.swiftmodule/arm64-apple-macos.abi.json " + objects + "Nuke.abi.json"
		infoPlist    = "ProcessInfoPlistFile " + resources + "Info.plist /dd/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/empty-Nuke.plist"
		codeSign     = "CodeSign /dd/Build/Products/Debug/Nuke.framework/Versions/A"
		bundle       = "PhaseScriptExecution Bundle /dd/Script-1.sh"
		lint         = "PhaseScriptExecution Lint /dd/Script-2.sh"
	)
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{
		targetKey(2, "Nuke", requirements): {
			Tool: "swift-driver-compilation-requirement", Description: requirements,
			Outputs: []string{objects + "Nuke.abi.json", objects + "Nuke.swiftmodule", objects + "Nuke-Swift.h"},
		},
		targetKey(2, "Nuke", copyABI): {
			Tool: "file-copy", Description: copyABI,
			Inputs:  []string{objects + "Nuke.abi.json/"},
			Outputs: []string{"/dd/Build/Products/Debug/Nuke.framework/Versions/A/Modules/Nuke.swiftmodule/arm64-apple-macos.abi.json"},
		},
		targetKey(0, "Nuke", infoPlist): {Tool: "info-plist-processor", Description: infoPlist, Outputs: []string{resources + "Info.plist"}},
		targetKey(0, "Nuke", codeSign): {
			Tool: "code-sign-task", Description: codeSign,
			Inputs: []string{"/src/Nuke/ImageTask.swift/", resources + "Info.plist/"}, Outputs: []string{"/dd/Build/Products/Debug/Nuke.framework/Versions/A/_CodeSignature"},
		},
		targetKey(0, "Nuke", bundle): {Tool: "shell", Description: bundle, Inputs: []string{resources}, Args: []string{"/bin/sh", "-c", "/dd/Script-1.sh"}},
		// Nuke.abi.json and Nuke-Swift.h are not under `Nuke/`.
		targetKey(0, "Nuke", lint): {Tool: "shell", Description: lint, Inputs: []string{objects + "Nuke/"}, Args: []string{"/bin/sh", "-c", "/dd/Script-2.sh"}},
	}}
	report := buildanalyzer.Report{}

	buildanalyzer.JoinManifest(&report, manifest)

	assert.ElementsMatch(t, []buildanalyzer.Dependency{
		{From: plannedKey(requirements, "Nuke"), To: plannedKey(copyABI, "Nuke")},
		{From: plannedKey(infoPlist, "Nuke"), To: plannedKey(codeSign, "Nuke")},
		{From: plannedKey(infoPlist, "Nuke"), To: plannedKey(bundle, "Nuke")},
	}, report.Dependencies)
}

func TestJoinManifest_UnescapesBackslashSpace(t *testing.T) {
	// SwiftDriver signatures carry `\ ` (backslash-space) in the activity log
	// that the manifest description omits.
	const desc = "SwiftDriver Compilation MinimalApp normal arm64 com.apple.xcode.tools.swift.compiler"
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{{
			Key: logKey(`SwiftDriver\ Compilation MinimalApp normal arm64 com.apple.xcode.tools.swift.compiler`, "MinimalApp"),
			Ran: true,
		}},
	}
	manifest := buildplan.Manifest{
		Commands: map[string]buildplan.Command{
			targetKey(0, "MinimalApp", desc): {
				Tool:        "swift-driver-compilation",
				Description: desc,
				Outputs:     []string{"/dd/App.o"},
			},
		},
	}

	buildanalyzer.JoinManifest(&report, manifest)

	assert.True(t, report.Tasks[0].Planned, "backslash-space normalization should still match")
	assert.Equal(t, []string{"/dd/App.o"}, report.Tasks[0].Outputs, "the driver's own row, not a sub-event")
}

func TestJoinManifest_UnescapesEveryBackslashEscape(t *testing.T) {
	const desc = `PhaseScriptExecution Run "swiftlint" /dd/Script-1.sh`
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{{Key: logKey(`PhaseScriptExecution Run\ \"swiftlint\" /dd/Script-1.sh`, "Nuke"), Ran: true}},
	}
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{
		targetKey(2, "Nuke", desc): {Tool: "shell", Description: desc, Args: []string{"/bin/sh", "-c", "/dd/Script-1.sh"}},
	}}

	buildanalyzer.JoinManifest(&report, manifest)

	assert.True(t, report.Tasks[0].Planned)
}

func TestJoinManifest_NormalizesEscapedSpacesOnManifestSide(t *testing.T) {
	// Defensive — if a future Xcode starts emitting `\ ` in the manifest
	// description too, the join should still land.
	const desc = `CompileC /dd/foo\ bar.o /src/foo\ bar.m normal arm64 objective-c com.apple.compilers.llvm.clang.1_0.compiler`
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{{
			Key: logKey(`CompileC /dd/foo bar.o /src/foo bar.m normal arm64 objective-c com.apple.compilers.llvm.clang.1_0.compiler`, "Nuke"),
			Ran: true,
		}},
	}
	manifest := buildplan.Manifest{
		Commands: map[string]buildplan.Command{
			targetKey(2, "Nuke", desc): {Tool: "ccompile", Description: desc},
		},
	}

	buildanalyzer.JoinManifest(&report, manifest)

	assert.True(t, report.Tasks[0].Planned, "both sides should normalize to the same form")
}

func TestJoinManifest_AttachesSwiftSubEventsToParentDriver(t *testing.T) {
	const desc = "SwiftDriver Compilation MinimalApp normal arm64 com.apple.xcode.tools.swift.compiler"
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{
			{Key: logKey(`SwiftCompile normal arm64 Compiling\ App.swift /tmp/App.swift`, "MinimalApp"), Tool: "SwiftCompile", Ran: true},
			{Key: logKey(`SwiftCompile normal arm64 /tmp/App.swift`, "MinimalApp"), Tool: "SwiftCompile", Ran: true},
			{Key: logKey(`SwiftDriverJobDiscovery normal arm64 Compiling App.swift`, "MinimalApp"), Tool: "SwiftDriverJobDiscovery", Ran: true},
		},
	}
	manifest := buildplan.Manifest{
		Commands: map[string]buildplan.Command{
			targetKey(0, "MinimalApp", desc): {
				Tool:        "swift-driver-compilation",
				Description: desc,
				Outputs:     []string{"/dd/App.o"},
			},
		},
	}

	buildanalyzer.JoinManifest(&report, manifest)

	for i, task := range report.Tasks[:3] {
		assert.True(t, task.Planned, "swift sub-event %d should attach to parent driver", i)
		assert.Equal(t, strings.Fields(task.Key)[0], task.Tool, "sub-event %d keeps its own action", i)
	}
	assert.Equal(t, []string{"/dd/App.o"}, report.Tasks[0].Outputs, "without a driver row, its first sub-event carries the lists")
	assert.Empty(t, report.Tasks[1].Outputs)
	assert.Empty(t, report.Tasks[2].Outputs)
}

func TestJoinManifest_DriverFileListsAreNotCopiedToEachSubEvent(t *testing.T) {
	const desc = "SwiftDriver Compilation App normal arm64 com.apple.xcode.tools.swift.compiler"
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{
			{Key: logKey(`SwiftCompile normal arm64 /tmp/A.swift`, "App"), Ran: true},
			{Key: logKey(`SwiftDriver\ Compilation App normal arm64 com.apple.xcode.tools.swift.compiler`, "App"), Ran: true},
			{Key: logKey(`SwiftCompile normal arm64 /tmp/B.swift`, "App"), Ran: true},
		},
	}
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{
		targetKey(0, "App", desc): {
			Tool: "swift-driver-compilation", Description: desc,
			Inputs: []string{"/tmp/A.swift", "/tmp/B.swift"}, Outputs: []string{"/dd/A.o", "/dd/B.o"},
		},
	}}

	buildanalyzer.JoinManifest(&report, manifest)

	require.Len(t, report.Tasks, 3, "the driver is matched, so no planned-only row")
	assert.Equal(t, []string{"/dd/A.o", "/dd/B.o"}, report.Tasks[1].Outputs)
	for _, i := range []int{0, 2} {
		assert.True(t, report.Tasks[i].Planned)
		assert.Equal(t, report.Tasks[1].ManifestKey, report.Tasks[i].ManifestKey)
		assert.Empty(t, report.Tasks[i].Inputs)
		assert.Empty(t, report.Tasks[i].Outputs)
	}
}

func TestJoinManifest_AttachesTheEmitModuleJobsRowsToTheRequirementsDriver(t *testing.T) {
	const (
		compilation  = "SwiftDriver Compilation App normal arm64 com.apple.xcode.tools.swift.compiler"
		requirements = "SwiftDriver Compilation Requirements App normal arm64 com.apple.xcode.tools.swift.compiler"
	)
	compilationKey, requirementsKey := targetKey(0, "App", compilation), targetKey(2, "App", requirements)
	// A file-less SwiftCompile row is a section nested in the job row the log writes before it.
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{
			{Key: logKey(`SwiftCompile normal arm64 Compiling\ A.swift,\ B.swift /tmp/A.swift /tmp/B.swift`, "App"), Ran: true},
			{Key: logKey(`SwiftCompile normal arm64`, "App"), Ran: true},
			{Key: logKey(`SwiftEmitModule normal arm64 Emitting\ module\ for\ App`, "App"), Ran: true},
			{Key: logKey(`SwiftCompile normal arm64`, "App"), Ran: true},
			{Key: logKey(`SwiftDriverJobDiscovery normal arm64 Emitting module for App`, "App"), Ran: true},
			{Key: logKey(`SwiftDriverJobDiscovery normal arm64 Compiling A.swift, B.swift`, "App"), Ran: true},
		},
	}
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{
		compilationKey:  {Tool: "swift-driver-compilation", Description: compilation, Outputs: []string{"/dd/A.o", "/dd/B.o"}},
		requirementsKey: {Tool: "swift-driver-compilation-requirement", Description: requirements, Outputs: []string{"/dd/App.swiftmodule"}},
	}}

	buildanalyzer.JoinManifest(&report, manifest)

	assert.Len(t, report.Tasks, 6, "both drivers are represented by sub-events")
	for i, want := range []string{compilationKey, compilationKey, requirementsKey, requirementsKey, requirementsKey, compilationKey} {
		assert.Equal(t, want, report.Tasks[i].ManifestKey, "row %d", i)
	}
	assert.Equal(t, 2, report.Tasks[2].Priority)
	assert.Equal(t, []string{"/dd/A.o", "/dd/B.o"}, report.Tasks[0].Outputs, "each driver's first sub-event carries its lists")
	assert.Equal(t, []string{"/dd/App.swiftmodule"}, report.Tasks[2].Outputs, "each driver's first sub-event carries its lists")
	for _, i := range []int{1, 3, 4, 5} {
		assert.Empty(t, report.Tasks[i].Outputs, "row %d", i)
	}
}

func TestJoinManifest_OnlyTheFileLessRowAfterItsOwnEmitRowJoinsTheRequirementsDriver(t *testing.T) {
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{}}
	driver := func(requirements bool, target, arch string) string {
		desc, tool, priority := "SwiftDriver Compilation ", "swift-driver-compilation", 0
		if requirements {
			desc, tool, priority = desc+"Requirements ", "swift-driver-compilation-requirement", 2
		}
		desc += target + " normal " + arch + " com.apple.xcode.tools.swift.compiler"
		key := targetKey(priority, target, desc)
		manifest.Commands[key] = buildplan.Command{Tool: tool, Description: desc}

		return key
	}
	appCompilation, appRequirements := driver(false, "App", "arm64"), driver(true, "App", "arm64")
	appX86Requirements, widgetRequirements := driver(true, "App", "x86_64"), driver(true, "Widget", "arm64")
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{
			{Key: logKey(`SwiftEmitModule normal arm64 Emitting\ module\ for\ Widget`, "Widget"), Ran: true},
			{Key: logKey(`SwiftCompile normal arm64`, "App"), Ran: true},
			{Key: logKey(`SwiftEmitModule normal x86_64 Emitting\ module\ for\ App`, "App"), Ran: true},
			{Key: logKey(`SwiftCompile normal arm64`, "App"), Ran: true},
			{Key: logKey(`SwiftEmitModule normal arm64 Emitting\ module\ for\ App`, "App"), Ran: true},
			{Key: logKey(`SwiftCompile normal arm64 /src/A.swift`, "App"), Ran: true},
		},
	}

	buildanalyzer.JoinManifest(&report, manifest)

	assert.Len(t, report.Tasks, 6, "every driver is represented by a sub-event")
	for i, want := range []string{widgetRequirements, appCompilation, appX86Requirements, appCompilation, appRequirements, appCompilation} {
		assert.Equal(t, want, report.Tasks[i].ManifestKey, "row %d", i)
	}
}

func TestJoinManifest_TellsTheRequirementsDriverApartByItsToolLabel(t *testing.T) {
	const suffix = " normal arm64 com.apple.xcode.tools.swift.compiler"
	compilation := func(target string) string { return "SwiftDriver Compilation " + target + suffix }
	requirements := func(target string) string { return "SwiftDriver Compilation Requirements " + target + suffix }
	engineCompilation := targetKey(0, "Engine", compilation("Engine"))
	engineRequirements := targetKey(2, "Engine", requirements("Engine"))
	// Target `Requirements Engine`'s Compilation driver has the description of target `Engine`'s Requirements driver.
	reqCompilation := targetKey(0, "Requirements Engine", compilation("Requirements Engine"))
	reqRequirements := targetKey(2, "Requirements Engine", requirements("Requirements Engine"))
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{
		engineCompilation:  {Tool: "swift-driver-compilation", Description: compilation("Engine")},
		engineRequirements: {Tool: "swift-driver-compilation-requirement", Description: requirements("Engine")},
		reqCompilation:     {Tool: "swift-driver-compilation", Description: compilation("Requirements Engine")},
		reqRequirements:    {Tool: "swift-driver-compilation-requirement", Description: requirements("Requirements Engine")},
	}}
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{
			{Key: logKey(`SwiftEmitModule normal arm64 Emitting\ module\ for\ Engine`, "Engine"), Ran: true},
			{Key: logKey(`SwiftCompile normal arm64 /src/Engine.swift`, "Engine"), Ran: true},
			{Key: logKey(`SwiftEmitModule normal arm64 Emitting\ module\ for\ Requirements\ Engine`, "Requirements Engine"), Ran: true},
			{Key: logKey(`SwiftCompile normal arm64 /src/Req.swift`, "Requirements Engine"), Ran: true},
		},
	}

	buildanalyzer.JoinManifest(&report, manifest)

	assert.Len(t, report.Tasks, 4, "every driver is represented by a sub-event")
	for i, want := range []string{engineRequirements, engineCompilation, reqRequirements, reqCompilation} {
		assert.Equal(t, want, report.Tasks[i].ManifestKey, "row %d", i)
	}
}

func TestJoinManifest_EmitModuleRowsFallBackToThePlainDriver(t *testing.T) {
	const (
		compilation  = "SwiftDriver Compilation App normal arm64 com.apple.xcode.tools.swift.compiler"
		requirements = "SwiftDriver Compilation Requirements App normal arm64 com.apple.xcode.tools.swift.compiler"
	)
	plain := targetKey(0, "App", compilation)
	rows := []string{
		logKey(`SwiftEmitModule normal arm64 Emitting\ module\ for\ App`, "App"),
		logKey(`SwiftCompile normal arm64`, "App"),
		logKey(`SwiftDriverJobDiscovery normal arm64 Emitting module for App`, "App"),
		logKey(`SwiftCompile normal arm64 /src/A.swift`, "App"),
	}
	requirementsDriver := func(project string) buildplan.Command {
		return buildplan.Command{
			Tool: "swift-driver-compilation-requirement", Description: requirements,
			Outputs: []string{"/dd/Build/Intermediates.noindex/" + project + ".build/Debug/App.build/Objects-normal/arm64/App.swiftmodule"},
		}
	}

	for name, tc := range map[string]struct {
		commands map[string]buildplan.Command
		want     []string
	}{
		"the plan has no Requirements driver": {
			commands: map[string]buildplan.Command{plain: {Tool: "swift-driver-compilation", Description: compilation}},
			want:     []string{plain, plain, plain, plain},
		},
		"the Requirements slot is ambiguous": {
			commands: map[string]buildplan.Command{
				plain: {Tool: "swift-driver-compilation", Description: compilation},
				"P2:target-App-" + strings.Repeat("ab", 32) + "-SDKROOT:macosx27.2:SDK_VARIANT:macos:Debug:" + requirements: requirementsDriver("Other"),
				"P2:target-App-" + strings.Repeat("cd", 32) + "-SDKROOT:macosx27.2:SDK_VARIANT:macos:Debug:" + requirements: requirementsDriver("Another"),
			},
			want: []string{"", "", "", plain},
		},
	} {
		t.Run(name, func(t *testing.T) {
			report := buildanalyzer.Report{}
			for _, row := range rows {
				report.Tasks = append(report.Tasks, buildanalyzer.Task{Key: row, Ran: true})
			}

			buildanalyzer.JoinManifest(&report, buildplan.Manifest{Commands: tc.commands})

			for i, want := range tc.want {
				assert.Equal(t, want, report.Tasks[i].ManifestKey, "row %d", i)
			}
			assert.Len(t, report.Tasks, len(rows)+len(tc.commands)-1, "only the plain driver is represented by a row")
		})
	}
}

func TestJoinManifest_AttachesTheDriversPlanningRowToThePlainDriver(t *testing.T) {
	const suffix = " normal arm64 com.apple.xcode.tools.swift.compiler"
	compilation := func(target string) string { return "SwiftDriver Compilation " + target + suffix }
	requirements := func(target string) string { return "SwiftDriver Compilation Requirements " + target + suffix }
	drivers := func(target string, plain bool) map[string]buildplan.Command {
		commands := map[string]buildplan.Command{
			targetKey(2, target, requirements(target)): {Tool: "swift-driver-compilation-requirement", Description: requirements(target), Outputs: []string{"/dd/" + target + ".swiftmodule"}},
		}
		if plain {
			commands[targetKey(0, target, compilation(target))] = buildplan.Command{Tool: "swift-driver-compilation", Description: compilation(target), Outputs: []string{"/dd/" + target + ".o"}}
		}

		return commands
	}
	type row struct {
		key, manifestKey string
		carriesLists     bool
	}

	for name, tc := range map[string]struct {
		rows     []row
		commands map[string]buildplan.Command
	}{
		"the drivers' own rows join by description": {
			rows: []row{
				{projectLogKey("SwiftDriver Nuke"+suffix, "Nuke", "Nuke"), targetKey(0, "Nuke", compilation("Nuke")), false},
				{projectLogKey(`SwiftDriver\ Compilation\ Requirements Nuke`+suffix, "Nuke", "Nuke"), targetKey(2, "Nuke", requirements("Nuke")), true},
				{projectLogKey(`SwiftDriver\ Compilation Nuke`+suffix, "Nuke", "Nuke"), targetKey(0, "Nuke", compilation("Nuke")), true},
			},
			commands: drivers("Nuke", true),
		},
		"the planning row is the driver's first sub-event": {
			rows: []row{
				{projectLogKey("SwiftDriver Core"+suffix, "Core", "Probe"), targetKey(0, "Core", compilation("Core")), true},
				{projectLogKey("SwiftCompile normal arm64 /src/Core.swift", "Core", "Probe"), targetKey(0, "Core", compilation("Core")), false},
			},
			commands: drivers("Core", true),
		},
		"no plain driver": {
			rows:     []row{{projectLogKey("SwiftDriver Core"+suffix, "Core", "Probe"), "", false}},
			commands: drivers("Core", false),
		},
	} {
		t.Run(name, func(t *testing.T) {
			report := buildanalyzer.Report{}
			for _, r := range tc.rows {
				report.Tasks = append(report.Tasks, buildanalyzer.Task{Key: r.key, Ran: true})
			}

			buildanalyzer.JoinManifest(&report, buildplan.Manifest{Commands: tc.commands})

			for i, r := range tc.rows {
				assert.Equal(t, r.manifestKey, report.Tasks[i].ManifestKey, "row %d", i)
				assert.Equal(t, r.carriesLists, len(report.Tasks[i].Outputs) > 0, "row %d", i)
			}
		})
	}
}

func TestJoinManifest_AttachesSwiftSubEventsToTheirArchsDriver(t *testing.T) {
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{
			{Key: logKey(`SwiftCompile normal arm64 /tmp/App.swift`, "App"), Ran: true},
			{Key: logKey(`SwiftCompile normal x86_64 /tmp/App.swift`, "App"), Ran: true},
		},
	}
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{}}
	for _, arch := range []string{"arm64", "x86_64"} {
		desc := "SwiftDriver Compilation App normal " + arch + " com.apple.xcode.tools.swift.compiler"
		manifest.Commands[targetKey(0, "App", desc)] = buildplan.Command{Tool: "swift-driver-compilation", Description: desc}
	}

	buildanalyzer.JoinManifest(&report, manifest)

	assert.Contains(t, report.Tasks[0].ManifestKey, "normal arm64")
	assert.Contains(t, report.Tasks[1].ManifestKey, "normal x86_64")
}

func TestJoinManifest_ASwiftSubEventOfAnArchWithNoDriverStaysUnmatched(t *testing.T) {
	const desc = "SwiftDriver Compilation App normal arm64 com.apple.xcode.tools.swift.compiler"
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{{Key: logKey(`SwiftCompile normal x86_64 /tmp/App.swift`, "App"), Ran: true}},
	}
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{
		targetKey(0, "App", desc): {Tool: "swift-driver-compilation", Description: desc},
	}}

	buildanalyzer.JoinManifest(&report, manifest)

	assert.False(t, report.Tasks[0].Planned)
	assert.Empty(t, report.Tasks[0].ManifestKey)
	require.Len(t, report.Tasks, 2, "the arm64 driver stays planned-only")
	assert.Equal(t, targetKey(0, "App", desc), report.Tasks[1].ManifestKey)
}

func TestJoinManifest_SwiftSubEventsJoinTheirProjectsDriver(t *testing.T) {
	const desc = "SwiftDriver Compilation Core normal arm64 com.apple.xcode.tools.swift.compiler"
	driverKey := func(guid string) string {
		return fmt.Sprintf("P0:target-Core-%s-SDKROOT:macosx27.2:SDK_VARIANT:macos:Debug:%s", guid, desc)
	}
	keyA, keyB := driverKey(strings.Repeat("cd", 32)), driverKey(strings.Repeat("ab", 32))
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{
			{Key: projectLogKey("SwiftCompile normal arm64 /src/A/Core.swift", "Core", "A"), Ran: true},
			{Key: projectLogKey("SwiftCompile normal arm64 /src/B/Core.swift", "Core", "B"), Ran: true},
		},
	}
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{
		keyA: {Tool: "swift-driver-compilation", Description: desc, Outputs: []string{"/dd/Build/Intermediates.noindex/A.build/Debug/Core.build/Objects-normal/arm64/Core.o"}},
		keyB: {Tool: "swift-driver-compilation", Description: desc, Outputs: []string{"/dd/Build/Intermediates.noindex/B.build/Debug/Core.build/Objects-normal/arm64/Core.o"}},
	}}

	buildanalyzer.JoinManifest(&report, manifest)

	require.Len(t, report.Tasks, 2, "each driver is represented by its project's sub-event")
	assert.Equal(t, keyA, report.Tasks[0].ManifestKey)
	assert.Equal(t, keyB, report.Tasks[1].ManifestKey)
}

func TestJoinManifest_DriverRowsOfSameNamedTargetsJoinTheirProjectsDriver(t *testing.T) {
	const desc = "SwiftDriver Compilation Core normal arm64 com.apple.xcode.tools.swift.compiler"
	driverKey := func(guid string) string {
		return fmt.Sprintf("P0:target-Core-%s-SDKROOT:macosx27.2:SDK_VARIANT:macos:Debug:%s", guid, desc)
	}
	// B's driver sorts first by key, A's row comes first in the log.
	keyA, keyB := driverKey(strings.Repeat("cd", 32)), driverKey(strings.Repeat("ab", 32))
	driverRow := func(project string) string {
		return projectLogKey(`SwiftDriver\ Compilation Core normal arm64 com.apple.xcode.tools.swift.compiler`, "Core", project)
	}
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{{Key: driverRow("A"), Ran: true}, {Key: driverRow("B"), Ran: true}},
	}
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{
		keyA: {Tool: "swift-driver-compilation", Description: desc, Outputs: []string{"/dd/Build/Intermediates.noindex/A.build/Debug/Core.build/Objects-normal/arm64/Core.o"}},
		keyB: {Tool: "swift-driver-compilation", Description: desc, Outputs: []string{"/dd/Build/Intermediates.noindex/B.build/Debug/Core.build/Objects-normal/arm64/Core.o"}},
	}}

	buildanalyzer.JoinManifest(&report, manifest)

	require.Len(t, report.Tasks, 2, "each driver is represented by its own row")
	assert.Equal(t, keyA, report.Tasks[0].ManifestKey)
	assert.Equal(t, []string{"/dd/Build/Intermediates.noindex/A.build/Debug/Core.build/Objects-normal/arm64/Core.o"}, report.Tasks[0].Outputs)
	assert.Equal(t, keyB, report.Tasks[1].ManifestKey)
	assert.Equal(t, []string{"/dd/Build/Intermediates.noindex/B.build/Debug/Core.build/Objects-normal/arm64/Core.o"}, report.Tasks[1].Outputs)
}

func TestJoinManifest_SwiftSubEventsOfAmbiguousDriversJoinNeither(t *testing.T) {
	const (
		shared        = "SwiftDriver Compilation Shared normal arm64 com.apple.xcode.tools.swift.compiler"
		core          = "SwiftDriver Compilation Core normal arm64 com.apple.xcode.tools.swift.compiler"
		intermediates = "/dd/Build/Intermediates.noindex/"
	)
	// One package target built for the simulator and macOS: byte-identical descriptions, both under the workspace's project.
	simulator := "P0:target-Shared-PACKAGE-TARGET:Shared-SDKROOT:iphonesimulator27.0:SDK_VARIANT:iphonesimulator:Debug:" + shared
	macos := "P0:target-Shared-PACKAGE-TARGET:Shared-SDKROOT:macosx:SDK_VARIANT:macos:Debug:" + shared
	twoSDKs := map[string]buildplan.Command{
		simulator: {Tool: "swift-driver-compilation", Description: shared, Outputs: []string{intermediates + "TwoSDK.build/Debug-iphonesimulator/Shared-t.build/Objects-normal/arm64/Shared.o"}},
		macos:     {Tool: "swift-driver-compilation", Description: shared, Outputs: []string{intermediates + "TwoSDK.build/Debug/Shared-t.build/Objects-normal/arm64/Shared.o"}},
	}
	sharedSubEvent := projectLogKey("SwiftCompile normal arm64 /src/Shared/Shared.swift", "Shared", "TwoSDK")
	sharedDriverRow := projectLogKey(`SwiftDriver\ Compilation Shared normal arm64 com.apple.xcode.tools.swift.compiler`, "Shared", "TwoSDK")

	coreKey := func(guid string) string {
		return fmt.Sprintf("P0:target-Core-%s-SDKROOT:macosx27.2:SDK_VARIANT:macos:Debug:%s", guid, core)
	}
	coreDriver := func(output string) buildplan.Command {
		return buildplan.Command{Tool: "swift-driver-compilation", Description: core, Outputs: []string{output}}
	}
	coreA, coreB := coreKey(strings.Repeat("ab", 32)), coreKey(strings.Repeat("cd", 32))

	for name, tc := range map[string]struct {
		rows     []string
		subEvent int
		ownRows  bool
		commands map[string]buildplan.Command
	}{
		"one target built for two SDKs": {
			rows:     []string{sharedSubEvent},
			commands: twoSDKs,
		},
		"one target built for two SDKs, its drivers with rows of their own": {
			rows:     []string{sharedDriverRow, sharedSubEvent, sharedDriverRow},
			subEvent: 1,
			ownRows:  true,
			commands: twoSDKs,
		},
		"a row with no project clause": {
			rows: []string{plannedKey("SwiftCompile normal arm64 /src/Core.swift", "Core")},
			commands: map[string]buildplan.Command{
				coreA: coreDriver(intermediates + "A.build/Debug/Core.build/Objects-normal/arm64/Core.o"),
				coreB: coreDriver(intermediates + "B.build/Debug/Core.build/Objects-normal/arm64/Core.o"),
			},
		},
		"a row of a project only a driver of unknown project may be": {
			rows: []string{projectLogKey("SwiftCompile normal arm64 /src/B/Core.swift", "Core", "B")},
			commands: map[string]buildplan.Command{
				coreA: coreDriver(intermediates + "A.build/Debug/Core.build/Objects-normal/arm64/Core.o"),
				coreB: coreDriver("/dd/Core.o"),
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			report := buildanalyzer.Report{}
			for _, row := range tc.rows {
				report.Tasks = append(report.Tasks, buildanalyzer.Task{Key: row, Ran: true})
			}

			buildanalyzer.JoinManifest(&report, buildplan.Manifest{Commands: tc.commands})

			assert.False(t, report.Tasks[tc.subEvent].Planned)
			assert.Empty(t, report.Tasks[tc.subEvent].ManifestKey)

			for key := range tc.commands {
				var represents []buildanalyzer.Task
				for _, task := range report.Tasks {
					if task.ManifestKey == key {
						represents = append(represents, task)
					}
				}
				require.Len(t, represents, 1, key)
				assert.Equal(t, tc.ownRows, represents[0].Ran, "a driver no row joins is planned-only: %s", key)
			}
		})
	}
}

func TestJoinManifest_ASwiftSubEventJoinsALoneDriverOrItsProjectsOne(t *testing.T) {
	const (
		core          = "SwiftDriver Compilation Core normal arm64 com.apple.xcode.tools.swift.compiler"
		intermediates = "/dd/Build/Intermediates.noindex/"
		subEvent      = "SwiftCompile normal arm64 /src/Core.swift"
	)
	coreKey := func(guid string) string {
		return fmt.Sprintf("P0:target-Core-%s-SDKROOT:macosx27.2:SDK_VARIANT:macos:Debug:%s", guid, core)
	}
	coreDriver := func(output string) buildplan.Command {
		return buildplan.Command{Tool: "swift-driver-compilation", Description: core, Outputs: []string{output}}
	}
	first, second := coreKey(strings.Repeat("ab", 32)), coreKey(strings.Repeat("cd", 32))

	for name, tc := range map[string]struct {
		row      string
		commands map[string]buildplan.Command
		want     string
	}{
		"a lone driver of another known project": {
			row:      projectLogKey(subEvent, "Core", "B"),
			commands: map[string]buildplan.Command{first: coreDriver(intermediates + "A.build/Debug/Core.build/Objects-normal/arm64/Core.o")},
			want:     first,
		},
		"its project's driver beside one of unknown project": {
			row: projectLogKey(subEvent, "Core", "A"),
			commands: map[string]buildplan.Command{
				first:  coreDriver("/dd/Core.o"),
				second: coreDriver(intermediates + "A.build/Debug/Core.build/Objects-normal/arm64/Core.o"),
			},
			want: second,
		},
		"a project clause that carries its path": {
			row: subEvent + " (in target 'Core' from project 'B' at path '/src/B/B.xcodeproj')",
			commands: map[string]buildplan.Command{
				first:  coreDriver(intermediates + "A.build/Debug/Core.build/Objects-normal/arm64/Core.o"),
				second: coreDriver(intermediates + "B.build/Debug/Core.build/Objects-normal/arm64/Core.o"),
			},
			want: second,
		},
	} {
		t.Run(name, func(t *testing.T) {
			report := buildanalyzer.Report{Tasks: []buildanalyzer.Task{{Key: tc.row, Ran: true}}}

			buildanalyzer.JoinManifest(&report, buildplan.Manifest{Commands: tc.commands})

			assert.True(t, report.Tasks[0].Planned)
			assert.Equal(t, tc.want, report.Tasks[0].ManifestKey)
		})
	}
}

func TestJoinManifest_AttachesSwiftSubEventsOfASpacedTargetName(t *testing.T) {
	const (
		target = "Notification Service Extension"
		desc   = "SwiftDriver Compilation " + target + " normal arm64 com.apple.xcode.tools.swift.compiler"
	)
	key := "P0:target-" + target + "-" + nukeGUID + "-:Debug:" + desc
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{
			{Key: logKey("SwiftDriver "+target+" normal arm64 com.apple.xcode.tools.swift.compiler", target), Ran: true},
			{Key: logKey(`SwiftCompile normal arm64 /src/NotificationService.swift`, target), Ran: true},
		},
	}
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{
		key: {Tool: "swift-driver-compilation", Description: desc},
	}}

	buildanalyzer.JoinManifest(&report, manifest)

	require.Len(t, report.Tasks, 2, "the driver is represented by its sub-events, so no planned-only row")
	for _, task := range report.Tasks {
		assert.True(t, task.Planned, task.Key)
		assert.Equal(t, key, task.ManifestKey, task.Key)
	}
}

func TestJoinManifest_JoinsTheRowsOfATargetNameWithAnApostrophe(t *testing.T) {
	const (
		target  = "Lowe's"
		extract = "ExtractAppIntentsMetadata"
		driver  = "SwiftDriver Compilation " + target + " normal arm64 com.apple.xcode.tools.swift.compiler"
	)
	// With a project clause, and without one, as a planned-only key has it.
	for _, signature := range []func(description, target string) string{logKey, plannedKey} {
		report := buildanalyzer.Report{
			Tasks: []buildanalyzer.Task{
				{Key: signature(extract, target), Ran: true},
				{Key: signature(`SwiftCompile normal arm64 /src/Store.swift`, target), Ran: true},
			},
		}
		manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{
			targetKey(0, target, extract): {Tool: "shell", Description: extract, Args: []string{"appintentsmetadataprocessor"}},
			targetKey(0, "Lowe", extract): {Tool: "shell", Description: extract, Args: []string{"appintentsmetadataprocessor"}},
			targetKey(0, target, driver):  {Tool: "swift-driver-compilation", Description: driver},
		}}

		buildanalyzer.JoinManifest(&report, manifest)

		assert.Equal(t, targetKey(0, target, extract), report.Tasks[0].ManifestKey, report.Tasks[0].Key)
		assert.Equal(t, targetKey(0, target, driver), report.Tasks[1].ManifestKey, report.Tasks[1].Key)
	}
}

func TestJoinManifest_PopulatesArgs(t *testing.T) {
	const ld = "Ld /dd/Nuke normal"
	args := []string{"/usr/bin/clang", "-Xlinker", "-reproducible", "-o", "/dd/Nuke"}
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{{Key: logKey(ld, "Nuke"), Ran: true}},
	}
	manifest := buildplan.Manifest{
		Commands: map[string]buildplan.Command{
			targetKey(2, "Nuke", ld): {Tool: "shell", Description: ld, Args: args},
		},
	}

	buildanalyzer.JoinManifest(&report, manifest)

	assert.Equal(t, args, report.Tasks[0].Args)
}

func TestJoinManifest_KeepsPriorityAndDescriptionOffTheManifestKey(t *testing.T) {
	const (
		ld         = "Ld /dd/Build/Products/Debug/Nuke.framework/Versions/A/Nuke normal"
		cpResource = "CpResource /dd/Build/Products/Debug/Nuke.framework/Versions/A/Resources/PrivacyInfo.xcprivacy /src/Nuke/PrivacyInfo.xcprivacy"
		createDir  = "CreateBuildDirectory /dd/Build/Products"
	)
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{{Key: logKey(ld, "Nuke"), Ran: true}},
	}
	manifest := buildplan.Manifest{
		Commands: map[string]buildplan.Command{
			targetKey(2, "Nuke", ld):         {Tool: "linker", Description: ld},
			targetKey(0, "Nuke", cpResource): {Tool: "file-copy", Description: cpResource},
			"P0:::" + createDir:              {Tool: "create-build-directory", Description: createDir},
			"unprefixed":                     {Tool: "auxiliary-file", Description: "WriteAuxiliaryFile /dd/unprefixed"},
		},
	}

	buildanalyzer.JoinManifest(&report, manifest)

	require.Len(t, report.Tasks, 4)
	ran := report.Tasks[0]
	assert.Equal(t, logKey(ld, "Nuke"), ran.Key, "a ran Task keeps its log key")
	assert.Equal(t, targetKey(2, "Nuke", ld), ran.ManifestKey)
	assert.Equal(t, 2, ran.Priority)

	plannedOnly := map[string]buildanalyzer.Task{}
	for _, task := range report.Tasks[1:] {
		assert.False(t, task.Ran)
		plannedOnly[task.ManifestKey] = task
	}
	assert.Equal(t, plannedKey(cpResource, "Nuke"), plannedOnly[targetKey(0, "Nuke", cpResource)].Key, "the SDKROOT specialization stays off the key")
	assert.Equal(t, createDir, plannedOnly["P0:::"+createDir].Key)
	assert.Equal(t, "unprefixed", plannedOnly["unprefixed"].Key, "a key that does not end in its description stays whole")
	for _, task := range plannedOnly {
		assert.Equal(t, 0, task.Priority)
	}
}

func TestJoinManifest_PlannedOnlyTaskTargetComesFromTheKeyScope(t *testing.T) {
	const desc = "ExtractAppIntentsMetadata"
	spaced := "P0:target-Notification Service Extension-" + nukeGUID + "-:Debug:" + desc
	pkg := "P0:target-cmark-gfm-PACKAGE-TARGET:cmark-gfm-SDKROOT:iphonesimulator27.2:SDK_VARIANT:iphonesimulator:Debug:" + desc
	topLevel := "P0:::CreateBuildDirectory /dd/Build/Products"
	report := buildanalyzer.Report{}
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{
		targetKey(0, "Nuke", desc): {Tool: "shell", Description: desc, Args: []string{"appintentsmetadataprocessor"}},
		spaced:                     {Tool: "shell", Description: desc, Args: []string{"appintentsmetadataprocessor"}},
		pkg:                        {Tool: "shell", Description: desc, Args: []string{"appintentsmetadataprocessor"}},
		topLevel:                   {Tool: "create-build-directory", Description: "CreateBuildDirectory /dd/Build/Products"},
	}}

	buildanalyzer.JoinManifest(&report, manifest)

	targets := map[string]string{}
	for _, task := range report.Tasks {
		targets[task.ManifestKey] = task.Target
	}
	assert.Equal(t, map[string]string{
		targetKey(0, "Nuke", desc): "Nuke",
		spaced:                     "Notification Service Extension",
		pkg:                        "cmark-gfm",
		topLevel:                   "",
	}, targets)
}

func TestJoinManifest_RepeatedDescriptionJoinsEachTargetsCommand(t *testing.T) {
	const desc = "ExtractAppIntentsMetadata"
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{
			{Key: logKey(desc, "NukeTests"), Ran: true},
			{Key: logKey(desc, "Nuke"), Ran: true},
			{Key: logKey(desc, "NukeUI"), Ran: true},
		},
	}
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{
		targetKey(0, "Nuke", desc):      {Tool: "shell", Description: desc, Args: []string{"appintentsmetadataprocessor"}, Outputs: []string{"/dd/Nuke.appintents"}},
		targetKey(0, "NukeTests", desc): {Tool: "shell", Description: desc, Args: []string{"appintentsmetadataprocessor"}, Outputs: []string{"/dd/NukeTests.appintents"}},
	}}

	buildanalyzer.JoinManifest(&report, manifest)

	require.Len(t, report.Tasks, 3, "both commands ran, so none is appended as planned-only")
	assert.Equal(t, targetKey(0, "NukeTests", desc), report.Tasks[0].ManifestKey)
	assert.Equal(t, []string{"/dd/NukeTests.appintents"}, report.Tasks[0].Outputs)
	assert.Equal(t, targetKey(0, "Nuke", desc), report.Tasks[1].ManifestKey)
	assert.Equal(t, []string{"/dd/Nuke.appintents"}, report.Tasks[1].Outputs)
	assert.False(t, report.Tasks[2].Planned, "another target's command is not this row's")
}

func TestJoinManifest_ARowOrCommandWithoutATargetMatchesAnyTarget(t *testing.T) {
	const (
		extract   = "ExtractAppIntentsMetadata"
		statCache = "ClangStatCache /usr/bin/clang-stat-cache /sdk /dd/sdk.sdkstatcache"
	)
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{
			{Key: extract, Ran: true},
			{Key: extract, Ran: true},
			{Key: logKey(statCache, "App"), Ran: true},
		},
	}
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{
		targetKey(0, "App", extract):    {Tool: "shell", Description: extract, Args: []string{"appintentsmetadataprocessor"}},
		targetKey(0, "Widget", extract): {Tool: "shell", Description: extract, Args: []string{"appintentsmetadataprocessor"}},
		"P0:::" + statCache:             {Tool: "shell", Description: statCache, Args: []string{"/usr/bin/clang-stat-cache"}},
	}}

	buildanalyzer.JoinManifest(&report, manifest)

	require.Len(t, report.Tasks, 3, "every command ran, so none is appended as planned-only")
	assert.Equal(t, targetKey(0, "App", extract), report.Tasks[0].ManifestKey)
	assert.Equal(t, targetKey(0, "Widget", extract), report.Tasks[1].ManifestKey, "the repeated row takes the command no earlier row matched")
	assert.Equal(t, "P0:::"+statCache, report.Tasks[2].ManifestKey)
}

func TestJoinManifest_ATargetsOwnRowJoinsItsCommandBeforeAnUntargetedRow(t *testing.T) {
	const (
		extract   = "ExtractAppIntentsMetadata"
		statCache = "ClangStatCache /usr/bin/clang-stat-cache /sdk /dd/sdk.sdkstatcache"
	)
	extractCmd := buildplan.Command{Tool: "shell", Description: extract, Args: []string{"appintentsmetadataprocessor"}}
	statCacheCmd := buildplan.Command{Tool: "shell", Description: statCache, Args: []string{"/usr/bin/clang-stat-cache"}}

	for name, tc := range map[string]struct {
		rows     []string
		commands map[string]buildplan.Command
		want     []string
	}{
		"an untargeted row ahead of a target's row": {
			rows:     []string{extract, logKey(extract, "App")},
			commands: map[string]buildplan.Command{targetKey(0, "App", extract): extractCmd, targetKey(0, "Widget", extract): extractCmd},
			want:     []string{targetKey(0, "Widget", extract), targetKey(0, "App", extract)},
		},
		"an untargeted command ahead of a target's command": {
			rows:     []string{logKey(statCache, "App"), statCache},
			commands: map[string]buildplan.Command{"P0:::" + statCache: statCacheCmd, targetKey(0, "App", statCache): statCacheCmd},
			want:     []string{targetKey(0, "App", statCache), "P0:::" + statCache},
		},
	} {
		t.Run(name, func(t *testing.T) {
			report := buildanalyzer.Report{}
			for _, row := range tc.rows {
				report.Tasks = append(report.Tasks, buildanalyzer.Task{Key: row, Ran: true})
			}

			buildanalyzer.JoinManifest(&report, buildplan.Manifest{Commands: tc.commands})

			require.Len(t, report.Tasks, len(tc.rows), "every command ran, so none is appended as planned-only")
			for i, want := range tc.want {
				assert.Equal(t, want, report.Tasks[i].ManifestKey, "row %d", i)
			}
		})
	}
}

func TestJoinManifest_SameTargetTwiceTakesTheNextUnmatchedCommand(t *testing.T) {
	const desc = "SwiftDriver Compilation CasePathsMacros normal arm64 com.apple.xcode.tools.swift.compiler"
	scope := "P0:target-CasePathsMacros-PACKAGE-TARGET:CasePathsMacros-SDKROOT:"
	macos := scope + "macosx:SDK_VARIANT:macos:Debug:" + desc
	simulator := scope + "iphonesimulator27.2:SDK_VARIANT:iphonesimulator:Debug:" + desc
	row := `SwiftDriver\ Compilation CasePathsMacros normal arm64 com.apple.xcode.tools.swift.compiler (in target 'CasePathsMacros' from project 'swift-case-paths')`
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{{Key: row, Ran: true}, {Key: row, Ran: true}, {Key: row, Ran: true}},
	}
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{
		macos:     {Tool: "swift-driver-compilation", Description: desc, Outputs: []string{"/dd/macos/CasePathsMacros"}},
		simulator: {Tool: "swift-driver-compilation", Description: desc, Inputs: []string{"/dd/macos/CasePathsMacros"}},
	}}

	buildanalyzer.JoinManifest(&report, manifest)

	require.Len(t, report.Tasks, 3, "both commands ran, so none is appended as planned-only")
	assert.ElementsMatch(t, []string{macos, simulator}, []string{report.Tasks[0].ManifestKey, report.Tasks[1].ManifestKey})
	assert.Equal(t, report.Tasks[0].ManifestKey, report.Tasks[0].Key, "two commands' rows of one signature take their manifest keys")
	assert.Equal(t, report.Tasks[1].ManifestKey, report.Tasks[1].Key, "two commands' rows of one signature take their manifest keys")
	assert.Equal(t, row, report.Tasks[2].Key, "a row with no command keeps its signature")
	assert.Equal(t, []buildanalyzer.Dependency{{From: macos, To: simulator}}, report.Dependencies)

	tasksByKey := map[string]int{}
	for _, task := range report.Tasks {
		tasksByKey[task.Key]++
	}
	for _, dep := range report.Dependencies {
		assert.Equal(t, 1, tasksByKey[dep.From], "edge source %q names one task", dep.From)
		assert.Equal(t, 1, tasksByKey[dep.To], "edge target %q names one task", dep.To)
	}
}

const (
	simulatorSDK = "iphonesimulator27.0:SDK_VARIANT:iphonesimulator"
	macosSDK     = "macosx:SDK_VARIANT:macos"
)

// sharedKey is the Shared package target's llbuild key for a task it runs for sdk.
func sharedKey(priority int, sdk, description string) string {
	return fmt.Sprintf("P%d:target-Shared-PACKAGE-TARGET:Shared-SDKROOT:%s:Debug:%s", priority, sdk, description)
}

// twoSDKKeys are one package target's manifest keys for a command it runs for the simulator and macOS.
func twoSDKKeys(description string) (string, string) {
	return sharedKey(0, simulatorSDK, description), sharedKey(2, macosSDK, description)
}

// Description and target pair same-signature rows with commands in key order; the llbuild key names each row's own.
func TestJoinManifest_ARowJoinsTheCommandItsLLBuildKeyNames(t *testing.T) {
	const intents = "ExtractAppIntentsMetadata"
	simulator, macos := twoSDKKeys(intents)
	row := buildanalyzer.Task{Key: projectLogKey(intents, "Shared", "TwoSDK"), Ran: true}
	report := buildanalyzer.Report{Tasks: []buildanalyzer.Task{
		buildanalyzer.WithLLBuildKey(row, macos),
		buildanalyzer.WithLLBuildKey(row, simulator),
	}}
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{
		simulator: {Tool: "shell", Description: intents, Args: []string{"simulator"}, Outputs: []string{"/dd/Debug-iphonesimulator/Shared.appintents"}},
		macos:     {Tool: "shell", Description: intents, Args: []string{"macos"}, Outputs: []string{"/dd/Debug/Shared.appintents"}},
	}}

	buildanalyzer.JoinManifest(&report, manifest)

	require.Len(t, report.Tasks, 2, "both commands ran")
	for i, want := range []struct {
		key      string
		priority int
		args     string
	}{{macos, 2, "macos"}, {simulator, 0, "simulator"}} {
		assert.Equal(t, want.key, report.Tasks[i].ManifestKey)
		assert.Equal(t, want.priority, report.Tasks[i].Priority)
		assert.Equal(t, []string{want.args}, report.Tasks[i].Args)
		assert.Equal(t, manifest.Commands[want.key].Outputs, report.Tasks[i].Outputs)
	}
}

func TestJoinManifest_ARowWhoseKeyNamesNoCommandJoinsByDescription(t *testing.T) {
	const ld = "Ld /dd/Nuke normal"
	key := targetKey(2, "Nuke", ld)
	report := buildanalyzer.Report{Tasks: []buildanalyzer.Task{
		buildanalyzer.WithLLBuildKey(buildanalyzer.Task{Key: logKey(ld, "Nuke"), Ran: true}, targetKey(2, "Nuke", "Ld /elsewhere")),
	}}

	buildanalyzer.JoinManifest(&report, buildplan.Manifest{Commands: map[string]buildplan.Command{key: {Tool: "linker", Description: ld}}})

	require.Len(t, report.Tasks, 1)
	assert.Equal(t, key, report.Tasks[0].ManifestKey)
}

// Keyed rows join first, so an earlier row matched by description can't take a keyed row's command.
func TestJoinManifest_ADescriptionMatchLeavesAKeyedRowsCommand(t *testing.T) {
	const driver = "SwiftDriver Compilation Shared normal arm64 com.apple.xcode.tools.swift.compiler"
	simulator, macos := twoSDKKeys(driver)
	row := buildanalyzer.Task{Key: projectLogKey(`SwiftDriver\ Compilation Shared normal arm64 com.apple.xcode.tools.swift.compiler`, "Shared", "TwoSDK"), Ran: true}
	report := buildanalyzer.Report{Tasks: []buildanalyzer.Task{row, buildanalyzer.WithLLBuildKey(row, simulator)}}

	buildanalyzer.JoinManifest(&report, buildplan.Manifest{Commands: map[string]buildplan.Command{
		simulator: {Tool: "swift-driver-compilation", Description: driver},
		macos:     {Tool: "swift-driver-compilation", Description: driver},
	}})

	require.Len(t, report.Tasks, 2)
	assert.Equal(t, macos, report.Tasks[0].ManifestKey)
	assert.Equal(t, simulator, report.Tasks[1].ManifestKey)
}

func TestJoinManifest_ARepeatOfAKeyedRowJoinsNoOtherCommand(t *testing.T) {
	const intents = "ExtractAppIntentsMetadata"
	simulator, macos := twoSDKKeys(intents)
	row := buildanalyzer.WithLLBuildKey(buildanalyzer.Task{Key: projectLogKey(intents, "Shared", "TwoSDK"), Ran: true}, simulator)
	report := buildanalyzer.Report{Tasks: []buildanalyzer.Task{row, row}}

	buildanalyzer.JoinManifest(&report, buildplan.Manifest{Commands: map[string]buildplan.Command{
		simulator: {Tool: "shell", Description: intents},
		macos:     {Tool: "shell", Description: intents},
	}})

	require.Len(t, report.Tasks, 3, "the macOS command is appended as planned-only")
	assert.Equal(t, simulator, report.Tasks[0].ManifestKey)
	assert.False(t, report.Tasks[1].Planned)
	assert.Equal(t, macos, report.Tasks[2].ManifestKey)
	assert.False(t, report.Tasks[2].Ran)
}

// sharedDrivers are the Shared target's plain and Requirements drivers for both SDKs, all under one project.
func sharedDrivers(variantArch string) map[string]buildplan.Command {
	commands := map[string]buildplan.Command{}
	for sdk, dir := range map[string]string{simulatorSDK: "Debug-iphonesimulator", macosSDK: "Debug"} {
		outputs := []string{"/dd/Build/Intermediates.noindex/TwoSDK.build/" + dir + "/Shared-t.build/Objects-" + strings.ReplaceAll(variantArch, " ", "/") + "/Shared.o"}
		for _, driver := range []struct{ tool, description string }{
			{"swift-driver-compilation", "SwiftDriver Compilation Shared " + variantArch + " com.apple.xcode.tools.swift.compiler"},
			{"swift-driver-compilation-requirement", "SwiftDriver Compilation Requirements Shared " + variantArch + " com.apple.xcode.tools.swift.compiler"},
		} {
			commands[sharedKey(2, sdk, driver.description)] = buildplan.Command{Tool: driver.tool, Description: driver.description, Outputs: outputs}
		}
	}

	return commands
}

// The two SDKs' drivers share a project; a row's key scope tells them apart, its `P<N>:` aside.
func TestJoinManifest_ASwiftSubEventJoinsTheDriverOfItsKeyScope(t *testing.T) {
	const (
		compile  = "SwiftCompile normal arm64 Compiling Shared.swift /src/Shared.swift"
		emit     = "SwiftEmitModule normal arm64 Emitting module for Shared"
		planning = "SwiftDriver Shared normal arm64 com.apple.xcode.tools.swift.compiler"
		plain    = "SwiftDriver Compilation Shared normal arm64 com.apple.xcode.tools.swift.compiler"
		reqs     = "SwiftDriver Compilation Requirements Shared normal arm64 com.apple.xcode.tools.swift.compiler"
	)
	rows := []struct {
		signature, description string
		priority               int
		driver                 string
	}{
		{`SwiftCompile normal arm64 Compiling\ Shared.swift /src/Shared.swift`, compile, 0, plain},
		{`SwiftEmitModule normal arm64 Emitting\ module\ for\ Shared`, emit, 0, reqs},
		{planning, planning, 2, plain},
	}

	var (
		report buildanalyzer.Report
		want   []string
	)
	for _, sdk := range []string{macosSDK, simulatorSDK} {
		for _, row := range rows {
			task := buildanalyzer.Task{Key: projectLogKey(row.signature, "Shared", "TwoSDK"), Ran: true}
			report.Tasks = append(report.Tasks, buildanalyzer.WithLLBuildKey(task, sharedKey(row.priority, sdk, row.description)))
			want = append(want, sharedKey(2, sdk, row.driver))
		}
	}

	buildanalyzer.JoinManifest(&report, buildplan.Manifest{Commands: sharedDrivers("normal arm64")})

	for i, key := range want {
		assert.True(t, report.Tasks[i].Planned, report.Tasks[i].Key)
		assert.Equal(t, key, report.Tasks[i].ManifestKey, report.Tasks[i].Key)
	}
}

// A scope no driver has, or none at all, leaves the choice to the project, as without one.
func TestJoinManifest_ASwiftSubEventOfAScopeNoDriverHasJoinsItsProjectsDriver(t *testing.T) {
	const (
		core          = "SwiftDriver Compilation Core normal arm64 com.apple.xcode.tools.swift.compiler"
		intermediates = "/dd/Build/Intermediates.noindex/"
	)
	coreKey := func(sdk string) string {
		return fmt.Sprintf("P2:target-Core-%s-SDKROOT:%s:Debug:%s", nukeGUID, sdk, core)
	}
	a, b := coreKey(simulatorSDK), coreKey(macosSDK)
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{
		a: {Tool: "swift-driver-compilation", Description: core, Outputs: []string{intermediates + "A.build/Debug/Core.build/Objects-normal/arm64/Core.o"}},
		b: {Tool: "swift-driver-compilation", Description: core, Outputs: []string{intermediates + "B.build/Debug/Core.build/Objects-normal/arm64/Core.o"}},
	}}
	const compile = "SwiftCompile normal arm64 Compiling Core.swift /src/Core.swift"
	row := buildanalyzer.Task{Key: projectLogKey(`SwiftCompile normal arm64 Compiling\ Core.swift /src/Core.swift`, "Core", "B"), Ran: true}
	report := buildanalyzer.Report{Tasks: []buildanalyzer.Task{
		buildanalyzer.WithLLBuildKey(row, fmt.Sprintf("P0:target-Core-%s-SDKROOT:watchos:Debug:%s", nukeGUID, compile)),
	}}

	buildanalyzer.JoinManifest(&report, manifest)

	assert.Equal(t, b, report.Tasks[0].ManifestKey)
}

// The key scope is the build's own record of which driver ran a row, so it outranks the project its signature names.
func TestJoinManifest_ASwiftSubEventsKeyScopeOutranksItsProject(t *testing.T) {
	const (
		core          = "SwiftDriver Compilation Core normal arm64 com.apple.xcode.tools.swift.compiler"
		compile       = "SwiftCompile normal arm64 Compiling Core.swift /src/Core.swift"
		intermediates = "/dd/Build/Intermediates.noindex/"
	)
	coreKey := func(priority int, sdk, description string) string {
		return fmt.Sprintf("P%d:target-Core-%s-SDKROOT:%s:Debug:%s", priority, nukeGUID, sdk, description)
	}
	a, b := coreKey(2, simulatorSDK, core), coreKey(2, macosSDK, core)
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{
		a: {Tool: "swift-driver-compilation", Description: core, Outputs: []string{intermediates + "A.build/Debug/Core.build/Objects-normal/arm64/Core.o"}},
		b: {Tool: "swift-driver-compilation", Description: core, Outputs: []string{intermediates + "B.build/Debug/Core.build/Objects-normal/arm64/Core.o"}},
	}}
	row := buildanalyzer.Task{Key: projectLogKey(`SwiftCompile normal arm64 Compiling\ Core.swift /src/Core.swift`, "Core", "A"), Ran: true}
	report := buildanalyzer.Report{Tasks: []buildanalyzer.Task{buildanalyzer.WithLLBuildKey(row, coreKey(0, macosSDK, compile))}}

	buildanalyzer.JoinManifest(&report, manifest)

	assert.Equal(t, b, report.Tasks[0].ManifestKey)
}

func TestJoinManifest_ASwiftSubEventJoinsALoneDriverOfAnotherScope(t *testing.T) {
	const compile = "SwiftCompile normal arm64 Compiling Shared.swift /src/Shared.swift"
	macos := sharedKey(2, macosSDK, "SwiftDriver Compilation Shared normal arm64 com.apple.xcode.tools.swift.compiler")
	commands := sharedDrivers("normal arm64")
	report := buildanalyzer.Report{Tasks: []buildanalyzer.Task{buildanalyzer.WithLLBuildKey(
		buildanalyzer.Task{Key: projectLogKey(`SwiftCompile normal arm64 Compiling\ Shared.swift /src/Shared.swift`, "Shared", "TwoSDK"), Ran: true},
		sharedKey(0, simulatorSDK, compile),
	)}}

	buildanalyzer.JoinManifest(&report, buildplan.Manifest{Commands: map[string]buildplan.Command{macos: commands[macos]}})

	assert.Equal(t, macos, report.Tasks[0].ManifestKey)
}

func TestJoinManifest_ARowWhoseCommandsAreAllTakenStaysUnmatched(t *testing.T) {
	const desc = "ExtractAppIntentsMetadata"
	row := buildanalyzer.Task{Key: logKey(desc, "Nuke"), Ran: true}
	report := buildanalyzer.Report{Tasks: []buildanalyzer.Task{row, row}}
	producer := targetKey(0, "Nuke", desc)
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{
		producer:                  {Tool: "shell", Description: desc, Args: []string{"appintentsmetadataprocessor"}, Outputs: []string{"/dd/Nuke.appintents"}},
		targetKey(0, "App", desc): {Tool: "shell", Description: desc, Args: []string{"appintentsmetadataprocessor"}, Inputs: []string{"/dd/Nuke.appintents"}},
	}}

	buildanalyzer.JoinManifest(&report, manifest)

	require.Len(t, report.Tasks, 3, "only the other target's command is appended as planned-only")
	assert.Equal(t, producer, report.Tasks[0].ManifestKey)
	assert.Equal(t, producer, report.Tasks[0].Key, "the command's row shares its signature with the unmatched row, so it takes its manifest key")
	assert.Equal(t, row, report.Tasks[1], "a command joins one row only, and the unmatched row keeps its signature")
	require.Equal(t, []buildanalyzer.Dependency{{From: producer, To: plannedKey(desc, "App")}}, report.Dependencies)

	tasksByKey := map[string]int{}
	for _, task := range report.Tasks {
		tasksByKey[task.Key]++
	}
	assert.Equal(t, 1, tasksByKey[report.Dependencies[0].From], "the edge's source names one task")
}

func TestJoinManifest_PlannedOnlyKeyFallsBackToTheManifestKeyOnACollision(t *testing.T) {
	const (
		desc     = "ExtractAppIntentsMetadata"
		createBD = "CreateBuildDirectory /dd/Build/Products"
	)
	sdkKey := func(target, sdk string) string {
		return fmt.Sprintf("P0:target-%s-%s-SDKROOT:%s:SDK_VARIANT:%s:Debug:%s", target, nukeGUID, sdk, sdk, desc)
	}
	pkgKey := func(kind string) string {
		return "P0:target-cmark-PACKAGE-" + kind + ":cmark-SDKROOT:macosx:SDK_VARIANT:macos:Debug:" + desc
	}
	otherProject := "P0:target-Core-" + strings.Repeat("ab", 32) + "-SDKROOT:macosx:SDK_VARIANT:macos:Debug:" + desc
	report := buildanalyzer.Report{
		// No project clause, so the planned-only twin of the command it matches would share its key.
		Tasks: []buildanalyzer.Task{{Key: plannedKey(desc, "Solo"), Ran: true}},
	}
	extract := buildplan.Command{Tool: "shell", Description: desc, Args: []string{"appintentsmetadataprocessor"}}
	producer, consumer := extract, extract
	producer.Outputs = []string{"/dd/App.appintents"}
	consumer.Inputs = []string{"/dd/App.appintents"}
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{
		targetKey(0, "App", desc):             producer,
		"P0:::" + createBD:                    {Tool: "create-build-directory", Description: createBD},
		sdkKey("Nuke", "iphonesimulator27.2"): consumer,
		sdkKey("Nuke", "macosx27.2"):          extract,
		targetKey(0, "Core", desc):            extract,
		otherProject:                          extract,
		pkgKey("PRODUCT"):                     extract,
		pkgKey("TARGET"):                      extract,
		sdkKey("Solo", "iphonesimulator27.2"): extract,
		sdkKey("Solo", "macosx27.2"):          extract,
	}}

	buildanalyzer.JoinManifest(&report, manifest)

	require.Equal(t, sdkKey("Solo", "iphonesimulator27.2"), report.Tasks[0].ManifestKey)
	keys := map[string]string{}
	for _, task := range report.Tasks[1:] {
		keys[task.ManifestKey] = task.Key
	}
	assert.Equal(t, map[string]string{
		targetKey(0, "App", desc):             plannedKey(desc, "App"),
		"P0:::" + createBD:                    createBD,
		sdkKey("Nuke", "iphonesimulator27.2"): sdkKey("Nuke", "iphonesimulator27.2"),
		sdkKey("Nuke", "macosx27.2"):          sdkKey("Nuke", "macosx27.2"),
		targetKey(0, "Core", desc):            targetKey(0, "Core", desc),
		otherProject:                          otherProject,
		pkgKey("PRODUCT"):                     pkgKey("PRODUCT"),
		pkgKey("TARGET"):                      pkgKey("TARGET"),
		sdkKey("Solo", "macosx27.2"):          sdkKey("Solo", "macosx27.2"),
	}, keys)
	assert.Equal(t, []buildanalyzer.Dependency{{From: plannedKey(desc, "App"), To: sdkKey("Nuke", "iphonesimulator27.2")}}, report.Dependencies)
}

func TestJoinManifest_DependencyEndpointsAreTaskKeys(t *testing.T) {
	const (
		compile = "SwiftDriver Compilation Nuke normal arm64 com.apple.xcode.tools.swift.compiler"
		ld      = "Ld /dd/Nuke.framework/Versions/A/Nuke normal"
		sign    = "CodeSign /dd/Nuke.framework/Versions/A"
	)
	subEvent := logKey("SwiftCompile normal arm64 /src/Nuke/ImagePipeline.swift", "Nuke")
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{{Key: subEvent, Ran: true}, {Key: logKey(ld, "Nuke"), Ran: true}},
	}
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{
		targetKey(0, "Nuke", compile): {Tool: "swift-driver-compilation", Description: compile, Outputs: []string{"/dd/ImagePipeline.o"}},
		targetKey(2, "Nuke", ld):      {Tool: "linker", Description: ld, Inputs: []string{"/dd/ImagePipeline.o"}, Outputs: []string{"/dd/Nuke"}},
		targetKey(0, "Nuke", sign):    {Tool: "code-sign-task", Description: sign, Inputs: []string{"/dd/Nuke"}},
	}}

	buildanalyzer.JoinManifest(&report, manifest)

	require.Len(t, report.Tasks, 3, "the codesign command is appended as planned-only")
	keys := map[string]bool{}
	for _, task := range report.Tasks {
		keys[task.Key] = true
	}
	for _, dep := range report.Dependencies {
		assert.True(t, keys[dep.From], "edge source %q is no Task.Key", dep.From)
		assert.True(t, keys[dep.To], "edge target %q is no Task.Key", dep.To)
	}
	assert.ElementsMatch(t, []buildanalyzer.Dependency{
		{From: subEvent, To: logKey(ld, "Nuke")},
		{From: logKey(ld, "Nuke"), To: plannedKey(sign, "Nuke")},
	}, report.Dependencies)
}
