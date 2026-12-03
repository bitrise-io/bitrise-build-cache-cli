package buildanalyzer

import (
	"cmp"
	"compress/gzip"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// ReadReport decompresses a .xcactivitylog and returns a Report with one
// Task per IDEActivityLogCommandInvocationSection found in the log.
func ReadReport(path string) (Report, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Report{}, fmt.Errorf("open xcactivitylog: %w", err)
		}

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
// derivedData and returns the newest by mtime. Empty string + no error when
// the directory holds no such file (callers decide whether that's fatal).
func MostRecentActivityLog(derivedData string) (string, error) {
	dir := derivedData + "/Logs/Build"

	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", dir, err)
	}

	type candidate struct {
		path  string
		mtime time.Time
	}

	cands := make([]candidate, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if !strings.HasSuffix(e.Name(), ".xcactivitylog") {
			continue
		}

		info, err := e.Info()
		if err != nil {
			continue
		}

		cands = append(cands, candidate{path: dir + "/" + e.Name(), mtime: info.ModTime()})
	}

	if len(cands) == 0 {
		return "", nil
	}

	sort.Slice(cands, func(i, j int) bool { return cands[i].mtime.After(cands[j].mtime) })

	return cands[0].path, nil
}

// Private — SLF parse

// commandInvocationClass is the one class name whose instances become
// Tasks. Other sections (Preparation, BuildOperation, Target
// dependency graph) are structurally the same SLF layout but carry no
// executed-task payload — their commandDetail is a label, not a cmdline.
const commandInvocationClass = "IDEActivityLogCommandInvocationSection"

// buildSectionClass and commandLineBuildLogClass carry a title and
// start/stop timestamps; xcodebuild writes its top-level section as the latter.
const (
	buildSectionClass        = "IDEActivityLogSection"
	commandLineBuildLogClass = "IDECommandLineBuildLog"
)

// createBuildDescriptionDetail is the commandDetailDesc of the section whose
// xcbuildSignature names the build description the build ran with.
const createBuildDescriptionDetail = "CreateBuildDescription"

// parseReport walks the SLF token stream once. Section fields vary in count
// (attachments and nested messages are variable-length lists), so instead of
// consuming a fixed window per class, the walker buffers tokens between
// consecutive section openers (classRef to IDEActivityLogSection,
// IDECommandLineBuildLog or IDEActivityLogCommandInvocationSection).
// Attachments and diagnostics are classRef to OTHER classes; those are not
// section boundaries and get swallowed into the current buffer, where the
// longest string still surfaces as commandDetail.
func parseReport(body []byte) (Report, error) {
	rd, err := newSLFReader(body)
	if err != nil {
		return Report{}, err
	}

	st := &parseState{pool: []string{""}}

	for !rd.atEOF() {
		tok, err := rd.next()
		if err != nil {
			if errors.Is(err, errEOF) {
				break
			}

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
		// Nil / out-of-range ref — treat as a plain nil field inside the
		// current section.
		if s.haveOpen {
			s.fields = append(s.fields, token{kind: tokenNil})
		}
	case s.pool[idx] == commandInvocationClass || s.pool[idx] == buildSectionClass || s.pool[idx] == commandLineBuildLogClass:
		s.flush()
		s.inBuildDescription = false
		s.haveOpen = true
		s.isCommand = s.pool[idx] == commandInvocationClass
	default:
		// Attachment or diagnostic — not a section boundary. The field
		// tokens that follow still belong to the enclosing section; we skip
		// the ref itself but keep collecting.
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

// taskFromFields pulls the Task payload out of a buffered field window. The
// window may include tokens from nested attachments; the lift is heuristic
// (first-string→title, second→signature, first-double→started, …).
func taskFromFields(fields []token) (Task, bool) {
	var (
		strs    []string
		doubles []float64
	)

	for _, tok := range fields {
		switch tok.kind {
		case tokenString:
			strs = append(strs, tok.strVal)
		case tokenDouble:
			doubles = append(doubles, tok.floatVal)
		case tokenInt, tokenNil, tokenListHeader, tokenClassName, tokenClassRef, tokenJSONAttachment:
			// irrelevant for the lift
		}
	}

	if len(strs) < 2 || len(doubles) < 2 {
		return Task{}, false
	}

	// strs[0] = domainType, strs[1] = title, strs[2] = signature. When the
	// section omits domainType (seen on top-level only), fall back to the
	// earliest string.
	signature := strs[1]
	if len(strs) >= 3 {
		signature = strs[2]
	}

	started := doubles[0]
	stopped := doubles[1]

	var commandDetail string
	for _, s := range strs {
		if len(s) > len(commandDetail) {
			commandDetail = s
		}
	}

	return Task{
		Key:       signature,
		Target:    extractTarget(signature),
		Tool:      extractTool(signature),
		StartedAt: absoluteTimeToTime(started),
		Duration:  durationBetween(started, stopped),
		Errors:    extractErrors(commandDetail),
		Ran:       true,
	}, true
}

// metaFromFields pulls the BuildMeta payload out of a build section —
// identical shape as taskFromFields but only the title + bracketing
// timestamps matter.
func metaFromFields(fields []token) (BuildMeta, bool) {
	var (
		strs    []string
		doubles []float64
	)

	for _, tok := range fields {
		switch tok.kind {
		case tokenString:
			strs = append(strs, tok.strVal)
		case tokenDouble:
			doubles = append(doubles, tok.floatVal)
		case tokenInt, tokenNil, tokenListHeader, tokenClassName, tokenClassRef, tokenJSONAttachment:
			// irrelevant for the lift
		}
	}

	if len(strs) < 2 || len(doubles) < 2 {
		return BuildMeta{}, false
	}

	return BuildMeta{
		Title:      strs[1],
		StartedAt:  absoluteTimeToTime(doubles[0]),
		FinishedAt: absoluteTimeToTime(doubles[1]),
		Duration:   durationBetween(doubles[0], doubles[1]),
	}, true
}

// Private — field helpers

// targetFromSignatureRegexp pulls the target name out of signatures shaped
// like `Ld /path/Foo.app/Foo normal arm64 (in target 'Foo' from project 'Foo')`.
//
//nolint:gochecknoglobals // compiled once, read-only
var targetFromSignatureRegexp = regexp.MustCompile(`in target '([^']+)'`)

func extractTarget(signature string) string {
	if m := targetFromSignatureRegexp.FindStringSubmatch(signature); m != nil {
		return m[1]
	}

	return ""
}

// extractTool returns the first whitespace-delimited token of the signature.
// For cache-aware signatures (`Ld /path normal arm64 ...`) this is the tool
// label llbuild uses. Compute/discovery sections return the whole short
// label, which is still useful as a tool hint.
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

// extractErrors pulls `error:` lines out of a commandDetail blob. Xcode
// embeds compiler stderr verbatim in the emittedOutputText field, which the
// longest-string heuristic collapses into commandDetail.
func extractErrors(blob string) []string {
	if blob == "" {
		return nil
	}

	var out []string
	for line := range strings.SplitSeq(blob, "\n") {
		line = strings.TrimSpace(line)
		if strings.Contains(line, "error:") {
			out = append(out, line)
		}
	}

	if len(out) == 0 {
		return nil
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
