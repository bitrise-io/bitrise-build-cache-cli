//go:build unit

package slf_test

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcactivitylog/slf"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcactivitylog/slf/slftest"
)

const base = 812533954.0

func gunzip(t *testing.T, gz []byte) []byte {
	t.Helper()

	r, err := gzip.NewReader(bytes.NewReader(gz))
	require.NoError(t, err)
	body, err := io.ReadAll(r)
	require.NoError(t, err)

	return body
}

func decodeTree(t *testing.T, roots ...slftest.Section) slf.Log {
	t.Helper()

	log, err := slf.Decode(gunzip(t, slftest.TreeLog(t, roots...)))
	require.NoError(t, err)

	return log
}

func requireLayoutError(t *testing.T, body []byte, want string) {
	t.Helper()

	_, err := slf.Decode(body)
	require.ErrorIs(t, err, slf.ErrLayout)
	assert.Regexp(t, `slf: unexpected layout at \d+: `, err.Error())
	assert.ErrorContains(t, err, want)
}

func TestDecode_RealShapedTree(t *testing.T) {
	batch := slftest.Section{
		Title:            "Compiling A.swift, B.swift",
		Signature:        "SwiftCompile normal arm64 Compiling A.swift, B.swift (in target 'App' from project 'App')",
		Started:          base + 1,
		Stopped:          base + 3,
		Text:             "Cache miss\r",
		CommandDetail:    "SwiftCompile normal arm64 Compiling A.swift, B.swift",
		UUID:             "11111111-1111-1111-1111-111111111111",
		XCBuildSignature: "00616263",
		Ints:             []int64{1, 0, 0, 0},
		Children: []slftest.Section{
			{
				Title:     "Compile A.swift",
				Signature: "SwiftCompile normal arm64 /src/A.swift (in target 'App' from project 'App')",
				Started:   base + 2,
				Stopped:   base + 2.5,
				Ints:      []int64{1, 0, 0, 0},
				Messages: []slftest.Message{{
					Title:    "Cannot convert value of type 'String' to specified type 'Int'",
					Severity: 2,
					Type:     "com.apple.dt.IDE.diagnostic",
					Location: &slftest.Location{URL: "file:///src/A.swift", StartingLine: 14, StartingColumn: 21, EndingLine: 14, EndingColumn: 21, CharacterRangeEnd: -1},
					SubMessages: []slftest.Message{{
						Class:    "IDEActivityLogMessage",
						Title:    "Did you mean Int(x)?",
						Location: &slftest.Location{Class: "DVTDocumentLocation", URL: "file:///src/A.swift"},
					}},
					Category:  "Swift Compiler Error",
					Secondary: []slftest.Location{{URL: "file:///src/A.swift", StartingLine: 14, StartingColumn: 21, EndingLine: 14, EndingColumn: 33}},
				}},
			},
			{Title: "Compile B.swift", Signature: "SwiftCompile normal arm64 /src/B.swift", Started: base + 2, Stopped: base + 2.4},
		},
		Messages: []slftest.Message{{Class: "IDEActivityLogActionMessage", Title: "Fix-it", Action: "replace"}},
		Attachments: []slftest.Attachment{
			{Identifier: "com.apple.dt.ActivityLogSectionAttachment.TaskMetrics", Major: 1, Minor: 0, JSON: `{"wcDuration":12}`},
			{Identifier: "com.apple.dt.ActivityLogSectionAttachment.BuildOperationMetrics", Major: 1, Minor: 2, JSON: `{}`},
			{Identifier: "com.apple.dt.ActivityLogSectionAttachment.TaskBacktrace", Major: 2, Minor: 0, JSON: `[]`},
			{Identifier: "com.example.Unknown", Major: 9, Minor: 9},
		},
	}
	unitTest := slftest.Section{
		Class:     "IDEActivityLogUnitTestSection",
		Title:     "Test case testAddFails",
		Signature: "testAddFails",
		Started:   base + 4,
		Stopped:   base + 5,
		Messages:  []slftest.Message{{Class: "IDEActivityLogMessage", Title: "XCTAssertEqual failed", Severity: 2}},
		UnitTest:  &slftest.UnitTest{TestsPassed: "0", Duration: "0.01s", Summary: "failed", SuiteName: "CalcTests", TestName: "testAddFails"},
	}
	link := slftest.Section{Title: "Link App", Signature: "Ld /App normal", Started: base + 6, Stopped: base + 7}
	root := slftest.Section{
		Class:     "IDECommandLineBuildLog",
		Title:     "Building project App",
		Signature: "Building project App",
		Started:   base,
		Stopped:   base + 10,
		Ints:      []int64{1, 0, 0, 0},
		Children: []slftest.Section{
			{Class: "IDEActivityLogSection", Title: "Prepare packages", Signature: "Prepare packages", Started: base, Stopped: base + 0.1},
			batch,
			unitTest,
			link,
		},
		Messages: []slftest.Message{{
			Title:    "No profile for team",
			Severity: 2,
			Location: &slftest.Location{Class: "Xcode3ProjectDocumentLocation", URL: "file:///src/App.xcodeproj/"},
		}},
	}
	second := slftest.Section{
		Class:     "IDEActivityLogMajorGroupSection",
		Title:     "Build target Lib",
		Signature: "Build target Lib",
		Started:   base + 11,
		Stopped:   base + 12,
		Messages: []slftest.Message{
			{Class: "IDEClangDiagnosticActivityLogMessage", Title: "member", Location: &slftest.Location{Class: "DVTMemberDocumentLocation", URL: "file:///src/L.h", Member: "Foo.bar"}},
			{Title: "ib", Location: &slftest.Location{Class: "IBDocumentMemberLocation", URL: "file:///src/Main.storyboard", Member: "abc-12-def"}},
			{Title: "log", Location: &slftest.Location{Class: "IDELogDocumentLocation", URL: "file:///log"}},
		},
	}

	log := decodeTree(t, root, second)

	assert.Equal(t, int64(13), log.Version)
	require.Len(t, log.Sections, 2)

	r := log.Sections[0]
	assert.Equal(t, "IDECommandLineBuildLog", r.Class)
	assert.Equal(t, "Building project App", r.Title)
	assert.Equal(t, []int64{1, 0, 0, 0}, r.Ints)
	assert.Equal(t, []int64{0}, r.Trailing)
	require.Len(t, r.Messages, 1)
	assert.Equal(t, &slf.DocumentLocation{Class: "Xcode3ProjectDocumentLocation", URL: "file:///src/App.xcodeproj/"}, r.Messages[0].Location)
	require.Len(t, r.Children, 4)
	assert.Equal(t, "IDEActivityLogSection", r.Children[0].Class)

	b := r.Children[1]
	assert.Equal(t, slftest.CommandClass, b.Class)
	assert.Equal(t, int64(2), b.Type)
	assert.Equal(t, "com.apple.dt.IDE.BuildLogSection", b.Domain)
	assert.Equal(t, batch.Signature, b.Signature)
	assert.InDelta(t, base+1, b.Started, 0)
	assert.InDelta(t, base+3, b.Stopped, 0)
	assert.Equal(t, "Cache miss\r", b.Text)
	assert.Equal(t, batch.CommandDetail, b.CommandDetail)
	assert.Equal(t, batch.UUID, b.UniqueID)
	assert.Equal(t, "00616263", b.XCBuildSignature)
	assert.Equal(t, []int64{1, 0, 0, 0}, b.Ints)
	assert.Equal(t, []slf.Message{{Class: "IDEActivityLogActionMessage", Title: "Fix-it", Action: "replace"}}, b.Messages)
	assert.Equal(t, []slf.Attachment{
		{Class: "IDEFoundation.IDEActivityLogSectionAttachment", Identifier: "com.apple.dt.ActivityLogSectionAttachment.TaskMetrics", MajorVersion: 1, JSON: `{"wcDuration":12}`},
		{Class: "IDEFoundation.IDEActivityLogSectionAttachment", Identifier: "com.apple.dt.ActivityLogSectionAttachment.BuildOperationMetrics", MajorVersion: 1, MinorVersion: 2, JSON: `{}`},
		{Class: "IDEFoundation.IDEActivityLogSectionAttachment", Identifier: "com.apple.dt.ActivityLogSectionAttachment.TaskBacktrace", MajorVersion: 2, JSON: `[]`},
		{Class: "IDEFoundation.IDEActivityLogSectionAttachment", Identifier: "com.example.Unknown", MajorVersion: 9, MinorVersion: 9},
	}, b.Attachments)

	require.Len(t, b.Children, 2)
	a := b.Children[0]
	assert.Empty(t, a.Text)
	assert.Equal(t, []slf.Message{{
		Class:    "IDEDiagnosticActivityLogMessage",
		Title:    "Cannot convert value of type 'String' to specified type 'Int'",
		Severity: 2,
		Type:     "com.apple.dt.IDE.diagnostic",
		Location: &slf.DocumentLocation{Class: "DVTTextDocumentLocation", URL: "file:///src/A.swift", StartingLine: 14, StartingColumn: 21, EndingLine: 14, EndingColumn: 21, CharacterRangeEnd: -1},
		SubMessages: []slf.Message{{
			Class:    "IDEActivityLogMessage",
			Title:    "Did you mean Int(x)?",
			Location: &slf.DocumentLocation{Class: "DVTDocumentLocation", URL: "file:///src/A.swift"},
		}},
		Category:           "Swift Compiler Error",
		SecondaryLocations: []slf.DocumentLocation{{Class: "DVTTextDocumentLocation", URL: "file:///src/A.swift", StartingLine: 14, StartingColumn: 21, EndingLine: 14, EndingColumn: 33}},
	}}, a.Messages)
	assert.Equal(t, "Compile B.swift", b.Children[1].Title)

	u := r.Children[2]
	assert.Equal(t, "IDEActivityLogUnitTestSection", u.Class)
	assert.Equal(t, &slf.UnitTest{TestsPassed: "0", Duration: "0.01s", Summary: "failed", SuiteName: "CalcTests", TestName: "testAddFails"}, u.UnitTest)
	require.Len(t, u.Messages, 1)
	assert.Equal(t, "XCTAssertEqual failed", u.Messages[0].Title)

	l := r.Children[3]
	assert.Equal(t, "Ld /App normal", l.Signature)
	assert.Equal(t, []int64{0, 0, 0, 0}, l.Ints)
	assert.Empty(t, l.Messages)

	s := log.Sections[1]
	assert.Equal(t, "IDEActivityLogMajorGroupSection", s.Class)
	require.Len(t, s.Messages, 3)
	assert.Equal(t, "IDEClangDiagnosticActivityLogMessage", s.Messages[0].Class)
	assert.Equal(t, &slf.DocumentLocation{Class: "DVTMemberDocumentLocation", URL: "file:///src/L.h", Member: "Foo.bar"}, s.Messages[0].Location)
	assert.Equal(t, &slf.DocumentLocation{Class: "IBDocumentMemberLocation", URL: "file:///src/Main.storyboard", Member: "abc-12-def"}, s.Messages[1].Location)
	assert.Equal(t, &slf.DocumentLocation{Class: "IDELogDocumentLocation", URL: "file:///log"}, s.Messages[2].Location)
}

func TestDecode_NoSections(t *testing.T) {
	log, err := slf.Decode([]byte("SLF013#"))
	require.NoError(t, err)

	assert.Equal(t, slf.Log{Version: 13}, log)
}

func TestDecode_NilHeaderStrings(t *testing.T) {
	b := &slftest.Builder{}
	b.Magic().Int(13)
	b.Class("IDEActivityLogSection").Int(0).Nil().Nil().Nil().Double(base).Double(base + 1).Nil()
	b.Tail(slftest.Section{})

	log, err := slf.Decode(b.Bytes())
	require.NoError(t, err)

	require.Len(t, log.Sections, 1)
	assert.Empty(t, log.Sections[0].Domain)
	assert.Empty(t, log.Sections[0].Title)
	assert.Empty(t, log.Sections[0].Signature)
}

func TestDecode_PostMessageAndTrailingInts(t *testing.T) {
	for ints := 2; ints <= 5; ints++ {
		for trailing := range 3 {
			t.Run(fmt.Sprintf("%d ints, %d trailing", ints, trailing), func(t *testing.T) {
				shaped := func(s slftest.Section) slftest.Section {
					s.Ints, s.Trailing = make([]int64, ints), make([]int64, trailing)

					return s
				}
				cmd := shaped(slftest.Section{Title: "Compile A", Signature: "SwiftCompile A"})
				next := shaped(slftest.Section{Title: "Link", Signature: "Ld App"})
				body := gunzip(t, slftest.TreeLog(t, shaped(slftest.Section{Class: "IDEActivityLogSection", Title: "Build", Children: []slftest.Section{cmd, next}})))

				log, err := slf.Decode(body)
				switch {
				case ints < 3 || ints > 4:
					require.ErrorIs(t, err, slf.ErrLayout)
					require.ErrorContains(t, err, fmt.Sprintf("status ints: want 3 or 4, got %d", min(ints, 5)))
				case trailing > 1:
					require.ErrorIs(t, err, slf.ErrLayout)
					require.ErrorContains(t, err, "a second trailing int")
				default:
					require.NoError(t, err)
					children := log.Sections[0].Children
					require.Len(t, children, 2)
					assert.Len(t, children[0].Ints, ints)
					assert.Len(t, children[0].Trailing, trailing)
					assert.Equal(t, "Ld App", children[1].Signature)
				}
			})
		}
	}
}

func TestDecode_MixedIntShapes(t *testing.T) {
	tests := []struct {
		name string
		next slftest.Section
		want string
	}{
		{name: "status ints", next: slftest.Section{Ints: []int64{0, 0, 0}}, want: "3 status and 1 trailing ints, the first section decoded 4 and 1"},
		{name: "trailing int", next: slftest.Section{Trailing: []int64{}}, want: "4 status and 0 trailing ints, the first section decoded 4 and 1"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.next.Title, tc.next.Signature = "Link", "Ld App"
			first := slftest.Section{Title: "Compile A", Signature: "SwiftCompile A"}

			requireLayoutError(t, gunzip(t, slftest.TreeLog(t, slftest.Section{Class: "IDEActivityLogSection", Title: "Build", Children: []slftest.Section{first, tc.next}})), tc.want)
		})
	}
}

func TestDecode_MixedIntShapes_PointsAtSection(t *testing.T) {
	b := &slftest.Builder{}
	b.Magic().Int(13)
	b.Class("IDEActivityLogSection").Int(0).Str("d").Str("Build").Str("Build").Double(base).Double(base + 1).ListHeader(2)
	b.Node(slftest.Section{Title: "first"})
	at := len(b.Bytes())
	b.Node(slftest.Section{Title: "second", Ints: []int64{0, 0, 0}})
	b.Tail(slftest.Section{})

	requireLayoutError(t, b.Bytes(), fmt.Sprintf("at %d: %s: 3 status", at, slftest.CommandClass))
}

func TestDecode_ClassPool(t *testing.T) {
	t.Run("declared mid-list and mid-message", func(t *testing.T) {
		b := &slftest.Builder{}
		b.Magic().Int(13)
		b.Class("IDEActivityLogSection").Int(0).Str("d").Str("Build").Str("Build").Double(base).Double(base + 1).ListHeader(2)
		b.Node(slftest.Section{Title: "first"})
		// The second child's class is declared between the siblings, the message's location class inside the message.
		b.Node(slftest.Section{Class: "IDEActivityLogMajorGroupSection", Title: "second", Messages: []slftest.Message{{
			Title:    "m",
			Location: &slftest.Location{Class: "DVTDocumentLocation", URL: "file:///x"},
		}}})
		b.Tail(slftest.Section{})

		log, err := slf.Decode(b.Bytes())
		require.NoError(t, err)

		children := log.Sections[0].Children
		require.Len(t, children, 2)
		assert.Equal(t, slftest.CommandClass, children[0].Class)
		assert.Equal(t, "IDEActivityLogMajorGroupSection", children[1].Class)
		assert.Equal(t, "DVTDocumentLocation", children[1].Messages[0].Location.Class)
	})

	t.Run("reference past the pool", func(t *testing.T) {
		b := &slftest.Builder{}
		b.Magic().Int(13).ClassName("IDEActivityLogSection").ClassRef(2)

		requireLayoutError(t, b.Bytes(), "section: class 2 not declared")
	})

	t.Run("nil section class", func(t *testing.T) {
		requireLayoutError(t, (&slftest.Builder{}).Magic().Int(13).ClassRef(0).Bytes(), "section: want class, got nil")
	})
}

func TestDecode_LayoutErrors(t *testing.T) {
	section := func(s slftest.Section) []byte {
		return gunzip(t, slftest.TreeLog(t, slftest.Section{Class: "IDEActivityLogSection", Title: "Build", Children: []slftest.Section{s}}))
	}

	tests := []struct {
		name string
		body []byte
		want string
	}{
		{name: "unknown section class", body: section(slftest.Section{Class: "IDEActivityLogFutureSection"}), want: `section: unknown class "IDEActivityLogFutureSection"`},
		{name: "unknown message class", body: section(slftest.Section{Messages: []slftest.Message{{Class: "IDEActivityLogAnalyzerResultMessage"}}}), want: `message: unknown class "IDEActivityLogAnalyzerResultMessage"`},
		{name: "unknown location class", body: section(slftest.Section{Messages: []slftest.Message{{Location: &slftest.Location{Class: "DVTFutureLocation"}}}}), want: `location: unknown class "DVTFutureLocation"`},
		{
			name: "string for section type",
			body: (&slftest.Builder{}).Magic().Int(13).Class("IDEActivityLogSection").Str("0").Bytes(),
			want: "IDEActivityLogSection type: want int, got string",
		},
		{
			name: "int for title",
			body: (&slftest.Builder{}).Magic().Int(13).Class("IDEActivityLogSection").Int(0).Str("d").Int(1).Bytes(),
			want: "IDEActivityLogSection title: want string, got int",
		},
		{
			name: "int for started",
			body: (&slftest.Builder{}).Magic().Int(13).Class("IDEActivityLogSection").Int(0).Str("d").Str("t").Str("s").Int(1).Bytes(),
			want: "IDEActivityLogSection started: want double, got int",
		},
		{
			name: "string for subsections",
			body: (&slftest.Builder{}).Magic().Int(13).Class("IDEActivityLogSection").Int(0).Str("d").Str("t").Str("s").Double(base).Double(base).Str("x").Bytes(),
			want: "IDEActivityLogSection subsections: want list, got string",
		},
		{
			name: "int before text",
			body: (&slftest.Builder{}).Magic().Int(13).Class("IDEActivityLogSection").Int(0).Str("d").Str("t").Str("s").Double(base).Double(base).Nil().Int(0).Str("text").Bytes(),
			want: "IDEActivityLogSection text: want string, got int",
		},
		{
			name: "string for message severity",
			body: (&slftest.Builder{}).Magic().Int(13).Class("IDEActivityLogSection").Int(0).Str("d").Str("t").Str("s").Double(base).Double(base).Nil().Nil().
				ListHeader(1).Class("IDEActivityLogMessage").Str("m").Nil().Int(0).Int(0).Int(0).Nil().Str("2").Bytes(),
			want: "IDEActivityLogMessage severity: want int, got string",
		},
		{
			name: "string for attachment payload",
			body: (&slftest.Builder{}).Magic().Int(13).Class("IDEActivityLogSection").Int(0).Str("d").Str("t").Str("s").Double(base).Double(base).Nil().Nil().Nil().
				Int(0).Int(0).Int(0).Int(0).Nil().Nil().Nil().Nil().Nil().Nil().ListHeader(1).Class("IDEFoundation.IDEActivityLogSectionAttachment").Str("id").Int(1).Int(0).Str("{}").Bytes(),
			want: "IDEFoundation.IDEActivityLogSectionAttachment payload: want JSON, got string",
		},
		{
			name: "unknown attachment class",
			body: (&slftest.Builder{}).Magic().Int(13).Class("IDEActivityLogSection").Int(0).Str("d").Str("t").Str("s").Double(base).Double(base).Nil().Nil().Nil().
				Int(0).Int(0).Int(0).Int(0).Nil().Nil().Nil().Nil().Nil().Nil().ListHeader(1).Class("IDEFoundation.IDEFutureAttachment").Bytes(),
			want: `attachment: unknown class "IDEFoundation.IDEFutureAttachment"`,
		},
		{
			name: "unknown IB member class",
			body: (&slftest.Builder{}).Magic().Int(13).Class("IDEActivityLogSection").Int(0).Str("d").Str("t").Str("s").Double(base).Double(base).Nil().Nil().
				ListHeader(1).Class("IDEActivityLogMessage").Str("m").Nil().Int(0).Int(0).Int(0).Nil().Int(2).Nil().
				Class("IBDocumentMemberLocation").Str("file:///Main.storyboard").Double(0).Class("IBFutureID").Bytes(),
			want: `IBDocumentMemberLocation member: unknown class "IBFutureID"`,
		},
		{
			name: "EOF mid-tail",
			body: (&slftest.Builder{}).Magic().Int(13).Class("IDEActivityLogSection").Int(0).Str("d").Str("t").Str("s").Double(base).Double(base).Nil().Nil().Nil().Int(0).Int(0).Int(0).Int(0).Bytes(),
			want: "IDEActivityLogSection subtitle: got EOF",
		},
		{
			name: "list longer than the log",
			body: (&slftest.Builder{}).Magic().Int(13).Class("IDEActivityLogSection").Int(0).Str("d").Str("t").Str("s").Double(base).Double(base).ListHeader(1 << 40).Bytes(),
			want: "section: got EOF",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			requireLayoutError(t, tc.body, tc.want)
		})
	}
}

func TestDecode_ErrorOffset(t *testing.T) {
	b := &slftest.Builder{}
	b.Magic().Int(13).Class("IDEActivityLogSection").Int(0).Str("d").Str("t").Str("s").Double(base).Double(base).Nil()
	offset := len(b.Bytes())
	b.Int(0)

	_, err := slf.Decode(b.Bytes())
	assert.ErrorContains(t, err, fmt.Sprintf("at %d: IDEActivityLogSection text", offset))
}

func TestDecode_IBMemberLocationNeedsNil(t *testing.T) {
	b := &slftest.Builder{}
	b.Magic().Int(13).Class("IDEActivityLogSection").Int(0).Str("d").Str("t").Str("s").Double(base).Double(base).Nil().Nil().
		ListHeader(1).Class("IDEActivityLogMessage").Str("m").Nil().Int(0).Int(0).Int(0).Nil().Int(2).Nil().
		Class("IBDocumentMemberLocation").Str("file:///Main.storyboard").Double(0).Class("IBMemberID").Str("abc").Str("not nil")

	requireLayoutError(t, b.Bytes(), "IBDocumentMemberLocation attribute search location: want nil, got string")
}

func TestDecode_Depth(t *testing.T) {
	nest := func(depth int) slftest.Section {
		s := slftest.Section{Title: "leaf"}
		for range depth - 1 {
			s = slftest.Section{Title: "parent", Children: []slftest.Section{s}}
		}

		return s
	}

	_, err := slf.Decode(gunzip(t, slftest.TreeLog(t, nest(64))))
	require.NoError(t, err)

	requireLayoutError(t, gunzip(t, slftest.TreeLog(t, nest(65))), "nested deeper than 64")

	msg := slftest.Message{Title: "leaf"}
	for range 63 {
		msg = slftest.Message{Title: "parent", SubMessages: []slftest.Message{msg}}
	}
	requireLayoutError(t, gunzip(t, slftest.TreeLog(t, slftest.Section{Title: "s", Messages: []slftest.Message{msg}})), "nested deeper than 64")
}

func TestDecode_TokenErrorsAreNotLayoutErrors(t *testing.T) {
	_, err := slf.Decode([]byte("SLF013#12!"))
	require.Error(t, err)
	require.NotErrorIs(t, err, slf.ErrLayout)
	require.ErrorContains(t, err, "unknown sentinel")

	_, err = slf.Decode([]byte("NOPE"))
	assert.ErrorContains(t, err, "bad magic")
}
