//go:build unit

package activitylog_test

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcactivitylog/slf/slftest"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/activitylog"
)

// Fixtures shaped like Xcode 27.0 and 27.3 xcodebuild logs of failed, stopped and successful builds.

type status int

const (
	succeeded status = iota
	failed
	cancelled
)

// ints are the status ints Xcode 27 writes for s.
func (s status) ints() []int64 {
	switch s {
	case failed:
		return []int64{1, 0, 0, 0}
	case cancelled:
		return []int64{1, 1, 0, 0}
	case succeeded:
	}

	return []int64{0, 0, 0, 0}
}

// cliBuild is an xcodebuild log's root, with the package-preparation section and dependency graph every build starts with.
func cliBuild(st status, tasks ...slftest.Section) slftest.Section {
	const title = "Building project Batch with scheme BatchLib and configuration Debug"

	return slftest.Section{
		Class:     "IDECommandLineBuildLog",
		Title:     title,
		Signature: title,
		Started:   treeBase,
		Stopped:   treeBase + 30,
		Ints:      st.ints(),
		Children: append([]slftest.Section{
			{Class: "IDEActivityLogSection", Title: "Prepare packages", Signature: "e30=", Started: treeBase, Stopped: treeBase + 0.001},
			{
				Title:     "Compute target dependency graph",
				Signature: "ComputeTargetDependencyGraph",
				Started:   treeBase + 0.01,
				Stopped:   treeBase + 0.02,
				Text:      "note: Building targets in dependency order\r",
				Messages:  []slftest.Message{{Title: "Building targets in dependency order", Type: "com.apple.dt.IDE.diagnostic", Category: "Notice"}},
			},
		}, tasks...),
	}
}

func swiftCompile(file string, st status, msgs ...slftest.Message) slftest.Section {
	return slftest.Section{
		Title:     "Compile " + file,
		Signature: "SwiftCompile normal arm64 /src/Sources/" + file + " (in target 'BatchLib' from project 'Batch')",
		Started:   treeBase + 2,
		Stopped:   treeBase + 3,
		Ints:      st.ints(),
		Messages:  msgs,
	}
}

func swiftDiagnostic(severity int64, title, file string, line, column int64) slftest.Message {
	url := "file:///src/Sources/" + file

	return slftest.Message{
		Title:     title,
		Severity:  severity,
		Type:      "com.apple.dt.IDE.diagnostic",
		Category:  "Swift Compiler Error",
		Location:  &slftest.Location{URL: url, StartingLine: line, StartingColumn: column, EndingLine: line, EndingColumn: column, CharacterRangeEnd: -1},
		Secondary: []slftest.Location{{URL: url, StartingLine: line, StartingColumn: column, EndingLine: line, EndingColumn: column + 12, CharacterRangeEnd: -1}},
	}
}

// commandIndex is the index of the command whose signature is signature.
func commandIndex(t *testing.T, log activitylog.Log, signature string) int {
	t.Helper()

	for i, cmd := range log.Commands {
		if cmd.Signature == signature {
			return i
		}
	}
	require.Failf(t, "no command", "%q", signature)

	return -1
}

// A batch compile with an error: the batch and the erring file fail, the batch's other file is cancelled.
func TestRead_FailedBatchCompile(t *testing.T) {
	file07 := swiftCompile("File07.swift", failed, swiftDiagnostic(2, "Cannot convert value of type 'String' to specified type 'Int'", "File07.swift", 14, 21))
	file08 := swiftCompile("File08.swift", cancelled)
	batch := slftest.Section{
		Title:            "Compiling File07.swift, File08.swift",
		Signature:        `SwiftCompile normal arm64 Compiling\ File07.swift,\ File08.swift (in target 'BatchLib' from project 'Batch')`,
		Started:          treeBase + 1,
		Stopped:          treeBase + 4,
		Text:             "/src/Sources/File07.swift:15:22: error: cannot convert value of type 'String' to specified type 'Int'\r",
		XCBuildSignature: hex.EncodeToString(append([]byte{0x00}, "P0:target-BatchLib-abc:Debug:SwiftCompile normal arm64 Compiling File07.swift, File08.swift"...)),
		Ints:             failed.ints(),
		Children:         []slftest.Section{file07, file08},
	}
	file03 := swiftCompile("File03.swift", succeeded, swiftDiagnostic(1, "Initialization of variable 'unusedButMutable' was never used", "File03.swift", 14, 8))

	log := readTree(t, slftest.TreeLog(t, cliBuild(failed, batch, file03)))

	b := commandIndex(t, log, batch.Signature)
	assert.True(t, log.Commands[b].Failed)
	assert.Equal(t, activitylog.NoParent, log.Commands[b].Parent)
	assert.Equal(t, batch.Text, log.Commands[b].Output)
	assert.Equal(t, "P0:target-BatchLib-abc:Debug:SwiftCompile normal arm64 Compiling File07.swift, File08.swift", log.Commands[b].LLBuildKey)
	assert.Empty(t, log.Commands[b].Messages)

	f07 := log.Commands[commandIndex(t, log, file07.Signature)]
	assert.Equal(t, b, f07.Parent)
	assert.True(t, f07.Failed)
	assert.Equal(t, []activitylog.Message{{Severity: 2, Title: "Cannot convert value of type 'String' to specified type 'Int'", URL: "file:///src/Sources/File07.swift", Line: 15, Column: 22}}, f07.Messages)

	f08 := log.Commands[commandIndex(t, log, file08.Signature)]
	assert.Equal(t, b, f08.Parent)
	assert.False(t, f08.Failed)
	assert.True(t, f08.Cancelled)

	f03 := log.Commands[commandIndex(t, log, file03.Signature)]
	assert.False(t, f03.Failed)
	assert.Equal(t, []activitylog.Message{{Severity: 1, Title: "Initialization of variable 'unusedButMutable' was never used", URL: "file:///src/Sources/File03.swift", Line: 15, Column: 9}}, f03.Messages)
}

// A run script phase that exits 1 fails with its output as notes and its error: line as an error; a task in flight is cancelled.
func TestRead_FailedScriptPhase(t *testing.T) {
	statCache := slftest.Section{Title: "Write stat cache", Signature: "ClangStatCache /Xcode.app/usr/bin/clang-stat-cache", Started: treeBase + 1, Stopped: treeBase + 2, Ints: cancelled.ints()}
	script := slftest.Section{
		Title:     "Run custom shell script 'Failing Script'",
		Signature: `PhaseScriptExecution Failing\ Script /dd/Script-1.sh (in target 'ScriptTool' from project 'ScriptFail')`,
		Started:   treeBase + 1,
		Stopped:   treeBase + 1.5,
		Text:      "stdout line 1: starting failing script\rerror: custom script error message\r",
		Ints:      failed.ints(),
		Messages: []slftest.Message{
			{Title: "stdout line 1: starting failing script", Type: "com.apple.dt.IDE.diagnostic", Category: "Notice"},
			{Title: "custom script error message", Severity: 2, Type: "com.apple.dt.IDE.diagnostic", Category: "Error"},
		},
	}
	root := cliBuild(failed, statCache, script)
	root.Text = "note: Run script build phase 'Failing Script' will be run during every build\r"
	root.Messages = []slftest.Message{{Title: "Run script build phase 'Failing Script' will be run during every build", Category: "Notice"}}

	log := readTree(t, slftest.TreeLog(t, root))

	s := log.Commands[commandIndex(t, log, script.Signature)]
	assert.True(t, s.Failed)
	assert.Equal(t, script.Text, s.Output)
	assert.Equal(t, []activitylog.Message{
		{Title: "stdout line 1: starting failing script"},
		{Severity: 2, Title: "custom script error message"},
	}, s.Messages)

	c := log.Commands[commandIndex(t, log, statCache.Signature)]
	assert.True(t, c.Cancelled)
	assert.False(t, c.Failed)
}

// A signing error fails the build before any task: the error is the root's, on its project, and no command fails.
func TestRead_ProjectLevelError(t *testing.T) {
	root := cliBuild(failed, slftest.CreateBuildDescription("9038d0b2a349c0f18f08fc61b5174b2e", treeBase+0.1))
	root.Text = "/src/SignFail.xcodeproj: error: No profile for team 'ABCDE12345' matching 'NoSuchProfile' found\r"
	root.Messages = []slftest.Message{{
		Title:    "No profile for team 'ABCDE12345' matching 'NoSuchProfile' found",
		Severity: 2,
		Type:     "com.apple.dt.IDE.diagnostic",
		Location: &slftest.Location{Class: "Xcode3ProjectDocumentLocation", URL: "file:///src/SignFail.xcodeproj/"},
		Category: "Error",
	}}

	log := readTree(t, slftest.TreeLog(t, root))

	assert.Equal(t, "9038d0b2a349c0f18f08fc61b5174b2e", log.Build.DescriptionHash)
	for _, cmd := range log.Commands {
		assert.False(t, cmd.Failed, cmd.Signature)
		for _, msg := range cmd.Messages {
			assert.NotEqual(t, 2, msg.Severity, cmd.Signature)
		}
	}
}

// A build stopped mid-compile: the root and every batch in flight, with its files, are cancelled, and nothing failed.
func TestRead_StoppedBuild(t *testing.T) {
	batch := slftest.Section{
		Title:     "Compiling Slow001.swift, Slow002.swift",
		Signature: `SwiftCompile normal arm64 Compiling\ Slow001.swift,\ Slow002.swift (in target 'CancelLib' from project 'CancelProj')`,
		Started:   treeBase + 1,
		Stopped:   treeBase + 5,
		Ints:      cancelled.ints(),
		Children:  []slftest.Section{swiftCompile("Slow001.swift", cancelled), swiftCompile("Slow002.swift", cancelled)},
	}

	log := readTree(t, slftest.TreeLog(t, cliBuild(cancelled, swiftCompile("Done.swift", succeeded), batch)))

	b := commandIndex(t, log, batch.Signature)
	for _, i := range []int{b, b + 1, b + 2} {
		assert.True(t, log.Commands[i].Cancelled, log.Commands[i].Signature)
		assert.False(t, log.Commands[i].Failed, log.Commands[i].Signature)
	}
	assert.Equal(t, b, log.Commands[b+1].Parent)
	assert.Equal(t, b, log.Commands[b+2].Parent)
	assert.False(t, log.Commands[commandIndex(t, log, swiftCompile("Done.swift", succeeded).Signature)].Cancelled)
}
