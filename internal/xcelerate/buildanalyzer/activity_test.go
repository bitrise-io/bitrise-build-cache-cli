//go:build unit

package buildanalyzer_test

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
)

// slfBuilder synthesizes an SLF payload token-by-token so the test suite has
// a fixture that doesn't depend on a real Xcode run.
type slfBuilder struct {
	buf bytes.Buffer
}

func (b *slfBuilder) magic() *slfBuilder {
	b.buf.WriteString("SLF0")

	return b
}

func (b *slfBuilder) intTok(n int64) *slfBuilder {
	fmt.Fprintf(&b.buf, "%d#", n)

	return b
}

func (b *slfBuilder) strTok(s string) *slfBuilder {
	fmt.Fprintf(&b.buf, "%d\"%s", len(s), s)

	return b
}

func (b *slfBuilder) nilTok() *slfBuilder {
	b.buf.WriteByte('-')

	return b
}

func (b *slfBuilder) classNameTok(s string) *slfBuilder {
	fmt.Fprintf(&b.buf, "%d%%%s", len(s), s)

	return b
}

func (b *slfBuilder) classRefTok(idx int64) *slfBuilder {
	fmt.Fprintf(&b.buf, "%d@", idx)

	return b
}

func (b *slfBuilder) listHeader(n int64) *slfBuilder {
	fmt.Fprintf(&b.buf, "%d(", n)

	return b
}

func (b *slfBuilder) doubleTok(f float64) *slfBuilder {
	raw := make([]byte, 8)
	binary.LittleEndian.PutUint64(raw, math.Float64bits(f))
	b.buf.WriteString(hex.EncodeToString(raw))
	b.buf.WriteByte('^')

	return b
}

func (b *slfBuilder) bytes() []byte { return b.buf.Bytes() }

// buildSynthLog writes a gzipped SLF payload of one top-level section with
// tasks as its subsections; times are CF absolute-time seconds.
func buildSynthLog(t *testing.T, buildTitle string, buildStart, buildStop float64, tasks []synthTask) []byte {
	t.Helper()

	b := &slfBuilder{}
	b.magic().intTok(13)                    // logFormatVersion
	b.classNameTok("IDEActivityLogSection") // pool[1]
	b.section(1, buildTitle, buildStart, buildStop).listHeader(int64(len(tasks)))
	b.classNameTok("IDEActivityLogCommandInvocationSection") // pool[2]

	for _, task := range tasks {
		b.task(2, task)
	}
	b.sectionTail(synthTask{})

	return gzipBody(t, b.bytes())
}

// section writes the fields ahead of a section's subsections.
func (b *slfBuilder) section(classRef int64, title string, started, stopped float64) *slfBuilder {
	b.classRefTok(classRef)
	b.intTok(0)
	b.strTok("Xcode.IDEActivityLogDomainType.BuildLog")
	b.strTok(title)
	b.strTok(title) // signature mirrors title for the enclosing section
	b.doubleTok(started)
	b.doubleTok(stopped)

	return b
}

func (b *slfBuilder) task(classRef int64, task synthTask) *slfBuilder {
	b.classRefTok(classRef)
	b.intTok(2)
	b.strTok("com.apple.dt.IDE.BuildLogSection")
	b.strTok(task.title)
	b.strTok(task.signature)
	b.doubleTok(task.started)
	b.doubleTok(task.stopped)
	if len(task.children) > 0 {
		b.listHeader(int64(len(task.children)))
		for _, child := range task.children {
			b.task(classRef, child)
		}
	} else {
		b.nilTok()
	}

	return b.sectionTail(task)
}

// sectionTail writes the fields a section carries after its subsections.
func (b *slfBuilder) sectionTail(task synthTask) *slfBuilder {
	b.optStrTok(task.text)
	b.nilTok()
	b.intTok(0)
	b.intTok(0)
	b.intTok(0)
	b.intTok(0)
	b.nilTok()
	b.nilTok()
	b.optStrTok(task.commandDetail)
	b.optStrTok(task.uuid)
	b.nilTok()
	b.optStrTok(task.xcbuildSignature)
	b.listHeader(0)
	b.intTok(0)

	return b
}

func (b *slfBuilder) optStrTok(s string) *slfBuilder {
	if s == "" {
		return b.nilTok()
	}

	return b.strTok(s)
}

func gzipBody(t *testing.T, body []byte) []byte {
	t.Helper()

	var gz bytes.Buffer
	gw := gzip.NewWriter(&gz)
	_, err := gw.Write(body)
	require.NoError(t, err)
	require.NoError(t, gw.Close())

	return gz.Bytes()
}

type synthTask struct {
	title         string
	signature     string
	started       float64
	stopped       float64
	commandDetail string
	uuid          string
	text          string
	// xcbuildSignature is the raw hex-encoded field; empty writes nil.
	xcbuildSignature string
	// children are written as subsections, ahead of the section's remaining fields.
	children []synthTask
}

// createBuildDescriptionTask is the section that names hash as the build's build description.
func createBuildDescriptionTask(hash string, at float64) synthTask {
	return synthTask{
		title:            "Create build description",
		signature:        "CreateBuildDescription",
		started:          at,
		stopped:          at,
		commandDetail:    "CreateBuildDescription",
		uuid:             "0D0D0D0D-BBBB-CCCC-DDDD-EEEEEEEEEEEE",
		xcbuildSignature: hex.EncodeToString(append([]byte{0x01}, hash...)),
	}
}

func writeSynthLog(t *testing.T, name string, body []byte) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, body, 0o644))

	return path
}

func TestReadReport_Synthesized_SingleOKTask(t *testing.T) {
	const start = 812533954.0
	const stop = 812533955.5

	body := buildSynthLog(t, "Build CasProbe", start, stop+1, []synthTask{{
		title:         "Compile Swift sources",
		signature:     "SwiftCompile normal arm64 Foo.swift (in target 'CasProbe' from project 'CasProbe')",
		started:       start,
		stopped:       stop,
		commandDetail: "builtin-SwiftDriver -- swiftc -module-name CasProbe Foo.swift",
		uuid:          "AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE",
	}})
	path := writeSynthLog(t, "synth.xcactivitylog", body)

	report, err := buildanalyzer.ReadReport(path)
	require.NoError(t, err)

	require.Len(t, report.Tasks, 1)
	task := report.Tasks[0]
	assert.Equal(t, "SwiftCompile normal arm64 Foo.swift (in target 'CasProbe' from project 'CasProbe')", task.Key)
	assert.Equal(t, "CasProbe", task.Target)
	assert.Equal(t, "SwiftCompile", task.Tool)
	assert.InDelta(t, 1500*time.Millisecond, task.Duration, float64(10*time.Millisecond))
	assert.False(t, task.StartedAt.IsZero(), "StartedAt should decode from CF absolute time")
	assert.Equal(t, "Build CasProbe", report.Build.Title)
	assert.False(t, report.Build.StartedAt.IsZero())
}

func TestReadReport_Synthesized_MultipleTasks_PreservesOrder(t *testing.T) {
	const base = 812533954.0

	body := buildSynthLog(t, "Build Foo", base, base+10, []synthTask{
		{
			title:         "Compile A",
			signature:     "SwiftCompile A (in target 'Foo' from project 'Foo')",
			started:       base + 1,
			stopped:       base + 2,
			commandDetail: "swiftc A.swift",
			uuid:          "11111111-1111-1111-1111-111111111111",
		},
		{
			title:         "Link Foo",
			signature:     "Ld /Foo.app/Foo normal arm64 (in target 'Foo' from project 'Foo')",
			started:       base + 3,
			stopped:       base + 4,
			commandDetail: "clang -o Foo",
			uuid:          "22222222-2222-2222-2222-222222222222",
		},
	})
	path := writeSynthLog(t, "multi.xcactivitylog", body)

	report, err := buildanalyzer.ReadReport(path)
	require.NoError(t, err)

	require.Len(t, report.Tasks, 2)
	assert.Equal(t, "SwiftCompile", report.Tasks[0].Tool)
	assert.Equal(t, "Ld", report.Tasks[1].Tool)
	assert.Equal(t, "Foo", report.Tasks[0].Target)
	assert.Equal(t, "Foo", report.Tasks[1].Target)
}

func TestReadReport_Synthesized_Errors(t *testing.T) {
	const base = 812533954.0

	body := buildSynthLog(t, "Build Foo", base, base+5, []synthTask{{
		title:         "Compile Bad",
		signature:     "SwiftCompile Bad.swift (in target 'Foo' from project 'Foo')",
		started:       base + 1,
		stopped:       base + 2,
		commandDetail: "swiftc -module-name Foo -Onone -enable-testing -target arm64-apple-macos14.0 -sdk /Applications/Xcode.app/Contents/Developer/Platforms/MacOSX.platform/Developer/SDKs/MacOSX.sdk -I /DD/Build/Products/Debug Bad.swift",
		text:          "Bad.swift:12:5: error: cannot find 'nope' in scope\rBad.swift:13:1: warning: unused\nerror: compilation failed\nBad.swift:12:5: error: cannot find 'nope' in scope\n",
		uuid:          "AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE",
	}})
	path := writeSynthLog(t, "fail.xcactivitylog", body)

	report, err := buildanalyzer.ReadReport(path)
	require.NoError(t, err)

	require.Len(t, report.Tasks, 1)
	assert.Equal(t, []string{
		"Bad.swift:12:5: error: cannot find 'nope' in scope",
		"error: compilation failed",
	}, report.Tasks[0].Errors, "the output's `error:` lines, deduped, even when the command line is longer")
}

func TestReadReport_Synthesized_Errors_TrailingTextLandsInLastOpenedSection(t *testing.T) {
	const base = 812533954.0

	link := synthTask{
		title:         "Link Foo",
		signature:     "Ld /Foo.app/Foo normal (in target 'Foo' from project 'Foo')",
		started:       base + 1,
		stopped:       base + 3,
		commandDetail: "clang -o Foo",
		text:          "clang: error: linker command failed with exit code 1\n",
		uuid:          "11111111-1111-1111-1111-111111111111",
		children: []synthTask{{
			title:         "Write file list",
			signature:     "WriteAuxiliaryFile /Foo.LinkFileList (in target 'Foo' from project 'Foo')",
			started:       base + 1,
			stopped:       base + 2,
			commandDetail: "WriteAuxiliaryFile /Foo.LinkFileList",
			text:          "error: cannot write /Foo.LinkFileList\n",
			uuid:          "22222222-2222-2222-2222-222222222222",
		}},
	}

	b := &slfBuilder{}
	b.magic().intTok(13)
	b.classNameTok("IDEActivityLogSection") // pool[1]
	b.section(1, "Build Foo", base, base+5).listHeader(1)
	b.classNameTok("IDEActivityLogCommandInvocationSection") // pool[2]
	b.task(2, link).sectionTail(synthTask{text: "error: build failed\r"})
	path := writeSynthLog(t, "nested-fail.xcactivitylog", gzipBody(t, b.bytes()))

	report, err := buildanalyzer.ReadReport(path)
	require.NoError(t, err)

	require.Len(t, report.Tasks, 2)
	assert.Empty(t, report.Tasks[0].Errors)
	assert.Equal(t, []string{
		"error: cannot write /Foo.LinkFileList",
		"clang: error: linker command failed with exit code 1",
		"error: build failed",
	}, report.Tasks[1].Errors)
}

// A nil header string reads as empty rather than pulling a later string into its place.
func TestReadReport_Synthesized_NilHeaderStrings(t *testing.T) {
	const (
		base      = 812533954.0
		signature = "SwiftCompile A (in target 'Foo' from project 'Foo')"
	)

	b := &slfBuilder{}
	b.magic().intTok(13)
	b.classNameTok("IDEActivityLogSection") // pool[1]
	b.classRefTok(1).intTok(0).nilTok().strTok("Build Foo").strTok("Build Foo signature").doubleTok(base).doubleTok(base + 5).listHeader(1)
	b.classNameTok("IDEActivityLogCommandInvocationSection") // pool[2]
	b.classRefTok(2).intTok(2).nilTok().nilTok().strTok(signature).doubleTok(base + 1).doubleTok(base + 2).nilTok()
	b.sectionTail(synthTask{
		text:          "Compiling A.swift\r",
		commandDetail: "swiftc A.swift",
		uuid:          "11111111-1111-1111-1111-111111111111",
	})
	path := writeSynthLog(t, "nil-header.xcactivitylog", gzipBody(t, b.bytes()))

	report, err := buildanalyzer.ReadReport(path)
	require.NoError(t, err)

	assert.Equal(t, "Build Foo", report.Build.Title)
	require.Len(t, report.Tasks, 1)
	assert.Equal(t, signature, report.Tasks[0].Key)
	assert.Equal(t, "Foo", report.Tasks[0].Target)
	assert.InDelta(t, time.Second, report.Tasks[0].Duration, float64(time.Millisecond))
}

// A header missing a string is out of shape, so the section is skipped.
func TestReadReport_Synthesized_CommandSectionWithTwoStrings_Skipped(t *testing.T) {
	const base = 812533954.0

	b := &slfBuilder{}
	b.magic().intTok(13)
	b.classNameTok("IDEActivityLogSection") // pool[1]
	b.section(1, "Build Foo", base, base+5)
	b.classNameTok("IDEActivityLogCommandInvocationSection") // pool[2]
	b.classRefTok(2).intTok(2).strTok("Compile A").strTok("SwiftCompile A (in target 'Foo' from project 'Foo')").doubleTok(base + 1).doubleTok(base + 2)
	path := writeSynthLog(t, "two-strings.xcactivitylog", gzipBody(t, b.bytes()))

	report, err := buildanalyzer.ReadReport(path)
	require.NoError(t, err)

	assert.Equal(t, "Build Foo", report.Build.Title)
	assert.Empty(t, report.Tasks)
}

// buildSynthLogMultiSection writes a gzipped SLF payload of consecutive
// IDEActivityLogSections, each naming its own build description when hash is set.
func buildSynthLogMultiSection(t *testing.T, builds []synthBuild) []byte {
	t.Helper()

	b := &slfBuilder{}
	b.magic()
	b.intTok(13)
	b.classNameTok("IDEActivityLogSection")                  // pool[1]
	b.classNameTok("IDEActivityLogCommandInvocationSection") // pool[2]

	for _, build := range builds {
		b.section(1, build.title, build.started, build.stopped)
		if build.hash != "" {
			b.task(2, createBuildDescriptionTask(build.hash, build.started))
		}
	}

	return gzipBody(t, b.bytes())
}

type synthBuild struct {
	title   string
	started float64
	stopped float64
	hash    string
}

func TestReadReport_MultipleSections_PicksLongest(t *testing.T) {
	const (
		base      = 812533954.0
		shortPlan = "11111111111111111111111111111111"
		longPlan  = "22222222222222222222222222222222"
	)

	tests := []struct {
		name         string
		sections     []synthBuild
		wantTitle    string
		wantDuration time.Duration
		wantHash     string
	}{
		{
			name: "microsecond section first",
			sections: []synthBuild{
				{title: "Prepare packages", started: base, stopped: base + 0.0002, hash: shortPlan},
				{title: "Build Nuke", started: base + 1, stopped: base + 6, hash: longPlan},
			},
			wantTitle:    "Build Nuke",
			wantDuration: 5 * time.Second,
			wantHash:     longPlan,
		},
		{
			name: "longest section first",
			sections: []synthBuild{
				{title: "Build Nuke", started: base, stopped: base + 5, hash: longPlan},
				{title: "Prepare packages", started: base + 6, stopped: base + 6.0002, hash: shortPlan},
			},
			wantTitle:    "Build Nuke",
			wantDuration: 5 * time.Second,
			wantHash:     longPlan,
		},
		{
			name: "later section starts inside the earlier one and outlasts it",
			sections: []synthBuild{
				{title: "Prepare packages", started: base, stopped: base + 0.000113, hash: shortPlan},
				{title: "Build Nuke", started: base + 0.0001, stopped: base + 21.9301, hash: longPlan},
			},
			wantTitle:    "Build Nuke",
			wantDuration: 21930 * time.Millisecond,
			wantHash:     longPlan,
		},
		{
			name: "equal durations keep the first",
			sections: []synthBuild{
				{title: "Build A", started: base, stopped: base + 2},
				{title: "Build B", started: base + 3, stopped: base + 5},
			},
			wantTitle:    "Build A",
			wantDuration: 2 * time.Second,
		},
		{
			name: "longest section names no plan",
			sections: []synthBuild{
				{title: "Prepare packages", started: base, stopped: base + 0.0002, hash: shortPlan},
				{title: "Build Nuke", started: base + 1, stopped: base + 6},
			},
			wantTitle:    "Build Nuke",
			wantDuration: 5 * time.Second,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := writeSynthLog(t, "multi.xcactivitylog", buildSynthLogMultiSection(t, tc.sections))

			report, err := buildanalyzer.ReadReport(path)
			require.NoError(t, err)

			assert.Equal(t, tc.wantTitle, report.Build.Title)
			assert.InDelta(t, tc.wantDuration, report.Build.Duration, float64(time.Millisecond))
			assert.Equal(t, tc.wantHash, report.Build.BuildDescriptionHash)
		})
	}
}

// TestReadReport_CommandLineBuildLog mirrors an xcodebuild log: the top-level
// section is an IDECommandLineBuildLog and IDEActivityLogSection only appears
// nested, for the sub-millisecond package preparation.
func TestReadReport_CommandLineBuildLog(t *testing.T) {
	const (
		base  = 817467066.12388
		stop  = 817467125.972554
		hash  = "7d51fd30678a682f67f3d160cb08c0bb"
		title = "Building project Nuke with scheme Nuke and configuration Debug"
	)

	b := &slfBuilder{}
	b.magic()
	b.intTok(13)
	b.classNameTok("IDECommandLineBuildLog") // pool[1]
	b.section(1, title, base, stop)
	b.classNameTok("IDEActivityLogCommandInvocationSection") // pool[2]
	b.task(2, synthTask{
		title:         "Compute target dependency graph for package preparation",
		signature:     "ComputePackagePrebuildTargetDependencyGraph",
		started:       base + 0.004,
		stopped:       base + 0.009,
		commandDetail: "ComputePackagePrebuildTargetDependencyGraph",
		uuid:          "11111111-1111-1111-1111-111111111111",
	})
	b.classNameTok("IDEActivityLogSection") // pool[3]
	b.section(3, "Prepare packages", base+0.0097, base+0.0100)
	b.task(2, createBuildDescriptionTask(hash, base+0.05))

	path := writeSynthLog(t, "cli.xcactivitylog", gzipBody(t, b.bytes()))

	report, err := buildanalyzer.ReadReport(path)
	require.NoError(t, err)

	assert.Equal(t, title, report.Build.Title)
	assert.InDelta(t, 59848674*time.Microsecond, report.Build.Duration, float64(time.Millisecond))
	assert.Equal(t, time.Date(2026, 11, 27, 10, 12, 5, 972554000, time.UTC), report.Build.FinishedAt.Round(time.Microsecond))
	assert.Equal(t, hash, report.Build.BuildDescriptionHash)
	assert.Len(t, report.Tasks, 2)
}

// An IDEActivityLogMajorGroupSection opens its own buffer, so its text stays out of the task before it.
func TestReadReport_MajorGroupSection(t *testing.T) {
	const base = 812533954.0

	b := &slfBuilder{}
	b.magic().intTok(13)
	b.classNameTok("IDEActivityLogSection") // pool[1]
	b.section(1, "Build Foo", base, base+5).listHeader(2)
	b.classNameTok("IDEActivityLogCommandInvocationSection") // pool[2]
	b.task(2, synthTask{
		title:         "Compile A",
		signature:     "SwiftCompile A (in target 'Foo' from project 'Foo')",
		started:       base + 1,
		stopped:       base + 2,
		commandDetail: "swiftc A.swift",
		uuid:          "11111111-1111-1111-1111-111111111111",
	})
	b.classNameTok("IDEActivityLogMajorGroupSection") // pool[3]
	// Spans the whole build, so the top-level section only wins as the first opened.
	b.task(3, synthTask{title: "Build target Bar", signature: "Build target Bar", started: base, stopped: base + 5, text: "error: target Bar failed\r"})
	b.sectionTail(synthTask{})
	path := writeSynthLog(t, "major-group.xcactivitylog", gzipBody(t, b.bytes()))

	report, err := buildanalyzer.ReadReport(path)
	require.NoError(t, err)

	require.Len(t, report.Tasks, 1)
	assert.Empty(t, report.Tasks[0].Errors)
	assert.Equal(t, "Build Foo", report.Build.Title)
}

func TestReadReport_BuildDescriptionHash(t *testing.T) {
	const (
		base = 812533954.0
		hash = "aa9ccd877f32332a658e475ae8d30b1c"
	)

	// Other tasks carry the same 0x01+hash xcbuildSignature shape.
	foreign := synthTask{
		title:            "Validate CAS contents",
		signature:        "ValidateCAS /cas",
		started:          base,
		stopped:          base + 1,
		commandDetail:    "ValidateCAS /cas",
		uuid:             "0E0E0E0E-BBBB-CCCC-DDDD-EEEEEEEEEEEE",
		xcbuildSignature: hex.EncodeToString(append([]byte{0x01}, "dbb304def2c3664d6daf1ce09553476c"...)),
	}

	tests := []struct {
		name  string
		tasks []synthTask
		want  string
	}{
		{name: "named by CreateBuildDescription", tasks: []synthTask{foreign, createBuildDescriptionTask(hash, base)}, want: hash},
		{name: "no CreateBuildDescription section", tasks: []synthTask{foreign}},
		{name: "unsigned CreateBuildDescription does not claim the next section's signature", tasks: []synthTask{func() synthTask {
			task := createBuildDescriptionTask(hash, base)
			task.xcbuildSignature = ""

			return task
		}(), foreign}},
		{name: "signature not 0x01-prefixed", tasks: []synthTask{func() synthTask {
			task := createBuildDescriptionTask(hash, base)
			task.xcbuildSignature = hex.EncodeToString(append([]byte{0x02}, hash...))

			return task
		}()}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := writeSynthLog(t, "build.xcactivitylog", buildSynthLog(t, "Build App", base, base+2, tc.tasks))

			report, err := buildanalyzer.ReadReport(path)
			require.NoError(t, err)
			assert.Equal(t, tc.want, report.Build.BuildDescriptionHash)
		})
	}
}

// In real logs CreateBuildDescription has subsections, so its own detail and
// xcbuildSignature follow them and land in the last child's buffer.
func TestReadReport_BuildDescriptionHash_AfterSubsections(t *testing.T) {
	const (
		base = 812533954.0
		hash = "edd98fcade2eb33aa542593a7cd8b696"
	)

	cbd := createBuildDescriptionTask(hash, base+0.5)
	cbd.stopped = base + 1.5
	cbd.text = "Build description signature: " + hash + "\rBuild description path: /DD/Build/Intermediates.noindex/XCBuildData/" + hash + ".xcbuilddata\r"
	cbd.children = []synthTask{{
		title:            "Discovering version info for ld",
		signature:        "ExecuteExternalTool /usr/bin/ld -version_details",
		started:          base + 1,
		stopped:          base + 1.2,
		commandDetail:    "ExecuteExternalTool /usr/bin/ld -version_details",
		uuid:             "D6C19A30-2DA5-41AD-9525-A3D1DC990406",
		xcbuildSignature: hex.EncodeToString(append([]byte{0x01}, `["/usr/bin/ld", "-version_details"]`...)),
	}}

	path := writeSynthLog(t, "nested.xcactivitylog", buildSynthLog(t, "Build App", base, base+5, []synthTask{cbd}))

	report, err := buildanalyzer.ReadReport(path)
	require.NoError(t, err)

	assert.Equal(t, hash, report.Build.BuildDescriptionHash)
	require.Len(t, report.Tasks, 2)
	assert.Equal(t, "CreateBuildDescription", report.Tasks[0].Key)
}

func TestReadReport_MissingFile(t *testing.T) {
	_, err := buildanalyzer.ReadReport(filepath.Join(t.TempDir(), "nope.xcactivitylog"))
	require.Error(t, err)
}

func TestReadReport_BadMagic(t *testing.T) {
	var gz bytes.Buffer
	gw := gzip.NewWriter(&gz)
	_, err := gw.Write([]byte("NOTSLF-random"))
	require.NoError(t, err)
	require.NoError(t, gw.Close())

	path := writeSynthLog(t, "badmagic.xcactivitylog", gz.Bytes())

	_, err = buildanalyzer.ReadReport(path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bad magic")
}

func TestReadReport_TruncatedGzip(t *testing.T) {
	body := buildSynthLog(t, "Build Foo", 812533954, 812533955, nil)
	path := writeSynthLog(t, "trunc.xcactivitylog", body[:len(body)-8])

	_, err := buildanalyzer.ReadReport(path)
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

func TestMostRecentActivityLog_PicksNewest(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)

	writeLogsBuildEntry(t, dir, "a-older.xcactivitylog", base)
	newer := writeLogsBuildEntry(t, dir, "b-newer.xcactivitylog", base.Add(time.Minute))
	writeLogsBuildEntry(t, dir, "c-oldest.xcactivitylog", base.Add(-time.Minute))
	writeLogsBuildEntry(t, dir, "LogStoreManifest.plist", base.Add(2*time.Minute))
	writeLogsBuildEntry(t, dir, "dir.xcactivitylog/", base.Add(3*time.Minute))

	path, err := buildanalyzer.MostRecentActivityLog(dir)
	require.NoError(t, err)
	assert.Equal(t, newer, path)
}

func TestMostRecentActivityLog_TieKeepsFirstByName(t *testing.T) {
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

	path, err := buildanalyzer.MostRecentActivityLog(dir)
	require.NoError(t, err)
	assert.Equal(t, first, path)
}

func TestMostRecentActivityLog_NoMatch(t *testing.T) {
	dir := t.TempDir()
	logsBuild := filepath.Join(dir, "Logs", "Build")
	require.NoError(t, os.MkdirAll(logsBuild, 0o755))

	path, err := buildanalyzer.MostRecentActivityLog(dir)
	require.NoError(t, err)
	assert.Empty(t, path)
}

func TestMostRecentActivityLog_MissingDir(t *testing.T) {
	_, err := buildanalyzer.MostRecentActivityLog(t.TempDir())
	require.Error(t, err)
}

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
	manifest := buildanalyzer.Manifest{
		Commands: map[string]buildanalyzer.ManifestCommand{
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
	manifest := buildanalyzer.Manifest{
		Commands: map[string]buildanalyzer.ManifestCommand{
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
	manifest := buildanalyzer.Manifest{
		Commands: map[string]buildanalyzer.ManifestCommand{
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
	manifest := buildanalyzer.Manifest{
		Commands: map[string]buildanalyzer.ManifestCommand{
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
	manifest := buildanalyzer.Manifest{Commands: map[string]buildanalyzer.ManifestCommand{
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
	manifest := buildanalyzer.Manifest{
		Commands: map[string]buildanalyzer.ManifestCommand{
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
	manifest := buildanalyzer.Manifest{
		Commands: map[string]buildanalyzer.ManifestCommand{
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
	manifest := buildanalyzer.Manifest{Commands: map[string]buildanalyzer.ManifestCommand{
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
	manifest := buildanalyzer.Manifest{Commands: map[string]buildanalyzer.ManifestCommand{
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
	manifest := buildanalyzer.Manifest{Commands: map[string]buildanalyzer.ManifestCommand{}}
	driver := func(requirements bool, target, arch string) string {
		desc, tool, priority := "SwiftDriver Compilation ", "swift-driver-compilation", 0
		if requirements {
			desc, tool, priority = desc+"Requirements ", "swift-driver-compilation-requirement", 2
		}
		desc += target + " normal " + arch + " com.apple.xcode.tools.swift.compiler"
		key := targetKey(priority, target, desc)
		manifest.Commands[key] = buildanalyzer.ManifestCommand{Tool: tool, Description: desc}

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
	manifest := buildanalyzer.Manifest{Commands: map[string]buildanalyzer.ManifestCommand{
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

func TestJoinManifest_AttachesSwiftSubEventsToTheirArchsDriver(t *testing.T) {
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{
			{Key: logKey(`SwiftCompile normal arm64 /tmp/App.swift`, "App"), Ran: true},
			{Key: logKey(`SwiftCompile normal x86_64 /tmp/App.swift`, "App"), Ran: true},
		},
	}
	manifest := buildanalyzer.Manifest{Commands: map[string]buildanalyzer.ManifestCommand{}}
	for _, arch := range []string{"arm64", "x86_64"} {
		desc := "SwiftDriver Compilation App normal " + arch + " com.apple.xcode.tools.swift.compiler"
		manifest.Commands[targetKey(0, "App", desc)] = buildanalyzer.ManifestCommand{Tool: "swift-driver-compilation", Description: desc}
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
	manifest := buildanalyzer.Manifest{Commands: map[string]buildanalyzer.ManifestCommand{
		targetKey(0, "App", desc): {Tool: "swift-driver-compilation", Description: desc},
	}}

	buildanalyzer.JoinManifest(&report, manifest)

	assert.False(t, report.Tasks[0].Planned)
	assert.Empty(t, report.Tasks[0].ManifestKey)
	require.Len(t, report.Tasks, 2, "the arm64 driver stays planned-only")
	assert.Equal(t, targetKey(0, "App", desc), report.Tasks[1].ManifestKey)
}

func TestJoinManifest_AttachesSwiftSubEventsOfASpacedTargetName(t *testing.T) {
	const (
		target = "Notification Service Extension"
		desc   = "SwiftDriver Compilation " + target + " normal arm64 com.apple.xcode.tools.swift.compiler"
	)
	key := "P0:target-" + target + "-" + nukeGUID + "-:Debug:" + desc
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{{Key: logKey(`SwiftCompile normal arm64 /src/NotificationService.swift`, target), Ran: true}},
	}
	manifest := buildanalyzer.Manifest{Commands: map[string]buildanalyzer.ManifestCommand{
		key: {Tool: "swift-driver-compilation", Description: desc},
	}}

	buildanalyzer.JoinManifest(&report, manifest)

	require.Len(t, report.Tasks, 1, "the driver is represented by its sub-event, so no planned-only row")
	assert.True(t, report.Tasks[0].Planned)
	assert.Equal(t, key, report.Tasks[0].ManifestKey)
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
		manifest := buildanalyzer.Manifest{Commands: map[string]buildanalyzer.ManifestCommand{
			targetKey(0, target, extract): {Tool: "shell", Description: extract, Args: []string{"appintentsmetadataprocessor"}},
			targetKey(0, "Lowe", extract): {Tool: "shell", Description: extract, Args: []string{"appintentsmetadataprocessor"}},
			targetKey(0, target, driver):  {Tool: "swift-driver-compilation", Description: driver},
		}}

		buildanalyzer.JoinManifest(&report, manifest)

		assert.Equal(t, targetKey(0, target, extract), report.Tasks[0].ManifestKey, report.Tasks[0].Key)
		assert.Equal(t, targetKey(0, target, driver), report.Tasks[1].ManifestKey, report.Tasks[1].Key)
	}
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

	tasks := make([]synthTask, 0, len(signatures))
	for signature := range signatures {
		tasks = append(tasks, synthTask{title: signature, signature: signature, started: base, stopped: base + 1, uuid: "AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE"})
	}
	path := writeSynthLog(t, "targets.xcactivitylog", buildSynthLog(t, "Build Store", base, base+2, tasks))

	report, err := buildanalyzer.ReadReport(path)
	require.NoError(t, err)

	require.Len(t, report.Tasks, len(signatures))
	for _, task := range report.Tasks {
		got := targetTool{task.Target, task.Tool}
		assert.Equal(t, signatures[task.Key], got, task.Key)
	}
}

func TestJoinManifest_PopulatesArgs(t *testing.T) {
	const ld = "Ld /dd/Nuke normal"
	args := []string{"/usr/bin/clang", "-Xlinker", "-reproducible", "-o", "/dd/Nuke"}
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{{Key: logKey(ld, "Nuke"), Ran: true}},
	}
	manifest := buildanalyzer.Manifest{
		Commands: map[string]buildanalyzer.ManifestCommand{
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
	manifest := buildanalyzer.Manifest{
		Commands: map[string]buildanalyzer.ManifestCommand{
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
	manifest := buildanalyzer.Manifest{Commands: map[string]buildanalyzer.ManifestCommand{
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
	manifest := buildanalyzer.Manifest{Commands: map[string]buildanalyzer.ManifestCommand{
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
	manifest := buildanalyzer.Manifest{Commands: map[string]buildanalyzer.ManifestCommand{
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

func TestJoinManifest_SameTargetTwiceTakesTheNextUnmatchedCommand(t *testing.T) {
	const desc = "SwiftDriver Compilation CasePathsMacros normal arm64 com.apple.xcode.tools.swift.compiler"
	scope := "P0:target-CasePathsMacros-PACKAGE-TARGET:CasePathsMacros-SDKROOT:"
	macos := scope + "macosx:SDK_VARIANT:macos:Debug:" + desc
	simulator := scope + "iphonesimulator27.2:SDK_VARIANT:iphonesimulator:Debug:" + desc
	row := `SwiftDriver\ Compilation CasePathsMacros normal arm64 com.apple.xcode.tools.swift.compiler (in target 'CasePathsMacros' from project 'swift-case-paths')`
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{{Key: row, Ran: true}, {Key: row, Ran: true}, {Key: row, Ran: true}},
	}
	manifest := buildanalyzer.Manifest{Commands: map[string]buildanalyzer.ManifestCommand{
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

func TestJoinManifest_ARowWhoseCommandsAreAllTakenStaysUnmatched(t *testing.T) {
	const desc = "ExtractAppIntentsMetadata"
	row := buildanalyzer.Task{Key: logKey(desc, "Nuke"), Ran: true}
	report := buildanalyzer.Report{Tasks: []buildanalyzer.Task{row, row}}
	producer := targetKey(0, "Nuke", desc)
	manifest := buildanalyzer.Manifest{Commands: map[string]buildanalyzer.ManifestCommand{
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
	extract := buildanalyzer.ManifestCommand{Tool: "shell", Description: desc, Args: []string{"appintentsmetadataprocessor"}}
	producer, consumer := extract, extract
	producer.Outputs = []string{"/dd/App.appintents"}
	consumer.Inputs = []string{"/dd/App.appintents"}
	manifest := buildanalyzer.Manifest{Commands: map[string]buildanalyzer.ManifestCommand{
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
	manifest := buildanalyzer.Manifest{Commands: map[string]buildanalyzer.ManifestCommand{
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

// TestReadReport_RealSample reads the sibling xcactivitylog package's CasProbe
// fixture (logFormatVersion 13), shared to avoid committing a second real log.
func TestReadReport_RealSample(t *testing.T) {
	path := filepath.Join("..", "..", "xcactivitylog", "testdata", "sample.xcactivitylog")
	require.FileExists(t, path)

	report, err := buildanalyzer.ReadReport(path)
	require.NoError(t, err)

	assert.Equal(t, "Build CasProbe", report.Build.Title)
	assert.False(t, report.Build.StartedAt.IsZero(), "top-level StartedAt decodes from CF absolute time")
	assert.Positive(t, report.Build.Duration, "top-level build duration is positive")

	assert.Equal(t, "edd98fcade2eb33aa542593a7cd8b696", report.Build.BuildDescriptionHash)
	require.Len(t, report.Tasks, 340)
	assert.Equal(t, "SwiftDriver CasProbe normal arm64 com.apple.xcode.tools.swift.compiler (in target 'CasProbe' from project 'CasProbe')", report.Tasks[314].Key)
	assert.Equal(t, "CasProbe", report.Tasks[314].Target)
	assert.Equal(t, "SwiftDriver", report.Tasks[314].Tool)

	for _, task := range report.Tasks {
		assert.NotEmpty(t, task.Key, "every task carries a signature")
	}
}

// TestReadJoinClassify_EndToEnd chains Read → JoinManifest → Classify against
// an in-memory fixture so the whole pipeline is proven end-to-end without a real
// DerivedData tree.
func TestReadJoinClassify_EndToEnd(t *testing.T) {
	// Report seeded as-if ReadReport returned two ran tasks: one matches the
	// manifest, one is an activity-log-only section with no manifest command.
	report := buildanalyzer.Report{
		Build: buildanalyzer.BuildMeta{Title: "Build Foo"},
		Tasks: []buildanalyzer.Task{
			{Key: `Ld /Foo (in target 'Foo' from project 'Foo')`, Ran: true},
			{Key: `SwiftCachingKeyQuery 1a2b (in target 'Foo' from project 'Foo')`, Ran: true},
		},
	}

	manifest := buildanalyzer.Manifest{
		Commands: map[string]buildanalyzer.ManifestCommand{
			"P2:target-X:Debug:Ld /Foo": {
				Tool: "linker", Description: "Ld /Foo", Outputs: []string{"/Foo"},
			},
			// Planned commands that didn't run this build — they become
			// Planned=true, Ran=false after JoinManifest.
			"P0:target-X:Debug:CompileSwift Bar.swift": {
				Tool: "swift-driver-compilation", Description: "CompileSwift Bar.swift",
			},
			"P0:::CopyPNGFile Icon.png": {
				Tool: "shell", Description: "CopyPNGFile Icon.png",
			},
		},
	}

	buildanalyzer.JoinManifest(&report, manifest)

	snap := buildanalyzer.Snapshot{
		Iteration: 7,
		Rules: map[string]buildanalyzer.RuleResult{
			"CP2:target-X:Debug:Ld /Foo": {
				Key:       "CP2:target-X:Debug:Ld /Foo",
				Iteration: 7,
				Signature: []byte{0x11, 0x22},
			},
			"CP0:target-X:Debug:CompileSwift Bar.swift": {
				Key:       "CP0:target-X:Debug:CompileSwift Bar.swift",
				Iteration: 2,
				Signature: []byte{0x33},
			},
			// CopyPNGFile has no rule row.
		},
	}

	require.NoError(t, buildanalyzer.Classify(t.Context(), &report, snap))

	reasons := map[string]buildanalyzer.ExecutionReason{}
	for _, task := range report.Tasks {
		reasons[task.Key] = task.ExecutionReason
	}

	assert.Equal(t, map[string]buildanalyzer.ExecutionReason{
		`Ld /Foo (in target 'Foo' from project 'Foo')`:                   buildanalyzer.ReasonRanThisBuild,
		`CompileSwift Bar.swift`:                                         buildanalyzer.ReasonSkippedUpToDate,
		`SwiftCachingKeyQuery 1a2b (in target 'Foo' from project 'Foo')`: "",
		`CopyPNGFile Icon.png`:                                           buildanalyzer.ReasonCold,
	}, reasons)
}

func TestJoinClassify_ARowTakesItsOwnTargetsRule(t *testing.T) {
	const desc = "ExtractAppIntentsMetadata"
	foo, bar := targetKey(0, "Foo", desc), targetKey(0, "Bar", desc)
	report := buildanalyzer.Report{Tasks: []buildanalyzer.Task{{Key: logKey(desc, "Foo"), Ran: true}}}
	manifest := buildanalyzer.Manifest{Commands: map[string]buildanalyzer.ManifestCommand{
		foo: {Tool: "shell", Description: desc},
		bar: {Tool: "shell", Description: desc},
	}}
	buildanalyzer.JoinManifest(&report, manifest)
	snap := buildanalyzer.Snapshot{Iteration: 7, Rules: map[string]buildanalyzer.RuleResult{
		"C" + foo: {Key: "C" + foo, Iteration: 7},
		"C" + bar: {Key: "C" + bar, Iteration: 3},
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
	const driver = "P0:target-X:Debug:SwiftDriver Compilation App normal arm64 com.apple.xcode.tools.swift.compiler"
	report := buildanalyzer.Report{
		Tasks: []buildanalyzer.Task{
			{Key: `SwiftCompile normal arm64 Compiling\ A.swift /tmp/A.swift (in target 'App' from project 'App')`, Ran: true},
			{Key: `SwiftCompile normal arm64 Compiling\ B.swift /tmp/B.swift (in target 'App' from project 'App')`, Ran: true},
		},
	}
	manifest := buildanalyzer.Manifest{Commands: map[string]buildanalyzer.ManifestCommand{
		driver: {Tool: "swift-driver-compilation", Description: "SwiftDriver Compilation App normal arm64 com.apple.xcode.tools.swift.compiler"},
	}}
	buildanalyzer.JoinManifest(&report, manifest)
	snap := buildanalyzer.Snapshot{Iteration: 4, Rules: map[string]buildanalyzer.RuleResult{
		"C" + driver: {Key: "C" + driver, Iteration: 4, Signature: []byte{0x0c}},
	}}

	require.NoError(t, buildanalyzer.Classify(t.Context(), &report, snap))

	for _, task := range report.Tasks {
		assert.Equal(t, driver, task.ManifestKey, task.Key)
		assert.Equal(t, buildanalyzer.ReasonRanThisBuild, task.ExecutionReason, task.Key)
		assert.Equal(t, int64(4), task.Iteration, task.Key)
		assert.Equal(t, "0c", task.Signature, task.Key)
	}
}
