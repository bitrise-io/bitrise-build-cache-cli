package buildanalyzer

import (
	"cmp"
	"compress/gzip"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
)

// ReadReport decompresses a .xcactivitylog and returns a Report with one
// Task per IDEActivityLogCommandInvocationSection found in the log.
func ReadReport(path string) (Report, error) {
	f, err := os.Open(path)
	if err != nil {
		return Report{}, fmt.Errorf("open xcactivitylog: %w", err)
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return Report{}, fmt.Errorf("gzip reader: %w", err)
	}
	defer gz.Close()

	// SLF payloads carry multi-MB rows; ReadAll matches internal/xcactivitylog.
	body, err := io.ReadAll(gz)
	if err != nil {
		return Report{}, fmt.Errorf("read xcactivitylog body: %w", err)
	}

	return parseReport(body)
}

// MostRecentActivityLog walks DerivedData/Logs/Build/*.xcactivitylog under
// derivedData and returns the newest by mtime, the first by name on a tie.
// Empty string + no error when the directory holds no such file (callers
// decide whether that's fatal).
func MostRecentActivityLog(derivedData string) (string, error) {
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

// commandInvocationClass is the one section class whose instances become Tasks.
const commandInvocationClass = "IDEActivityLogCommandInvocationSection"

// Non-command section classes are BuildMeta candidates; xcodebuild writes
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

// parseReport walks the SLF token stream once. Section fields vary in count
// (attachments and nested messages are variable-length lists), so instead of
// consuming a fixed window per class, the walker buffers tokens between
// consecutive section openers (classRefs to a section class).
// Attachments and diagnostics are classRef to OTHER classes; those are not
// section boundaries and get swallowed into the current buffer.
func parseReport(body []byte) (Report, error) {
	rd, err := newSLFReader(body)
	if err != nil {
		return Report{}, err
	}

	st := &parseState{pool: []string{""}}

	for !rd.atEOF() {
		tok, err := rd.next()
		if err != nil {
			return Report{}, err
		}

		st.consume(tok)
	}
	st.flush()

	build := pickPrimaryBuild(st.metas)
	build.BuildDescriptionHash = st.buildDescriptionFor(build)

	return Report{Build: build, Tasks: st.tasks}, nil
}

// pickPrimaryBuild returns the longest build section, nested ones included
// (the walker is flat); ties keep the first.
func pickPrimaryBuild(metas []BuildMeta) BuildMeta {
	if len(metas) == 0 {
		return BuildMeta{}
	}

	return slices.MaxFunc(metas, func(a, b BuildMeta) int { return cmp.Compare(a.Duration, b.Duration) })
}

// parseState is the walker's working set.
type parseState struct {
	pool []string

	tasks []Task
	metas []BuildMeta

	fields    []token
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

func (s *parseState) consume(tok token) {
	switch tok.kind {
	case tokenClassName:
		s.pool = append(s.pool, tok.strVal)
	case tokenClassRef:
		s.consumeClassRef(tok)
	case tokenInt, tokenString, tokenDouble, tokenNil, tokenListHeader, tokenJSONAttachment:
		if tok.kind == tokenString {
			s.noteBuildDescription(tok.strVal)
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
		if tok.kind == tokenDouble {
			return absoluteTimeToTime(tok.floatVal)
		}
	}

	return time.Time{}
}

// buildDescriptionFor is the first plan named inside build's window; the flat walk can't tell which build a section belongs to.
func (s *parseState) buildDescriptionFor(build BuildMeta) string {
	for _, d := range s.buildDescriptions {
		if !d.at.Before(build.StartedAt) && !d.at.After(build.FinishedAt) {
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
	if err != nil || raw[0] != 0x01 {
		return ""
	}

	for _, b := range raw[1:] {
		if !isHex(b) {
			return ""
		}
	}

	return string(raw[1:])
}

func (s *parseState) consumeClassRef(tok token) {
	idx := int(tok.intVal)
	switch {
	case idx <= 0 || idx >= len(s.pool):
		if s.haveOpen {
			s.fields = append(s.fields, token{kind: tokenNil})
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
		if task, ok := taskFromFields(s.fields); ok {
			s.tasks = append(s.tasks, task)
		}
	} else if m, ok := metaFromFields(s.fields); ok {
		s.metas = append(s.metas, m)
	}

	s.fields = s.fields[:0]
	s.haveOpen = false
	s.isCommand = false
}

// taskFromFields lifts a Task from a section's buffered tokens, which may
// include tokens of nested attachments and messages.
func taskFromFields(fields []token) (Task, bool) {
	h, ok := headerFromFields(fields)
	if !ok {
		return Task{}, false
	}

	return Task{
		Key:       h.signature,
		Target:    extractTarget(h.signature),
		Tool:      extractTool(h.signature),
		StartedAt: absoluteTimeToTime(h.started),
		Duration:  durationBetween(h.started, h.stopped),
		Errors:    extractErrors(bufferedStrings(fields)),
		Ran:       true,
	}, true
}

// metaFromFields lifts a BuildMeta from a build section's buffered tokens.
func metaFromFields(fields []token) (BuildMeta, bool) {
	h, ok := headerFromFields(fields)
	if !ok {
		return BuildMeta{}, false
	}

	return BuildMeta{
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
func headerFromFields(fields []token) (sectionHeader, bool) {
	if len(fields) < 6 || fields[0].kind != tokenInt || fields[4].kind != tokenDouble || fields[5].kind != tokenDouble {
		return sectionHeader{}, false
	}

	// A nil string's strVal is empty.
	for _, tok := range fields[1:4] {
		if tok.kind != tokenString && tok.kind != tokenNil {
			return sectionHeader{}, false
		}
	}

	return sectionHeader{
		title:     fields[2].strVal,
		signature: fields[3].strVal,
		started:   fields[4].floatVal,
		stopped:   fields[5].floatVal,
	}, true
}

func bufferedStrings(fields []token) []string {
	var strs []string
	for _, tok := range fields {
		if tok.kind == tokenString {
			strs = append(strs, tok.strVal)
		}
	}

	return strs
}

// targetFromSignatureRegexp pulls the target name out of signatures shaped
// like `Ld /path/Foo.app/Foo normal (in target 'Foo' from project 'Foo')`.
//
//nolint:gochecknoglobals // compiled once, read-only
var targetFromSignatureRegexp = regexp.MustCompile(`in target '([^']+)'`)

func extractTarget(signature string) string {
	if m := targetFromSignatureRegexp.FindStringSubmatch(signature); m != nil {
		return m[1]
	}

	return ""
}

// extractTool returns the signature's first word (`Ld`, `SwiftCompile`, …).
func extractTool(signature string) string {
	sig := strings.TrimSpace(signature)
	if sig == "" {
		return ""
	}

	if i := strings.IndexAny(sig, " \t"); i > 0 {
		return sig[:i]
	}

	return sig
}

// extractErrors pulls the distinct `error:` lines out of a section's strings;
// Xcode separates emitted output lines with `\r`.
func extractErrors(strs []string) []string {
	var out []string
	for _, s := range strs {
		if !strings.Contains(s, "error:") {
			continue
		}

		for _, line := range strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == '\r' }) {
			line = strings.TrimSpace(line)
			if strings.Contains(line, "error:") && !slices.Contains(out, line) {
				// Clone so a kept line doesn't pin the whole, possibly multi-MB, section string.
				out = append(out, strings.Clone(line))
			}
		}
	}

	return out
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
