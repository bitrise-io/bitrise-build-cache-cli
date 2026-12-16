// Package activitylog reads the build and command sections of a gzipped .xcactivitylog; internal/xcactivitylog reads the same file for the hit rate only.
package activitylog

import (
	"compress/gzip"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcactivitylog/slf"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/internal/ctxio"
)

// Log is what an .xcactivitylog records: its primary build and the commands it ran, in log order.
type Log struct {
	Build    Build
	Commands []Command
	// Fallback is why the log was read flat, without its nesting; nil when its section tree decoded.
	Fallback error
	// StatusKnown is whether Commands carry Failed and Cancelled: only SLF 13's four status ints are verified.
	StatusKnown bool
}

// Build is the log's longest build section; DescriptionHash is from its top-level section's subtree, or its window when read flat.
type Build struct {
	Title      string
	StartedAt  time.Time
	FinishedAt time.Time
	Duration   time.Duration
	// DescriptionHash names the `XCBuildData/<hash>.xcbuilddata` the build ran with.
	DescriptionHash string
}

// Command is a single IDEActivityLogCommandInvocationSection; a log read flat sets only Signature, StartedAt and Duration, and Parent to NoParent.
type Command struct {
	// Signature is the section signature, e.g.
	// `Ld /path/Foo.app/Foo normal (in target 'Foo' from project 'Foo')`.
	Signature string
	StartedAt time.Time
	Duration  time.Duration
	// Parent is the index in Log.Commands of the nearest command containing this one, else NoParent.
	Parent int
	// LLBuildKey is the task's llbuild key: the section's xcbuildSignature hex-decoded, when it is 0x00 and the key.
	LLBuildKey string
	// Output is the section's own text, as written (lines end in \r).
	Output string
	// Failed is the first status int, unless Cancelled; false unless Log.StatusKnown.
	Failed bool
	// Cancelled is the second status int; false unless Log.StatusKnown.
	Cancelled bool
	// Messages are the section's own messages, without their sub-messages.
	Messages []Message
}

// NoParent is a Command's Parent when no command contains it.
const NoParent = -1

// Message is a message a section wrote.
type Message struct {
	// Severity is Xcode's: 0 a note, 1 a warning, 2 an error.
	Severity int
	Title    string
	// URL is the message's document URL; empty when it has no location.
	URL string
	// Line and Column are 1-based; 0 when the location has no text position.
	Line   int
	Column int
}

// Read decompresses a .xcactivitylog and returns its primary build and one
// Command per IDEActivityLogCommandInvocationSection found in the log. It stops
// reading when ctx ends; the parse that follows is not stopped.
func Read(ctx context.Context, path string) (Log, error) {
	f, err := os.Open(path)
	if err != nil {
		return Log{}, fmt.Errorf("open xcactivitylog: %w", err)
	}
	defer f.Close()

	gz, err := gzip.NewReader(ctxio.Reader(ctx, f))
	if err != nil {
		return Log{}, fmt.Errorf("decompress xcactivitylog: %w", err)
	}
	defer gz.Close()

	// SLF payloads carry multi-MB rows; ReadAll matches internal/xcactivitylog.
	body, err := io.ReadAll(gz)
	if err != nil {
		return Log{}, fmt.Errorf("read xcactivitylog body: %w", err)
	}

	return readBody(body)
}

// readBody reads body's section tree, else walks it flat as before the tree; a token error fails both.
func readBody(body []byte) (Log, error) {
	log, treeErr := decodeTree(body)
	if treeErr == nil {
		return log, nil
	}

	log, err := parse(body)
	if err != nil {
		return Log{}, err
	}
	log.Fallback = treeErr
	for i := range log.Commands {
		log.Commands[i].Parent = NoParent
	}

	return log, nil
}

// MostRecent walks DerivedData/Logs/Build/*.xcactivitylog under
// derivedData and returns the newest by mtime, the first by name on a tie.
// Empty string + no error when the directory holds no such file (callers
// decide whether that's fatal).
func MostRecent(derivedData string) (string, error) {
	dir := paths.XcodeBuildLogsDir(derivedData)

	// ReadDir sorts by name, so keeping only a strictly newer entry breaks ties by name.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", dir, err)
	}

	var (
		newest      string
		newestMtime time.Time
	)

	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".xcactivitylog") {
			continue
		}

		info, err := e.Info()
		if err != nil {
			continue
		}

		if newest == "" || info.ModTime().After(newestMtime) {
			newest, newestMtime = filepath.Join(dir, e.Name()), info.ModTime()
		}
	}

	return newest, nil
}

// Private — SLF parse

// commandInvocationClass is the one section class whose instances become Commands.
const commandInvocationClass = "IDEActivityLogCommandInvocationSection"

// Non-command section classes are Build candidates; xcodebuild writes
// its top-level section as an IDECommandLineBuildLog.
const (
	buildSectionClass        = "IDEActivityLogSection"
	commandLineBuildLogClass = "IDECommandLineBuildLog"
	// majorGroupSectionClass is in no log seen yet; XCLogParser reads it with the same layout.
	majorGroupSectionClass = "IDEActivityLogMajorGroupSection"
)

// createBuildDescriptionDetail is the commandDetailDesc of the section whose
// xcbuildSignature names the build description the build ran with.
const createBuildDescriptionDetail = "CreateBuildDescription"

// parse walks the SLF token stream once. Section fields vary in count
// (attachments and nested messages are variable-length lists), so instead of
// consuming a fixed window per class, the walker buffers tokens between
// consecutive section openers (classRefs to a section class).
// Attachments and diagnostics are classRef to OTHER classes; those are not
// section boundaries and get swallowed into the current buffer.
func parse(body []byte) (Log, error) {
	rd, err := slf.NewReader(body)
	if err != nil {
		return Log{}, fmt.Errorf("decode xcactivitylog: %w", err)
	}

	st := &parseState{pool: []string{""}}

	for !rd.AtEOF() {
		tok, err := rd.Next()
		if err != nil {
			return Log{}, fmt.Errorf("decode xcactivitylog: %w", err)
		}

		st.consume(tok)
	}
	st.flush()

	var build Build
	if i := primaryBuild(st.builds); i >= 0 {
		build = st.builds[i]
		build.DescriptionHash = st.buildDescriptionFor(build)
	}

	return Log{Build: build, Commands: st.commands}, nil
}

// primaryBuild is the index of the longest build section, nested ones included; ties keep the first, -1 when none.
func primaryBuild(builds []Build) int {
	primary := -1
	for i, b := range builds {
		if primary < 0 || b.Duration > builds[primary].Duration {
			primary = i
		}
	}

	return primary
}

// parseState is the walker's working set.
type parseState struct {
	pool []string

	commands []Command
	builds   []Build

	fields    []slf.Token
	isCommand bool
	haveOpen  bool

	buildDescriptions  []buildDescription
	inBuildDescription bool
}

// buildDescription is a plan the log names, stamped with the start of the section it was read in.
type buildDescription struct {
	hash string
	at   time.Time
}

func (s *parseState) consume(tok slf.Token) {
	switch tok.Kind {
	case slf.KindClassName:
		s.pool = append(s.pool, tok.Str)
	case slf.KindClassRef:
		s.consumeClassRef(tok)
	case slf.KindInt, slf.KindString, slf.KindDouble, slf.KindNil, slf.KindListHeader, slf.KindJSONAttachment:
		if tok.Kind == slf.KindString {
			s.noteBuildDescription(tok.Str)
		}

		if s.haveOpen {
			s.fields = append(s.fields, tok)
		}
	}
}

// noteBuildDescription records each xcbuildSignature that follows a
// CreateBuildDescription detail within the same section.
func (s *parseState) noteBuildDescription(str string) {
	switch {
	case str == createBuildDescriptionDetail:
		s.inBuildDescription = true
	case s.inBuildDescription:
		if hash := decodeBuildDescriptionSignature(str); hash != "" {
			s.buildDescriptions = append(s.buildDescriptions, buildDescription{hash: hash, at: s.sectionStart()})
			s.inBuildDescription = false
		}
	}
}

func (s *parseState) sectionStart() time.Time {
	for _, tok := range s.fields {
		if tok.Kind == slf.KindDouble {
			return absoluteTimeToTime(tok.Float)
		}
	}

	return time.Time{}
}

// buildDescriptionFor is the last plan named inside build's window; a package-preparation plan, if a log names one, comes before the main build's.
func (s *parseState) buildDescriptionFor(build Build) string {
	for _, d := range slices.Backward(s.buildDescriptions) {
		// The window stops short of the finish, where a following build may start.
		if !d.at.Before(build.StartedAt) && d.at.Before(build.FinishedAt) {
			return d.hash
		}
	}

	return ""
}

// decodeBuildDescriptionSignature returns the 32-hex hash from an
// xcbuildSignature that hex-encodes 0x01 followed by that hash, else "".
func decodeBuildDescriptionSignature(str string) string {
	const hashLen = 32

	if len(str) != 2*(1+hashLen) {
		return ""
	}

	raw, err := hex.DecodeString(str)
	if err != nil || raw[0] != 0x01 || !paths.IsXcodeBuildDataHash(string(raw[1:])) {
		return ""
	}

	return string(raw[1:])
}

func (s *parseState) consumeClassRef(tok slf.Token) {
	idx := int(tok.Int)
	switch {
	case idx <= 0 || idx >= len(s.pool):
		if s.haveOpen {
			s.fields = append(s.fields, slf.Token{Kind: slf.KindNil})
		}
	case isSectionClass(s.pool[idx]):
		s.flush()
		s.inBuildDescription = false
		s.haveOpen = true
		s.isCommand = s.pool[idx] == commandInvocationClass
	}
}

func isSectionClass(name string) bool {
	switch name {
	case commandInvocationClass, buildSectionClass, commandLineBuildLogClass, majorGroupSectionClass:
		return true
	default:
		return false
	}
}

func (s *parseState) flush() {
	if !s.haveOpen {
		return
	}

	if s.isCommand {
		if cmd, ok := commandFromFields(s.fields); ok {
			s.commands = append(s.commands, cmd)
		}
	} else if b, ok := buildFromFields(s.fields); ok {
		s.builds = append(s.builds, b)
	}

	s.fields = s.fields[:0]
	s.haveOpen = false
	s.isCommand = false
}

// commandFromFields lifts a Command from a section's buffered tokens, which may
// include tokens of nested attachments and messages.
func commandFromFields(fields []slf.Token) (Command, bool) {
	h, ok := headerFromFields(fields)
	if !ok {
		return Command{}, false
	}

	return Command{
		Signature: h.signature,
		StartedAt: absoluteTimeToTime(h.started),
		Duration:  durationBetween(h.started, h.stopped),
	}, true
}

// buildFromFields lifts a Build from a build section's buffered tokens.
func buildFromFields(fields []slf.Token) (Build, bool) {
	h, ok := headerFromFields(fields)
	if !ok {
		return Build{}, false
	}

	return Build{
		Title:      h.title,
		StartedAt:  absoluteTimeToTime(h.started),
		FinishedAt: absoluteTimeToTime(h.stopped),
		Duration:   durationBetween(h.started, h.stopped),
	}, true
}

// Private — field helpers

// sectionHeader holds the fields every section class writes ahead of its subsections.
type sectionHeader struct {
	title     string
	signature string
	started   float64
	stopped   float64
}

// headerFromFields reads the header by position: sectionType, domainType,
// title, signature, timeStartedRecording, timeStoppedRecording.
func headerFromFields(fields []slf.Token) (sectionHeader, bool) {
	if len(fields) < 6 || fields[0].Kind != slf.KindInt || fields[4].Kind != slf.KindDouble || fields[5].Kind != slf.KindDouble {
		return sectionHeader{}, false
	}

	// A nil string's Str is empty.
	for _, tok := range fields[1:4] {
		if tok.Kind != slf.KindString && tok.Kind != slf.KindNil {
			return sectionHeader{}, false
		}
	}

	return sectionHeader{
		title:     fields[2].Str,
		signature: fields[3].Str,
		started:   fields[4].Float,
		stopped:   fields[5].Float,
	}, true
}

// absoluteTimeToTime converts a CoreFoundation absolute time (seconds since
// 2001-01-01 00:00:00 UTC) to time.Time. Xcode writes timeStartedRecording
// and timeStoppedRecording in this reference.
func absoluteTimeToTime(abs float64) time.Time {
	if abs == 0 || math.IsNaN(abs) {
		return time.Time{}
	}

	const cfAbsoluteReferenceDate = 978307200 // 2001-01-01 UTC as unix seconds

	seconds := int64(abs)
	nanos := int64((abs - float64(seconds)) * float64(time.Second))

	return time.Unix(cfAbsoluteReferenceDate+seconds, nanos).UTC()
}

func durationBetween(start, stop float64) time.Duration {
	if start == 0 || stop == 0 || stop < start {
		return 0
	}

	return time.Duration((stop - start) * float64(time.Second))
}
