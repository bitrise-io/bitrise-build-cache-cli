//go:build unit

package activitylog_test

import (
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcactivitylog/slf"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcactivitylog/slf/slftest"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/activitylog"
)

// readTree reads gz back, checking its section tree decoded and agrees with the flat walk.
func readTree(t *testing.T, gz []byte) activitylog.Log {
	t.Helper()

	activitylog.AssertTreeMatchesFlat(t, gz)

	log, err := activitylog.Read(t.Context(), slftest.WriteLog(t, "synth.xcactivitylog", gz))
	require.NoError(t, err)
	require.NoError(t, log.Fallback)

	return log
}

func TestRead_Synthesized_SingleCommand(t *testing.T) {
	const start = 812533954.0
	const stop = 812533955.5

	body := slftest.BuildLog(t, "Build CasProbe", start, stop+1, []slftest.Section{{
		Title:         "Compile Swift sources",
		Signature:     "SwiftCompile normal arm64 Foo.swift (in target 'CasProbe' from project 'CasProbe')",
		Started:       start,
		Stopped:       stop,
		CommandDetail: "builtin-SwiftDriver -- swiftc -module-name CasProbe Foo.swift",
		UUID:          "AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE",
	}})
	log := readTree(t, body)

	require.Len(t, log.Commands, 1)
	cmd := log.Commands[0]
	assert.Equal(t, "SwiftCompile normal arm64 Foo.swift (in target 'CasProbe' from project 'CasProbe')", cmd.Signature)
	assert.InDelta(t, 1500*time.Millisecond, cmd.Duration, float64(10*time.Millisecond))
	assert.False(t, cmd.StartedAt.IsZero(), "StartedAt should decode from CF absolute time")
	assert.Equal(t, "Build CasProbe", log.Build.Title)
	assert.False(t, log.Build.StartedAt.IsZero())
}

func TestRead_Synthesized_MultipleCommands_PreservesOrder(t *testing.T) {
	const base = 812533954.0

	body := slftest.BuildLog(t, "Build Foo", base, base+10, []slftest.Section{
		{
			Title:         "Compile A",
			Signature:     "SwiftCompile A (in target 'Foo' from project 'Foo')",
			Started:       base + 1,
			Stopped:       base + 2,
			CommandDetail: "swiftc A.swift",
			UUID:          "11111111-1111-1111-1111-111111111111",
		},
		{
			Title:         "Link Foo",
			Signature:     "Ld /Foo.app/Foo normal arm64 (in target 'Foo' from project 'Foo')",
			Started:       base + 3,
			Stopped:       base + 4,
			CommandDetail: "clang -o Foo",
			UUID:          "22222222-2222-2222-2222-222222222222",
		},
	})
	log := readTree(t, body)

	require.Len(t, log.Commands, 2)
	assert.Equal(t, "SwiftCompile A (in target 'Foo' from project 'Foo')", log.Commands[0].Signature)
	assert.Equal(t, "Ld /Foo.app/Foo normal arm64 (in target 'Foo' from project 'Foo')", log.Commands[1].Signature)
}

// A nil header string reads as empty rather than pulling a later string into its place.
func TestRead_Synthesized_NilHeaderStrings(t *testing.T) {
	const (
		base      = 812533954.0
		signature = "SwiftCompile A (in target 'Foo' from project 'Foo')"
	)

	b := &slftest.Builder{}
	b.Magic().Int(13)
	b.ClassName("IDEActivityLogSection") // pool[1]
	b.ClassRef(1).Int(0).Nil().Str("Build Foo").Str("Build Foo signature").Double(base).Double(base + 5).ListHeader(1)
	b.ClassName("IDEActivityLogCommandInvocationSection") // pool[2]
	b.ClassRef(2).Int(2).Nil().Nil().Str(signature).Double(base + 1).Double(base + 2).Nil()
	b.Tail(slftest.Section{
		Text:          "Compiling A.swift\r",
		CommandDetail: "swiftc A.swift",
		UUID:          "11111111-1111-1111-1111-111111111111",
	})
	b.Tail(slftest.Section{})
	log := readTree(t, slftest.Gzip(t, b.Bytes()))

	assert.Equal(t, "Build Foo", log.Build.Title)
	require.Len(t, log.Commands, 1)
	assert.Equal(t, signature, log.Commands[0].Signature)
	assert.InDelta(t, time.Second, log.Commands[0].Duration, float64(time.Millisecond))
}

// A header missing a string is out of shape: the log is read flat and the section skipped.
func TestRead_Synthesized_CommandSectionWithTwoStrings_Skipped(t *testing.T) {
	const base = 812533954.0

	b := &slftest.Builder{}
	b.Magic().Int(13)
	b.ClassName("IDEActivityLogSection") // pool[1]
	b.BuildHeader(1, "Build Foo", base, base+5)
	b.ClassName("IDEActivityLogCommandInvocationSection") // pool[2]
	b.ClassRef(2).Int(2).Str("Compile A").Str("SwiftCompile A (in target 'Foo' from project 'Foo')").Double(base + 1).Double(base + 2)
	path := slftest.WriteLog(t, "two-strings.xcactivitylog", slftest.Gzip(t, b.Bytes()))

	log, err := activitylog.Read(t.Context(), path)
	require.NoError(t, err)

	require.ErrorIs(t, log.Fallback, slf.ErrLayout)
	assert.Equal(t, "Build Foo", log.Build.Title)
	assert.Empty(t, log.Commands)
}

func TestRead_MultipleSections_PicksLongest(t *testing.T) {
	const (
		base      = 812533954.0
		shortPlan = "11111111111111111111111111111111"
		longPlan  = "22222222222222222222222222222222"
	)

	tests := []struct {
		name         string
		sections     []slftest.Build
		wantTitle    string
		wantDuration time.Duration
		wantHash     string
	}{
		{
			name: "microsecond section first",
			sections: []slftest.Build{
				{Title: "Prepare packages", Started: base, Stopped: base + 0.0002, Hash: shortPlan},
				{Title: "Build Nuke", Started: base + 1, Stopped: base + 6, Hash: longPlan},
			},
			wantTitle:    "Build Nuke",
			wantDuration: 5 * time.Second,
			wantHash:     longPlan,
		},
		{
			name: "longest section first",
			sections: []slftest.Build{
				{Title: "Build Nuke", Started: base, Stopped: base + 5, Hash: longPlan},
				{Title: "Prepare packages", Started: base + 6, Stopped: base + 6.0002, Hash: shortPlan},
			},
			wantTitle:    "Build Nuke",
			wantDuration: 5 * time.Second,
			wantHash:     longPlan,
		},
		{
			name: "next section starts as the longest finishes",
			sections: []slftest.Build{
				{Title: "Build Nuke", Started: base, Stopped: base + 5, Hash: longPlan},
				{Title: "Prepare packages", Started: base + 5, Stopped: base + 5.0002, Hash: shortPlan},
			},
			wantTitle:    "Build Nuke",
			wantDuration: 5 * time.Second,
			wantHash:     longPlan,
		},
		{
			name: "later section starts inside the earlier one and outlasts it",
			sections: []slftest.Build{
				{Title: "Prepare packages", Started: base, Stopped: base + 0.000113, Hash: shortPlan},
				{Title: "Build Nuke", Started: base + 0.0001, Stopped: base + 21.9301, Hash: longPlan},
			},
			wantTitle:    "Build Nuke",
			wantDuration: 21930 * time.Millisecond,
			wantHash:     longPlan,
		},
		{
			name: "equal durations keep the first",
			sections: []slftest.Build{
				{Title: "Build A", Started: base, Stopped: base + 2},
				{Title: "Build B", Started: base + 3, Stopped: base + 5},
			},
			wantTitle:    "Build A",
			wantDuration: 2 * time.Second,
		},
		{
			name: "longest section names no plan",
			sections: []slftest.Build{
				{Title: "Prepare packages", Started: base, Stopped: base + 0.0002, Hash: shortPlan},
				{Title: "Build Nuke", Started: base + 1, Stopped: base + 6},
			},
			wantTitle:    "Build Nuke",
			wantDuration: 5 * time.Second,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			log := readTree(t, slftest.MultiBuildLog(t, tc.sections))

			assert.Equal(t, tc.wantTitle, log.Build.Title)
			assert.InDelta(t, tc.wantDuration, log.Build.Duration, float64(time.Millisecond))
			assert.Equal(t, tc.wantHash, log.Build.DescriptionHash)
		})
	}
}

// TestRead_CommandLineBuildLog mirrors an xcodebuild log: the top-level
// section is an IDECommandLineBuildLog and IDEActivityLogSection only appears
// nested, for the sub-millisecond package preparation.
func TestRead_CommandLineBuildLog(t *testing.T) {
	const (
		base  = 817467066.12388
		stop  = 817467125.972554
		hash  = "7d51fd30678a682f67f3d160cb08c0bb"
		title = "Building project Nuke with scheme Nuke and configuration Debug"
	)

	log := readTree(t, slftest.TreeLog(t, slftest.Section{
		Class:     "IDECommandLineBuildLog",
		Title:     title,
		Signature: title,
		Started:   base,
		Stopped:   stop,
		Children: []slftest.Section{
			{
				Title:         "Compute target dependency graph for package preparation",
				Signature:     "ComputePackagePrebuildTargetDependencyGraph",
				Started:       base + 0.004,
				Stopped:       base + 0.009,
				CommandDetail: "ComputePackagePrebuildTargetDependencyGraph",
				UUID:          "11111111-1111-1111-1111-111111111111",
			},
			{Class: "IDEActivityLogSection", Title: "Prepare packages", Signature: "Prepare packages", Started: base + 0.0097, Stopped: base + 0.0100},
			slftest.CreateBuildDescription(hash, base+0.05),
		},
	}))

	assert.Equal(t, title, log.Build.Title)
	assert.InDelta(t, 59848674*time.Microsecond, log.Build.Duration, float64(time.Millisecond))
	assert.Equal(t, time.Date(2026, 11, 27, 10, 12, 5, 972554000, time.UTC), log.Build.FinishedAt.Round(time.Microsecond))
	assert.Equal(t, hash, log.Build.DescriptionHash)
	assert.Len(t, log.Commands, 2)
}

// A package-preparation plan, if a log names one, comes before the main build's, both in the build's subtree.
func TestRead_CommandLineBuildLog_PackagePlanFirst(t *testing.T) {
	const (
		base        = 817467066.12388
		stop        = 817467125.972554
		packagePlan = "11111111111111111111111111111111"
		mainPlan    = "7d51fd30678a682f67f3d160cb08c0bb"
	)

	const title = "Building project Nuke with scheme Nuke and configuration Debug"
	log := readTree(t, slftest.TreeLog(t, slftest.Section{
		Class:     "IDECommandLineBuildLog",
		Title:     title,
		Signature: title,
		Started:   base,
		Stopped:   stop,
		Children: []slftest.Section{
			{
				Class:     "IDEActivityLogSection",
				Title:     "Prepare packages",
				Signature: "Prepare packages",
				Started:   base + 0.0097,
				Stopped:   base + 0.0100,
				Children:  []slftest.Section{slftest.CreateBuildDescription(packagePlan, base+0.0098)},
			},
			slftest.CreateBuildDescription(mainPlan, base+0.05),
		},
	}))

	assert.Equal(t, mainPlan, log.Build.DescriptionHash)
}

// An IDEActivityLogMajorGroupSection is read as a build section, not a command.
func TestRead_MajorGroupSection(t *testing.T) {
	const base = 812533954.0

	b := &slftest.Builder{}
	b.Magic().Int(13)
	b.ClassName("IDEActivityLogSection") // pool[1]
	b.BuildHeader(1, "Build Foo", base, base+5).ListHeader(2)
	b.ClassName("IDEActivityLogCommandInvocationSection") // pool[2]
	b.Section(2, slftest.Section{
		Title:         "Compile A",
		Signature:     "SwiftCompile A (in target 'Foo' from project 'Foo')",
		Started:       base + 1,
		Stopped:       base + 2,
		CommandDetail: "swiftc A.swift",
		UUID:          "11111111-1111-1111-1111-111111111111",
	})
	b.ClassName("IDEActivityLogMajorGroupSection") // pool[3]
	// Outlasts the top-level section, so it is the primary build once read as one.
	b.Section(3, slftest.Section{Title: "Build target Bar", Signature: "Build target Bar", Started: base, Stopped: base + 6})
	b.Tail(slftest.Section{})
	log := readTree(t, slftest.Gzip(t, b.Bytes()))

	require.Len(t, log.Commands, 1)
	assert.Equal(t, "Build target Bar", log.Build.Title)
}

func TestRead_BuildDescriptionHash(t *testing.T) {
	const (
		base = 812533954.0
		hash = "aa9ccd877f32332a658e475ae8d30b1c"
	)

	// Other sections carry the same 0x01+hash xcbuildSignature shape.
	foreign := slftest.Section{
		Title:            "Validate CAS contents",
		Signature:        "ValidateCAS /cas",
		Started:          base,
		Stopped:          base + 1,
		CommandDetail:    "ValidateCAS /cas",
		UUID:             "0E0E0E0E-BBBB-CCCC-DDDD-EEEEEEEEEEEE",
		XCBuildSignature: hex.EncodeToString(append([]byte{0x01}, "dbb304def2c3664d6daf1ce09553476c"...)),
	}

	tests := []struct {
		name     string
		sections []slftest.Section
		want     string
	}{
		{name: "named by CreateBuildDescription", sections: []slftest.Section{foreign, slftest.CreateBuildDescription(hash, base)}, want: hash},
		{name: "no CreateBuildDescription section", sections: []slftest.Section{foreign}},
		{name: "unsigned CreateBuildDescription does not claim the next section's signature", sections: []slftest.Section{func() slftest.Section {
			s := slftest.CreateBuildDescription(hash, base)
			s.XCBuildSignature = ""

			return s
		}(), foreign}},
		{name: "signature not 0x01-prefixed", sections: []slftest.Section{func() slftest.Section {
			s := slftest.CreateBuildDescription(hash, base)
			s.XCBuildSignature = hex.EncodeToString(append([]byte{0x02}, hash...))

			return s
		}()}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			log := readTree(t, slftest.BuildLog(t, "Build App", base, base+2, tc.sections))
			assert.Equal(t, tc.want, log.Build.DescriptionHash)
		})
	}
}

// In real logs CreateBuildDescription has subsections, so its own detail and
// xcbuildSignature follow them and land in the last child's buffer.
func TestRead_BuildDescriptionHash_AfterSubsections(t *testing.T) {
	const (
		base = 812533954.0
		hash = "edd98fcade2eb33aa542593a7cd8b696"
	)

	cbd := slftest.CreateBuildDescription(hash, base+0.5)
	cbd.Stopped = base + 1.5
	cbd.Text = "Build description signature: " + hash + "\rBuild description path: /DD/Build/Intermediates.noindex/XCBuildData/" + hash + ".xcbuilddata\r"
	cbd.Children = []slftest.Section{{
		Title:            "Discovering version info for ld",
		Signature:        "ExecuteExternalTool /usr/bin/ld -version_details",
		Started:          base + 1,
		Stopped:          base + 1.2,
		CommandDetail:    "ExecuteExternalTool /usr/bin/ld -version_details",
		UUID:             "D6C19A30-2DA5-41AD-9525-A3D1DC990406",
		XCBuildSignature: hex.EncodeToString(append([]byte{0x01}, `["/usr/bin/ld", "-version_details"]`...)),
	}}

	log := readTree(t, slftest.BuildLog(t, "Build App", base, base+5, []slftest.Section{cbd}))

	assert.Equal(t, hash, log.Build.DescriptionHash)
	require.Len(t, log.Commands, 2)
	assert.Equal(t, "CreateBuildDescription", log.Commands[0].Signature)
}

func TestRead_MissingFile(t *testing.T) {
	_, err := activitylog.Read(t.Context(), filepath.Join(t.TempDir(), "nope.xcactivitylog"))
	require.Error(t, err)
}

func TestRead_BadMagic(t *testing.T) {
	path := slftest.WriteLog(t, "badmagic.xcactivitylog", slftest.Gzip(t, []byte("NOTSLF-random")))

	_, err := activitylog.Read(t.Context(), path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bad magic")
}

func TestRead_BodyEndsMidToken(t *testing.T) {
	path := slftest.WriteLog(t, "mid-token.xcactivitylog", slftest.Gzip(t, []byte("SLF013#12")))

	_, err := activitylog.Read(t.Context(), path)
	assert.ErrorContains(t, err, "truncated token")
}

func TestRead_TruncatedGzip(t *testing.T) {
	body := slftest.BuildLog(t, "Build Foo", 812533954, 812533955, nil)
	path := slftest.WriteLog(t, "trunc.xcactivitylog", body[:len(body)-8])

	_, err := activitylog.Read(t.Context(), path)
	require.ErrorContains(t, err, "read xcactivitylog body")
}

// writeLogsBuildEntry creates name under dir's Logs/Build with the given mtime;
// a trailing slash makes a directory.
func writeLogsBuildEntry(t *testing.T, dir, name string, mtime time.Time) string {
	t.Helper()

	logsBuild := filepath.Join(dir, "Logs", "Build")
	require.NoError(t, os.MkdirAll(logsBuild, 0o755))

	path := filepath.Join(logsBuild, name)
	if strings.HasSuffix(name, "/") {
		require.NoError(t, os.Mkdir(path, 0o755))
	} else {
		require.NoError(t, os.WriteFile(path, []byte("x"), 0o644))
	}
	require.NoError(t, os.Chtimes(path, mtime, mtime))

	return path
}

func TestMostRecent_PicksNewest(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)

	writeLogsBuildEntry(t, dir, "a-older.xcactivitylog", base)
	newer := writeLogsBuildEntry(t, dir, "b-newer.xcactivitylog", base.Add(time.Minute))
	writeLogsBuildEntry(t, dir, "c-oldest.xcactivitylog", base.Add(-time.Minute))
	writeLogsBuildEntry(t, dir, "LogStoreManifest.plist", base.Add(2*time.Minute))
	writeLogsBuildEntry(t, dir, "dir.xcactivitylog/", base.Add(3*time.Minute))

	path, err := activitylog.MostRecent(dir)
	require.NoError(t, err)
	assert.Equal(t, newer, path)
}

func TestMostRecent_TieKeepsFirstByName(t *testing.T) {
	dir := t.TempDir()
	newest := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)

	// Over 12 logs: below that sort.Slice is an insertion sort and keeps a tie's order.
	var first string
	for i := range 16 {
		mtime := newest.Add(-time.Duration(i+1) * time.Minute)
		if i%4 == 1 {
			mtime = newest
		}

		path := writeLogsBuildEntry(t, dir, fmt.Sprintf("log-%02d.xcactivitylog", i), mtime)
		if i == 1 {
			first = path
		}
	}

	path, err := activitylog.MostRecent(dir)
	require.NoError(t, err)
	assert.Equal(t, first, path)
}

func TestMostRecent_NoMatch(t *testing.T) {
	dir := t.TempDir()
	logsBuild := filepath.Join(dir, "Logs", "Build")
	require.NoError(t, os.MkdirAll(logsBuild, 0o755))

	path, err := activitylog.MostRecent(dir)
	require.NoError(t, err)
	assert.Empty(t, path)
}

func TestMostRecent_MissingDir(t *testing.T) {
	_, err := activitylog.MostRecent(t.TempDir())
	require.Error(t, err)
}

// TestRead_RealSample reads the xcactivitylog package's CasProbe fixture
// (logFormatVersion 13), shared to avoid committing a second real log.
func TestRead_RealSample(t *testing.T) {
	path := filepath.Join("..", "..", "..", "xcactivitylog", "testdata", "sample.xcactivitylog")
	require.FileExists(t, path)

	log, err := activitylog.Read(t.Context(), path)
	require.NoError(t, err)
	require.NoError(t, log.Fallback)
	assert.True(t, log.StatusKnown)

	assert.Equal(t, "Build CasProbe", log.Build.Title)
	assert.False(t, log.Build.StartedAt.IsZero(), "top-level StartedAt decodes from CF absolute time")
	assert.Positive(t, log.Build.Duration, "top-level build duration is positive")

	assert.Equal(t, "edd98fcade2eb33aa542593a7cd8b696", log.Build.DescriptionHash)
	require.Len(t, log.Commands, 340)
	assert.Equal(t, "SwiftDriver CasProbe normal arm64 com.apple.xcode.tools.swift.compiler (in target 'CasProbe' from project 'CasProbe')", log.Commands[314].Signature)

	parents := map[int]bool{}
	keyed := 0
	for _, cmd := range log.Commands {
		assert.NotEmpty(t, cmd.Signature, "every command carries a signature")
		assert.False(t, cmd.Failed, cmd.Signature)
		assert.False(t, cmd.Cancelled, cmd.Signature)
		if cmd.Parent != activitylog.NoParent {
			parents[cmd.Parent] = true
		}
		if cmd.LLBuildKey != "" {
			keyed++
		}
	}
	assert.Len(t, parents, 3)
	assert.Positive(t, keyed)

	cbd := slices.IndexFunc(log.Commands, func(c activitylog.Command) bool { return c.Signature == "CreateBuildDescription" })
	require.GreaterOrEqual(t, cbd, 0)
	assert.True(t, parents[cbd], "CreateBuildDescription has subsections")
	assert.True(t, strings.HasPrefix(log.Commands[cbd].Output, "Build description signature: edd98fcade2eb33aa542593a7cd8b696"))
}
