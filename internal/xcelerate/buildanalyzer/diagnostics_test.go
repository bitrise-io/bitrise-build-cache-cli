//go:build unit

package buildanalyzer_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcactivitylog/slf/slftest"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
)

const (
	diagBase = 812533954.0
	batchLib = " (in target 'BatchLib' from project 'Batch')"
)

var (
	failedInts    = []int64{1, 0, 0, 0} //nolint:gochecknoglobals
	cancelledInts = []int64{1, 1, 0, 0} //nolint:gochecknoglobals
)

func swiftDiagnostic(severity int64, title, file string, line, column int64) slftest.Message {
	return slftest.Message{
		Title:       title,
		Severity:    severity,
		Location:    &slftest.Location{URL: "file:///src/Sources/" + file, StartingLine: line, StartingColumn: column, EndingLine: line, EndingColumn: column, CharacterRangeEnd: -1},
		SubMessages: []slftest.Message{{Title: "a sub-message", Severity: severity}},
	}
}

// batchErrorLog is shaped like Xcode's log of a batch compile one of whose files has an error.
func batchErrorLog(t *testing.T, version int64) string {
	t.Helper()

	batch := slftest.Section{
		Title:     "Compiling File07.swift, File08.swift",
		Signature: `SwiftCompile normal arm64 Compiling\ File07.swift,\ File08.swift` + batchLib,
		Started:   diagBase + 1,
		Stopped:   diagBase + 4,
		Text:      "/src/Sources/File07.swift:15:22: error: cannot convert value of type 'String' to specified type 'Int'\r",
		Ints:      failedInts,
		Children: []slftest.Section{
			{
				Title:     "Compile File07.swift",
				Signature: "SwiftCompile normal arm64 /src/Sources/File07.swift" + batchLib,
				Ints:      failedInts,
				Messages:  []slftest.Message{swiftDiagnostic(2, "Cannot convert value of type 'String' to specified type 'Int'", "File07.swift", 14, 21)},
			},
			{Title: "Compile File08.swift", Signature: "SwiftCompile normal arm64 /src/Sources/File08.swift" + batchLib, Ints: cancelledInts, Text: "stopped\r"},
		},
	}
	file03 := slftest.Section{
		Title:     "Compile File03.swift",
		Signature: "SwiftCompile normal arm64 /src/Sources/File03.swift" + batchLib,
		Messages: []slftest.Message{
			{Title: "Compiling File03.swift"},
			swiftDiagnostic(1, "Initialization of variable 'unusedButMutable' was never used", "File03.swift", 14, 8),
		},
	}

	return slftest.WriteLog(t, "build.xcactivitylog", slftest.VersionedTreeLog(t, version, slftest.Section{
		Class:    "IDEActivityLogSection",
		Title:    "Build BatchLib",
		Started:  diagBase,
		Stopped:  diagBase + 10,
		Ints:     failedInts,
		Children: []slftest.Section{batch, file03},
	}))
}

func TestReadReport_AFailedBatchCompilesTasks(t *testing.T) {
	report, err := buildanalyzer.ReadReport(batchErrorLog(t, 13))
	require.NoError(t, err)

	assert.True(t, report.Build.TaskStatusKnown)
	require.Len(t, report.Tasks, 4)
	batch, file07, file08, file03 := report.Tasks[0], report.Tasks[1], report.Tasks[2], report.Tasks[3]

	assert.True(t, batch.Failed)
	assert.Equal(t, "/src/Sources/File07.swift:15:22: error: cannot convert value of type 'String' to specified type 'Int'\n", batch.Output)
	assert.Empty(t, batch.Diagnostics)

	assert.True(t, file07.Failed)
	assert.Equal(t, []buildanalyzer.Diagnostic{{
		Severity: buildanalyzer.DiagnosticError,
		Message:  "Cannot convert value of type 'String' to specified type 'Int'",
		File:     "/src/Sources/File07.swift",
		Line:     15,
		Column:   22,
	}}, file07.Diagnostics)

	assert.False(t, file08.Failed)
	assert.True(t, file08.Cancelled)
	assert.Empty(t, file08.Output, "a cancelled task carries no output")

	assert.False(t, file03.Failed)
	assert.Equal(t, []buildanalyzer.Diagnostic{{
		Severity: buildanalyzer.DiagnosticWarning,
		Message:  "Initialization of variable 'unusedButMutable' was never used",
		File:     "/src/Sources/File03.swift",
		Line:     15,
		Column:   9,
	}}, file03.Diagnostics)
}

// The status of a version no capture verified is unknown; its diagnostics still flow.
func TestReadReport_AnUnverifiedVersionsStatusIsUnknown(t *testing.T) {
	report, err := buildanalyzer.ReadReport(batchErrorLog(t, 11))
	require.NoError(t, err)

	assert.False(t, report.Build.TaskStatusKnown)
	for _, task := range report.Tasks {
		assert.False(t, task.Failed, task.Key)
		assert.False(t, task.Cancelled, task.Key)
		assert.Empty(t, task.Output, task.Key)
	}
	assert.Len(t, report.Tasks[1].Diagnostics, 1)
}

func TestReadReport_ALogReadFlatHasNoStatusNorDiagnostics(t *testing.T) {
	section := slftest.Section{
		Title:     "Compile File07.swift",
		Signature: "SwiftCompile normal arm64 /src/Sources/File07.swift" + batchLib,
		Started:   diagBase + 1,
		Stopped:   diagBase + 2,
		Ints:      failedInts,
		Text:      "error\r",
		Messages:  []slftest.Message{swiftDiagnostic(2, "Cannot convert", "File07.swift", 14, 21)},
		Trailing:  []int64{0, 0},
	}
	path := slftest.WriteLog(t, "flat.xcactivitylog", slftest.BuildLog(t, "Build BatchLib", diagBase, diagBase+10, []slftest.Section{section}))

	report, err := buildanalyzer.ReadReport(path)
	require.NoError(t, err)

	assert.False(t, report.Build.TaskStatusKnown)
	require.Len(t, report.Tasks, 1)
	assert.False(t, report.Tasks[0].Failed)
	assert.Empty(t, report.Tasks[0].Diagnostics)
	assert.Empty(t, report.Tasks[0].Output)
}
