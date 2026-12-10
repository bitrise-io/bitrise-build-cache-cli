// Package slftest writes synthetic SLF activity logs, so tests need no real Xcode run.
package slftest

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Builder writes an SLF body token by token.
type Builder struct {
	buf bytes.Buffer
}

func (b *Builder) Magic() *Builder {
	b.buf.WriteString("SLF0")

	return b
}

func (b *Builder) Int(n int64) *Builder {
	fmt.Fprintf(&b.buf, "%d#", n)

	return b
}

func (b *Builder) Str(s string) *Builder {
	fmt.Fprintf(&b.buf, "%d\"%s", len(s), s)

	return b
}

func (b *Builder) Nil() *Builder {
	b.buf.WriteByte('-')

	return b
}

func (b *Builder) ClassName(s string) *Builder {
	fmt.Fprintf(&b.buf, "%d%%%s", len(s), s)

	return b
}

func (b *Builder) ClassRef(idx int64) *Builder {
	fmt.Fprintf(&b.buf, "%d@", idx)

	return b
}

func (b *Builder) ListHeader(n int64) *Builder {
	fmt.Fprintf(&b.buf, "%d(", n)

	return b
}

func (b *Builder) Double(f float64) *Builder {
	raw := make([]byte, 8)
	binary.LittleEndian.PutUint64(raw, math.Float64bits(f))
	b.buf.WriteString(hex.EncodeToString(raw))
	b.buf.WriteByte('^')

	return b
}

// OptStr writes s, or nil when s is empty.
func (b *Builder) OptStr(s string) *Builder {
	if s == "" {
		return b.Nil()
	}

	return b.Str(s)
}

func (b *Builder) Bytes() []byte { return b.buf.Bytes() }

// BuildHeader writes the fields ahead of a build section's subsections; its signature mirrors its title.
func (b *Builder) BuildHeader(classRef int64, title string, started, stopped float64) *Builder {
	b.ClassRef(classRef)
	b.Int(0)
	b.Str("Xcode.IDEActivityLogDomainType.BuildLog")
	b.Str(title)
	b.Str(title)
	b.Double(started)
	b.Double(stopped)

	return b
}

// Section writes a command section: its header, its Children as subsections, then its Tail.
func (b *Builder) Section(classRef int64, s Section) *Builder {
	b.ClassRef(classRef)
	b.Int(2)
	b.Str("com.apple.dt.IDE.BuildLogSection")
	b.Str(s.Title)
	b.Str(s.Signature)
	b.Double(s.Started)
	b.Double(s.Stopped)
	if len(s.Children) > 0 {
		b.ListHeader(int64(len(s.Children)))
		for _, child := range s.Children {
			b.Section(classRef, child)
		}
	} else {
		b.Nil()
	}

	return b.Tail(s)
}

// Tail writes the fields a section carries after its subsections.
func (b *Builder) Tail(s Section) *Builder {
	b.OptStr(s.Text)
	b.Nil()
	b.Int(0)
	b.Int(0)
	b.Int(0)
	b.Int(0)
	b.Nil()
	b.Nil()
	b.OptStr(s.CommandDetail)
	b.OptStr(s.UUID)
	b.Nil()
	b.OptStr(s.XCBuildSignature)
	b.ListHeader(0)
	b.Int(0)

	return b
}

// Section is a section's fields; times are CF absolute-time seconds.
type Section struct {
	Title         string
	Signature     string
	Started       float64
	Stopped       float64
	CommandDetail string
	UUID          string
	Text          string
	// XCBuildSignature is the raw hex-encoded field; empty writes nil.
	XCBuildSignature string
	// Children are written as subsections, ahead of the section's remaining fields.
	Children []Section
}

// Build is a top-level build section; a non-empty Hash names its build description.
type Build struct {
	Title   string
	Started float64
	Stopped float64
	Hash    string
}

// BuildLog returns a gzipped SLF body of one top-level build section with sections as its subsections.
func BuildLog(tb testing.TB, title string, started, stopped float64, sections []Section) []byte {
	tb.Helper()

	b := &Builder{}
	b.Magic().Int(13)                    // logFormatVersion
	b.ClassName("IDEActivityLogSection") // pool[1]
	b.BuildHeader(1, title, started, stopped).ListHeader(int64(len(sections)))
	b.ClassName("IDEActivityLogCommandInvocationSection") // pool[2]

	for _, s := range sections {
		b.Section(2, s)
	}
	b.Tail(Section{})

	return Gzip(tb, b.Bytes())
}

// MultiBuildLog returns a gzipped SLF body of consecutive top-level build sections.
func MultiBuildLog(tb testing.TB, builds []Build) []byte {
	tb.Helper()

	b := &Builder{}
	b.Magic()
	b.Int(13)
	b.ClassName("IDEActivityLogSection")                  // pool[1]
	b.ClassName("IDEActivityLogCommandInvocationSection") // pool[2]

	for _, build := range builds {
		b.BuildHeader(1, build.Title, build.Started, build.Stopped)
		if build.Hash != "" {
			b.Section(2, CreateBuildDescription(build.Hash, build.Started))
		}
	}

	return Gzip(tb, b.Bytes())
}

// CreateBuildDescription is the section that names hash as the build's build description.
func CreateBuildDescription(hash string, at float64) Section {
	return Section{
		Title:            "Create build description",
		Signature:        "CreateBuildDescription",
		Started:          at,
		Stopped:          at,
		CommandDetail:    "CreateBuildDescription",
		UUID:             "0D0D0D0D-BBBB-CCCC-DDDD-EEEEEEEEEEEE",
		XCBuildSignature: hex.EncodeToString(append([]byte{0x01}, hash...)),
	}
}

func Gzip(tb testing.TB, body []byte) []byte {
	tb.Helper()

	var gz bytes.Buffer
	gw := gzip.NewWriter(&gz)
	_, err := gw.Write(body)
	require.NoError(tb, err)
	require.NoError(tb, gw.Close())

	return gz.Bytes()
}

// WriteLog writes body as name in a fresh temp dir and returns its path.
func WriteLog(tb testing.TB, name string, body []byte) string {
	tb.Helper()

	path := filepath.Join(tb.TempDir(), name)
	require.NoError(tb, os.WriteFile(path, body, 0o600))

	return path
}
