//go:build unit

package activitylog_test

import (
	"encoding/hex"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcactivitylog/slf/slftest"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/activitylog"
)

const treeBase = 812533954.0

// A plan named in another top-level section is not the primary build's, though it lies inside its window.
func TestRead_DescriptionHash_FromPrimarySubtreeOnly(t *testing.T) {
	const (
		mainPlan  = "7d51fd30678a682f67f3d160cb08c0bb"
		otherPlan = "11111111111111111111111111111111"
	)

	gz := slftest.TreeLog(t,
		slftest.Section{
			Class:    "IDEActivityLogSection",
			Title:    "Build App",
			Started:  treeBase,
			Stopped:  treeBase + 10,
			Children: []slftest.Section{slftest.CreateBuildDescription(mainPlan, treeBase+1)},
		},
		slftest.Section{
			Class:    "IDEActivityLogSection",
			Title:    "Prepare packages",
			Started:  treeBase + 2,
			Stopped:  treeBase + 2.0001,
			Children: []slftest.Section{slftest.CreateBuildDescription(otherPlan, treeBase+2)},
		},
	)

	log, err := activitylog.Read(t.Context(), slftest.WriteLog(t, "siblings.xcactivitylog", gz))
	require.NoError(t, err)
	require.NoError(t, log.Fallback)

	assert.Equal(t, "Build App", log.Build.Title)
	assert.Equal(t, mainPlan, log.Build.DescriptionHash)
}

// A nested primary build gets the plan its top-level section names, as the flat walk finds it in its window.
func TestRead_DescriptionHash_NestedPrimary(t *testing.T) {
	const plan = "7d51fd30678a682f67f3d160cb08c0bb"

	log := readTree(t, slftest.TreeLog(t, slftest.Section{
		Class:   "IDEActivityLogSection",
		Title:   "Build App",
		Started: treeBase,
		Stopped: treeBase + 5,
		Children: []slftest.Section{
			slftest.CreateBuildDescription(plan, treeBase+1),
			{Class: "IDEActivityLogMajorGroupSection", Title: "Build target Bar", Signature: "Build target Bar", Started: treeBase, Stopped: treeBase + 6},
		},
	}))

	assert.Equal(t, "Build target Bar", log.Build.Title)
	assert.Equal(t, plan, log.Build.DescriptionHash)
}

func TestRead_BatchParentKeepsItsOwnFields(t *testing.T) {
	batch := slftest.Section{
		Title:            "Compiling A.swift, B.swift",
		Signature:        "SwiftCompile normal arm64 Compiling A.swift, B.swift",
		Started:          treeBase + 1,
		Stopped:          treeBase + 3,
		Text:             "Cache miss\r",
		XCBuildSignature: hex.EncodeToString(append([]byte{0x00}, "batch-key"...)),
		Children: []slftest.Section{
			{Title: "Compile A.swift", Signature: "SwiftCompile normal arm64 /src/A.swift", Started: treeBase + 2, Stopped: treeBase + 2.5, XCBuildSignature: "02aa"},
			{Title: "Compile B.swift", Signature: "SwiftCompile normal arm64 /src/B.swift", Started: treeBase + 2, Stopped: treeBase + 2.4},
		},
		// Written after the subsections, so it is the batch's own.
		Messages: []slftest.Message{{Title: "unused variable", Severity: 1}},
	}

	log := readTree(t, slftest.TreeLog(t, slftest.Section{
		Class:   "IDEActivityLogSection",
		Title:   "Build App",
		Started: treeBase,
		Stopped: treeBase + 10,
		Children: []slftest.Section{
			{Title: "Write file", Signature: "WriteAuxiliaryFile /a", Started: treeBase, Stopped: treeBase + 0.1},
			batch,
			{Title: "Link", Signature: "Ld /App", Started: treeBase + 4, Stopped: treeBase + 5, Text: "ld: done\r"},
		},
	}))

	require.Len(t, log.Commands, 5)
	parents := make([]int, 0, len(log.Commands))
	for _, cmd := range log.Commands {
		parents = append(parents, cmd.Parent)
	}
	assert.Equal(t, []int{activitylog.NoParent, activitylog.NoParent, 1, 1, activitylog.NoParent}, parents)

	parent := log.Commands[1]
	assert.Equal(t, "Cache miss\r", parent.Output)
	assert.Equal(t, "batch-key", parent.LLBuildKey)
	assert.Equal(t, []activitylog.Message{{Severity: 1, Title: "unused variable"}}, parent.Messages)

	for _, child := range log.Commands[2:4] {
		assert.Empty(t, child.Output)
		assert.Empty(t, child.LLBuildKey)
		assert.Empty(t, child.Messages)
	}
	assert.Equal(t, "ld: done\r", log.Commands[4].Output)
}

// A command's Parent is the nearest command containing it, through any non-command section between them.
func TestRead_ParentIsNearestCommand(t *testing.T) {
	log := readTree(t, slftest.TreeLog(t, slftest.Section{
		Class:   "IDEActivityLogSection",
		Title:   "Build App",
		Started: treeBase,
		Stopped: treeBase + 10,
		Children: []slftest.Section{
			{Title: "Outer", Signature: "Outer", Started: treeBase + 1, Stopped: treeBase + 4, Children: []slftest.Section{{
				Class:    "IDEActivityLogSection",
				Title:    "Group",
				Children: []slftest.Section{{Title: "Inner", Signature: "Inner", Started: treeBase + 2, Stopped: treeBase + 3}},
			}}},
			{Class: "IDEActivityLogSection", Title: "Group", Children: []slftest.Section{{Title: "Loose", Signature: "Loose", Started: treeBase + 5, Stopped: treeBase + 6}}},
		},
	}))

	require.Len(t, log.Commands, 3)
	assert.Equal(t, activitylog.NoParent, log.Commands[0].Parent)
	assert.Equal(t, 0, log.Commands[1].Parent)
	assert.Equal(t, activitylog.NoParent, log.Commands[2].Parent)
}

func TestRead_CreateBuildDescriptionKeepsItsOwnFields(t *testing.T) {
	const hash = "aa9ccd877f32332a658e475ae8d30b1c"

	cbd := slftest.CreateBuildDescription(hash, treeBase+0.5)
	cbd.Text = "Build description signature: " + hash + "\r"
	cbd.Children = []slftest.Section{{
		Title:            "Discovering version info for ld",
		Signature:        "ExecuteExternalTool /usr/bin/ld -version_details",
		Started:          treeBase + 1,
		Stopped:          treeBase + 1.2,
		XCBuildSignature: hex.EncodeToString(append([]byte{0x01}, `["/usr/bin/ld","-version_details"]`...)),
	}}

	log := readTree(t, slftest.BuildLog(t, "Build App", treeBase, treeBase+5, []slftest.Section{cbd}))

	require.Len(t, log.Commands, 2)
	assert.Equal(t, cbd.Text, log.Commands[0].Output)
	assert.Equal(t, activitylog.NoParent, log.Commands[0].Parent)
	assert.Equal(t, 0, log.Commands[1].Parent)
	assert.Empty(t, log.Commands[1].Output)
	assert.Equal(t, hash, log.Build.DescriptionHash)
}

func TestRead_LLBuildKey(t *testing.T) {
	tests := []struct {
		name      string
		signature string
		want      string
	}{
		{name: "0x00 and the key", signature: hex.EncodeToString(append([]byte{0x00}, "P0:target-App:Debug:Ld /App"...)), want: "P0:target-App:Debug:Ld /App"},
		{name: "upper-case hex", signature: "004B4559", want: "KEY"},
		{name: "0x01 build description", signature: hex.EncodeToString(append([]byte{0x01}, "aa9ccd877f32332a658e475ae8d30b1c"...))},
		{name: "0x02 dynamic task", signature: hex.EncodeToString(append([]byte{0x02}, "swift-file"...))},
		{name: "0x00 alone", signature: "00"},
		{name: "not hex", signature: "00zz"},
		{name: "none"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			log := readTree(t, slftest.BuildLog(t, "Build App", treeBase, treeBase+1, []slftest.Section{{Title: "Task", Signature: "Task", XCBuildSignature: tc.signature}}))

			require.Len(t, log.Commands, 1)
			assert.Equal(t, tc.want, log.Commands[0].LLBuildKey)
		})
	}
}

func TestRead_FailedAndCancelled(t *testing.T) {
	tests := []struct {
		name          string
		ints          []int64
		wantKnown     bool
		wantFailed    bool
		wantCancelled bool
	}{
		{name: "succeeded", ints: []int64{0, 0, 0, 0}, wantKnown: true},
		{name: "failed", ints: []int64{1, 0, 0, 0}, wantKnown: true, wantFailed: true},
		{name: "cancelled", ints: []int64{1, 1, 0, 0}, wantKnown: true, wantCancelled: true},
		{name: "third and fourth set", ints: []int64{0, 0, 1, 1}, wantKnown: true},
		{name: "three ints are unverified", ints: []int64{1, 1, 0}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			log := readTree(t, slftest.TreeLog(t, slftest.Section{
				Class:    "IDEActivityLogSection",
				Title:    "Build App",
				Started:  treeBase,
				Stopped:  treeBase + 1,
				Ints:     make([]int64, len(tc.ints)),
				Children: []slftest.Section{{Title: "Task", Signature: "Task", Ints: tc.ints}},
			}))

			assert.Equal(t, tc.wantKnown, log.StatusKnown)
			require.Len(t, log.Commands, 1)
			assert.Equal(t, tc.wantFailed, log.Commands[0].Failed)
			assert.Equal(t, tc.wantCancelled, log.Commands[0].Cancelled)
		})
	}
}

// SLF 12 (Xcode 26.2+) writes no trailing int; its status ints mean what SLF 13's do.
func TestRead_SLF12FailedAndCancelled(t *testing.T) {
	noTrailing := []int64{}
	log := readTree(t, slftest.VersionedTreeLog(t, 12, slftest.Section{
		Class:    "IDEActivityLogSection",
		Title:    "Build App",
		Started:  treeBase,
		Stopped:  treeBase + 1,
		Ints:     []int64{1, 0, 0, 0},
		Trailing: noTrailing,
		Children: []slftest.Section{
			{Title: "Succeeded", Signature: "Task A", Ints: []int64{0, 0, 0, 0}, Trailing: noTrailing},
			{Title: "Failed", Signature: "Task B", Ints: []int64{1, 0, 0, 0}, Trailing: noTrailing},
			{Title: "Cancelled", Signature: "Task C", Ints: []int64{1, 1, 0, 0}, Trailing: noTrailing},
			{Title: "Replayed", Signature: "Task D", Ints: []int64{0, 0, 0, 1}, Trailing: noTrailing},
		},
	}))

	assert.True(t, log.StatusKnown)
	require.Len(t, log.Commands, 4)
	type status struct{ failed, cancelled bool }
	got := make([]status, 0, len(log.Commands))
	for _, cmd := range log.Commands {
		got = append(got, status{cmd.Failed, cmd.Cancelled})
	}
	assert.Equal(t, []status{{}, {failed: true}, {cancelled: true}, {}}, got)
}

func TestRead_UnverifiedVersionsStatusUnknown(t *testing.T) {
	for _, version := range []int64{11, 14} {
		log := readTree(t, slftest.VersionedTreeLog(t, version, slftest.Section{
			Class:    "IDEActivityLogSection",
			Title:    "Build App",
			Started:  treeBase,
			Stopped:  treeBase + 1,
			Ints:     []int64{1, 0, 0, 0},
			Children: []slftest.Section{{Title: "Failed?", Signature: "Task A", Ints: []int64{1, 0, 0, 0}}},
		}))

		assert.False(t, log.StatusKnown, version)
		require.Len(t, log.Commands, 1)
		assert.False(t, log.Commands[0].Failed, version)
	}
}

func TestRead_Messages(t *testing.T) {
	log := readTree(t, slftest.BuildLog(t, "Build App", treeBase, treeBase+1, []slftest.Section{{
		Title:     "Compile A",
		Signature: "SwiftCompile A",
		Messages: []slftest.Message{
			{
				Title:       "Cannot convert value",
				Severity:    2,
				Location:    &slftest.Location{URL: "file:///src/A.swift", StartingLine: 14, StartingColumn: 21, EndingLine: 14, EndingColumn: 33, CharacterRangeEnd: -1},
				SubMessages: []slftest.Message{{Title: "a note on the error"}},
			},
			{Title: "No position", Severity: 1, Location: &slftest.Location{URL: "file:///src/B.swift", StartingLine: -1, StartingColumn: -1}},
			{Title: "Out of range", Severity: 1, Location: &slftest.Location{URL: "file:///src/B.swift", StartingLine: math.MaxInt64, StartingColumn: math.MaxInt32}},
			{Title: "Whole file", Severity: 1, Location: &slftest.Location{Class: "DVTDocumentLocation", URL: "file:///src/C.swift"}},
			{Title: "Project", Severity: 2, Location: &slftest.Location{Class: "Xcode3ProjectDocumentLocation", URL: "file:///src/App.xcodeproj/"}},
			{Title: "Nowhere"},
		},
	}}))

	require.Len(t, log.Commands, 1)
	assert.Equal(t, []activitylog.Message{
		{Severity: 2, Title: "Cannot convert value", URL: "file:///src/A.swift", Line: 15, Column: 22},
		{Severity: 1, Title: "No position", URL: "file:///src/B.swift"},
		{Severity: 1, Title: "Out of range", URL: "file:///src/B.swift"},
		{Severity: 1, Title: "Whole file", URL: "file:///src/C.swift"},
		{Severity: 2, Title: "Project", URL: "file:///src/App.xcodeproj/"},
		{Title: "Nowhere"},
	}, log.Commands[0].Messages)
}

// A unit-test section is neither a command nor a build, and its messages stay its own.
func TestRead_UnitTestSection(t *testing.T) {
	log := readTree(t, slftest.TreeLog(t, slftest.Section{
		Class:   "IDEActivityLogSection",
		Title:   "Build App",
		Started: treeBase,
		Stopped: treeBase + 10,
		Children: []slftest.Section{
			{Title: "Compile A", Signature: "SwiftCompile A", Started: treeBase + 1, Stopped: treeBase + 2},
			{
				Class:     "IDEActivityLogUnitTestSection",
				Title:     "Test testAddFails",
				Signature: "testAddFails",
				Started:   treeBase,
				Stopped:   treeBase + 20,
				Messages:  []slftest.Message{{Class: "IDEActivityLogMessage", Title: "XCTAssertEqual failed", Severity: 2}},
				UnitTest:  &slftest.UnitTest{TestsPassed: "0", SuiteName: "CalcTests", TestName: "testAddFails"},
			},
			{Title: "Link", Signature: "Ld /App", Started: treeBase + 3, Stopped: treeBase + 4},
		},
	}))

	assert.Equal(t, "Build App", log.Build.Title)
	require.Len(t, log.Commands, 2)
	assert.Equal(t, "SwiftCompile A", log.Commands[0].Signature)
	assert.Equal(t, "Ld /App", log.Commands[1].Signature)
	assert.Empty(t, log.Commands[0].Messages)
	assert.Empty(t, log.Commands[1].Messages)
}
