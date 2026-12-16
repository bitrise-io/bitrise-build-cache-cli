package slftest

import (
	"fmt"
	"testing"
)

// CommandClass is the class of a Section with no Class.
const CommandClass = "IDEActivityLogCommandInvocationSection"

// TreeLog returns a gzipped SLF 13 body of well-formed top-level sections, each written as a Node.
func TreeLog(tb testing.TB, roots ...Section) []byte {
	tb.Helper()

	return VersionedTreeLog(tb, 13, roots...)
}

// VersionedTreeLog is TreeLog with version as the log's SLF version.
func VersionedTreeLog(tb testing.TB, version int64, roots ...Section) []byte {
	tb.Helper()

	b := &Builder{}
	b.Magic().Int(version)
	for _, root := range roots {
		b.Node(root)
	}

	return Gzip(tb, b.Bytes())
}

// Node writes s and its Children as sections of their Class, declaring each class on its first use.
func (b *Builder) Node(s Section) *Builder {
	class := s.Class
	if class == "" {
		class = CommandClass
	}

	b.Class(class)
	if class == CommandClass {
		b.header(commandSectionType, commandSectionDomain, s)
	} else {
		b.header(0, buildSectionDomain, s)
	}
	b.children(s.Children, func(child Section) { b.Node(child) })

	return b.Tail(s)
}

// Message is an activity log message; times and ranges are written as zero.
type Message struct {
	// Class defaults to IDEDiagnosticActivityLogMessage.
	Class       string
	Title       string
	Severity    int64
	Type        string
	Location    *Location
	SubMessages []Message
	Category    string
	Secondary   []Location
	// Action is written for an IDEActivityLogActionMessage only.
	Action string
}

// Location is a message's document location.
type Location struct {
	// Class defaults to DVTTextDocumentLocation.
	Class string
	URL   string
	// StartingLine and the rest are DVTTextDocumentLocation's zero-based ints, as Xcode writes them.
	StartingLine, StartingColumn, EndingLine, EndingColumn int64
	CharacterRangeEnd, CharacterRangeStart, Encoding       int64
	// Member is DVTMemberDocumentLocation's member, or IBDocumentMemberLocation's identifier.
	Member string
}

// Attachment is a section attachment; an empty JSON writes nil.
type Attachment struct {
	Identifier   string
	Major, Minor int64
	JSON         string
}

// UnitTest is what an IDEActivityLogUnitTestSection writes after its trailing int.
type UnitTest struct {
	TestsPassed, Duration, Summary, SuiteName, TestName, PerformanceTestOutput string
}

func (b *Builder) messages(msgs []Message) {
	if len(msgs) == 0 {
		b.Nil()

		return
	}

	b.ListHeader(int64(len(msgs)))
	for _, m := range msgs {
		b.Message(m)
	}
}

// Message writes m and its SubMessages.
func (b *Builder) Message(m Message) *Builder {
	class := m.Class
	if class == "" {
		class = "IDEDiagnosticActivityLogMessage"
	}

	b.Class(class)
	b.Str(m.Title).Nil().Int(0).Int(0).Int(0)
	b.messages(m.SubMessages)
	b.Int(m.Severity).OptStr(m.Type)
	b.OptLocation(m.Location)
	b.OptStr(m.Category)
	b.ListHeader(int64(len(m.Secondary)))
	for _, loc := range m.Secondary {
		b.Location(loc)
	}
	b.Nil()
	if class == "IDEActivityLogActionMessage" {
		b.Str(m.Action)
	}

	return b
}

// OptLocation writes loc, or nil when loc is nil.
func (b *Builder) OptLocation(loc *Location) *Builder {
	if loc == nil {
		return b.Nil()
	}

	return b.Location(*loc)
}

func (b *Builder) Location(loc Location) *Builder {
	class := loc.Class
	if class == "" {
		class = "DVTTextDocumentLocation"
	}

	b.Class(class).Str(loc.URL).Double(0)
	switch class {
	case "DVTTextDocumentLocation":
		for _, n := range []int64{loc.StartingLine, loc.StartingColumn, loc.EndingLine, loc.EndingColumn, loc.CharacterRangeEnd, loc.CharacterRangeStart, loc.Encoding} {
			b.Int(n)
		}
	case "DVTMemberDocumentLocation":
		b.Str(loc.Member)
	case "IBDocumentMemberLocation":
		b.Class("IBMemberID").Str(loc.Member).Nil()
	}

	return b
}

func (b *Builder) Attachment(a Attachment) *Builder {
	b.Class("IDEFoundation.IDEActivityLogSectionAttachment")
	b.Str(a.Identifier).Int(a.Major).Int(a.Minor)
	if a.JSON == "" {
		return b.Nil()
	}
	fmt.Fprintf(&b.buf, "%d*%s", len(a.JSON), a.JSON)

	return b
}

func (b *Builder) unitTest(u UnitTest) {
	for _, s := range []string{u.TestsPassed, u.Duration, u.Summary, u.SuiteName, u.TestName, u.PerformanceTestOutput} {
		b.OptStr(s)
	}
}
