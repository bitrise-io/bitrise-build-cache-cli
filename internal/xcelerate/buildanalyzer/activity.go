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
	"sort"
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

// JoinManifest extends report in place with manifest-sourced data:
//   - matches each ran Task to a planned Command (by signature when both
//     carry one, else by description string normalized the same way) and
//     stamps Planned=true + overrides Tool + fills Inputs/Outputs/Args.
//   - appends a synthetic Task (Ran=false, Planned=true) for every Command
//     that had no activity-log section.
//   - derives Dependency edges from the manifest's input/output file-path
//     join: when Command A outputs file F and Command B inputs F, emit
//     Dependency{From: A.Key, To: B.Key} — using the priority-stripped key
//     on both ends so the edge strings read cleanly.
//
// Commands with no description are orchestration artifacts (phony,
// stale-file-removal, create-build-directory …) that never produce an
// activity-log section; they're skipped entirely so the DAG stays readable.
func JoinManifest(report *Report, manifest Manifest) {
	// Index Commands by description + signature. Each commandEntry carries
	// BOTH the stripped key (used for Report-side identity + edges) and the
	// original manifestKey (used for the matched-set bookkeeping), so a
	// re-run on the same report stays idempotent and dependency emission
	// uses the clean string.

	bySignature := make(map[string]commandEntry, len(manifest.Commands))
	byDescription := make(map[string]commandEntry, len(manifest.Commands))
	// swiftDriverCompilations: target name -> entry for the top-level
	// `SwiftDriver Compilation <target> normal <arch>` command. Activity-log
	// sub-events emitted by the swift driver (SwiftCompile per-file,
	// SwiftEmitModule, SwiftDriverJobDiscovery) have no separate manifest
	// entry but belong to this parent — we attribute them so the TOP-N
	// slowest list isn't dominated by unjoined "ran but not planned" rows.
	swiftDriverCompilations := make(map[string]commandEntry)

	for key, cmd := range manifest.Commands {
		if cmd.Description == "" {
			continue
		}

		stripped, priority := stripPriorityPrefix(key)
		entry := commandEntry{
			strippedKey: stripped,
			manifestKey: key,
			priority:    priority,
			cmd:         cmd,
		}
		if cmd.Signature != "" {
			putFirst(bySignature, cmd.Signature, entry)
		}
		putFirst(byDescription, normalizeMatchKey(cmd.Description), entry)

		if target := extractSwiftDriverCompilationTarget(cmd.Description); target != "" {
			putFirst(swiftDriverCompilations, target, entry)
			if variantArch := swiftVariantArch(strings.TrimPrefix(cmd.Description, "SwiftDriver Compilation "+target)); variantArch != "" {
				putFirst(swiftDriverCompilations, target+" "+variantArch, entry)
			}
		}
	}

	matched := make(map[string]struct{}, len(manifest.Commands))
	// A driver's file lists go on one task only: its own row, else its first sub-event.
	var subEvents []int

	for i := range report.Tasks {
		task := &report.Tasks[i]

		hit, own := matchCommand(task.Key, bySignature, byDescription)
		if !own {
			var ok bool
			if hit, ok = matchSwiftDriver(task.Key, swiftDriverCompilations); !ok {
				continue
			}
		}

		task.Planned = true
		task.ManifestKey = hit.manifestKey
		task.Priority = hit.priority
		task.Tool = hit.cmd.Tool

		if !own {
			subEvents = append(subEvents, i)

			continue
		}

		matched[hit.manifestKey] = struct{}{}
		task.Inputs = hit.cmd.Inputs
		task.Outputs = hit.cmd.Outputs
		task.Args = hit.cmd.Args
	}

	for _, i := range subEvents {
		task := &report.Tasks[i]
		if _, done := matched[task.ManifestKey]; done {
			continue
		}

		matched[task.ManifestKey] = struct{}{}
		cmd := manifest.Commands[task.ManifestKey]
		task.Inputs, task.Outputs, task.Args = cmd.Inputs, cmd.Outputs, cmd.Args
	}

	// Append planned-only Tasks so the dot renderer can render them greyed-out.
	// Walk commands in sorted key order for a stable append sequence.
	unmatchedKeys := make([]string, 0, len(manifest.Commands))
	for key, cmd := range manifest.Commands {
		if cmd.Description == "" {
			continue
		}
		if _, hit := matched[key]; hit {
			continue
		}

		unmatchedKeys = append(unmatchedKeys, key)
	}
	sort.Strings(unmatchedKeys)

	for _, key := range unmatchedKeys {
		cmd := manifest.Commands[key]
		stripped, priority := stripPriorityPrefix(key)
		report.Tasks = append(report.Tasks, Task{
			Key:         stripped,
			ManifestKey: key,
			Priority:    priority,
			Tool:        cmd.Tool,
			Target:      extractTarget(cmd.Description),
			Planned:     true,
			Ran:         false,
			Inputs:      cmd.Inputs,
			Outputs:     cmd.Outputs,
			Args:        cmd.Args,
		})
	}

	report.Dependencies = deriveDependencies(manifest)
}

// matchCommand finds the Command a Task.Key is the row of: by signature, else by normalized description.
func matchCommand(taskKey string, bySignature, byDescription map[string]commandEntry) (commandEntry, bool) {
	if entry, found := bySignature[taskKey]; found {
		return entry, true
	}

	entry, found := byDescription[normalizeMatchKey(stripInTargetSuffix(taskKey))]

	return entry, found
}

// matchSwiftDriver attributes a swift-driver sub-event row to its target's `SwiftDriver Compilation`, preferring its own arch's.
func matchSwiftDriver(taskKey string, swiftDrivers map[string]commandEntry) (commandEntry, bool) {
	target := extractSwiftSubEventTarget(taskKey)
	if target == "" {
		return commandEntry{}, false
	}

	_, rest, _ := strings.Cut(taskKey, " ")
	if entry, found := swiftDrivers[target+" "+swiftVariantArch(rest)]; found {
		return entry, true
	}

	entry, found := swiftDrivers[target]

	return entry, found
}

// putFirst keeps the lowest manifest key per index key, so a collision resolves the same way every run.
func putFirst(index map[string]commandEntry, key string, entry commandEntry) {
	if prev, ok := index[key]; ok && prev.manifestKey < entry.manifestKey {
		return
	}

	index[key] = entry
}

// swiftVariantArch returns the leading `<variant> <arch>` pair, as in `normal arm64 …`.
func swiftVariantArch(s string) string {
	fields := strings.Fields(s)
	if len(fields) < 2 {
		return ""
	}

	return fields[0] + " " + fields[1]
}

// commandEntry mirrors JoinManifest's inner type; exported at package scope
// so matchCommand can take it as a parameter.
type commandEntry struct {
	strippedKey string
	manifestKey string
	priority    int
	cmd         ManifestCommand
}

// deriveDependencies walks the manifest commands and emits one edge per
// input/output file-path join. Orchestration commands (empty description) are
// skipped on both sides so the DAG surfaces real tasks only. Edge endpoints
// carry the priority-stripped key form to match Task.Key.
func deriveDependencies(manifest Manifest) []Dependency {
	// Index: file path -> list of stripped command keys that produce it.
	producers := make(map[string][]string, len(manifest.Commands))

	for key, cmd := range manifest.Commands {
		if cmd.Description == "" {
			continue
		}

		stripped, _ := stripPriorityPrefix(key)
		for _, out := range cmd.Outputs {
			producers[out] = append(producers[out], stripped)
		}
	}

	seen := make(map[string]struct{}, len(manifest.Commands))
	deps := make([]Dependency, 0, len(manifest.Commands))

	for consumerKey, cmd := range manifest.Commands {
		if cmd.Description == "" {
			continue
		}

		strippedConsumer, _ := stripPriorityPrefix(consumerKey)
		for _, in := range cmd.Inputs {
			for _, producerKey := range producers[in] {
				if producerKey == strippedConsumer {
					continue
				}

				edgeID := producerKey + "\x00" + strippedConsumer
				if _, dup := seen[edgeID]; dup {
					continue
				}
				seen[edgeID] = struct{}{}

				deps = append(deps, Dependency{From: producerKey, To: strippedConsumer})
			}
		}
	}

	sort.Slice(deps, func(i, j int) bool {
		if deps[i].From != deps[j].From {
			return deps[i].From < deps[j].From
		}

		return deps[i].To < deps[j].To
	})

	return deps
}

// stripInTargetSuffix peels off ` (in target 'X' from project 'Y')` and any
// trailing whitespace. Activity-log signatures always carry the target
// clause; manifest descriptions never do, so the stripped form is the lowest
// common denominator for description matching.
func stripInTargetSuffix(key string) string {
	// Strip the trailing (in target '…' from project '…') clause — one
	// predictable suffix, cheaper to find by substring than regex.
	if idx := strings.Index(key, " (in target '"); idx > 0 {
		key = key[:idx]
	}

	return key
}

// normalizeMatchKey normalizes a string so activity-log signatures and
// manifest descriptions compare equal regardless of Xcode's whitespace
// encoding. Applied to BOTH sides of the join. Current fold-ins, observed on
// Xcode 26.x MinimalApp:
//   - `\ ` (backslash-space) -> ` `. Activity-log signatures escape embedded
//     spaces in SwiftDriver / SwiftEmitModule entries; manifest descriptions
//     don't.
//   - runs of ASCII whitespace -> a single space. Keeps the match tolerant
//     to future drift (e.g. tabs inserted by a tool version bump).
//   - leading/trailing whitespace trimmed.
//
// The normalization is intentionally cheap — one pass, no regex compile —
// because JoinManifest calls it per-command and per-task.
func normalizeMatchKey(s string) string {
	s = strings.ReplaceAll(s, `\ `, " ")

	var b strings.Builder
	b.Grow(len(s))

	lastSpace := false
	for i := range len(s) {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			if !lastSpace && b.Len() > 0 {
				b.WriteByte(' ')
			}
			lastSpace = true

			continue
		}
		lastSpace = false
		b.WriteByte(c)
	}

	out := b.String()
	if len(out) > 0 && out[len(out)-1] == ' ' {
		out = out[:len(out)-1]
	}

	return out
}

// stripPriorityPrefix peels the llbuild `P<N>:<scope>:<config>:` prefix off
// a manifest command key, returning the bare description tail plus the
// numeric priority. The prefix encodes two fields after the priority:
//
//   - Top-level commands have both empty: `P0:::<desc>` — three consecutive
//     colons after `P<N>`.
//   - Target-scoped commands carry `target-<guid>:<config>`:
//     `P2:target-X:Debug:<desc>` — two colons, non-empty fields in between.
//
// So the strip rule is uniform: drop exactly two more colon-terminated
// fields after the priority colon. The returned priority is 0 when the
// prefix is missing or malformed — virtual nodes like `<all>` and
// `<target-…>` fall into that bucket, and the whole key passes through.
func stripPriorityPrefix(key string) (string, int) {
	if len(key) < 2 || key[0] != 'P' {
		return key, 0
	}

	// Scan digits after 'P'.
	i := 1
	for i < len(key) && key[i] >= '0' && key[i] <= '9' {
		i++
	}
	if i == 1 || i >= len(key) || key[i] != ':' {
		return key, 0
	}

	priority := 0
	for j := 1; j < i; j++ {
		priority = priority*10 + int(key[j]-'0')
	}

	// Walk past the two scope fields: find the next two colons.
	rest := key[i+1:]
	for range 2 {
		colon := strings.IndexByte(rest, ':')
		if colon < 0 {
			return key, 0
		}
		rest = rest[colon+1:]
	}

	return rest, priority
}

// extractSwiftDriverCompilationTarget returns the target name encoded in a
// manifest description of the form `SwiftDriver Compilation <target>
// normal <arch> com.apple.xcode.tools.swift.compiler`. Empty when the
// description is not a swift-driver compilation entry.
//
// Used by JoinManifest to build a target-indexed table of swift-driver
// commands, so the activity log's sub-event rows can attach back to their
// parent.
func extractSwiftDriverCompilationTarget(description string) string {
	const prefix = "SwiftDriver Compilation "
	if !strings.HasPrefix(description, prefix) {
		return ""
	}

	rest := description[len(prefix):]

	// Skip an optional "Requirements " token — SwiftDriver also emits a
	// `SwiftDriver Compilation Requirements <target> ...` command whose
	// activity-log sub-events we do NOT want to attribute to the main
	// compilation (they have their own driver entry already matched by
	// description).
	if strings.HasPrefix(rest, "Requirements ") {
		return ""
	}

	// `<target> normal <arch> ...` — target is the first whitespace-delimited
	// token.
	if idx := strings.IndexByte(rest, ' '); idx > 0 {
		return rest[:idx]
	}

	return rest
}

// extractSwiftSubEventTarget returns the target name encoded in an
// activity-log task key for a swift-driver sub-event (SwiftCompile,
// SwiftEmitModule, SwiftDriverJobDiscovery). These rows have no separate
// manifest entry — the swift driver emits them internally — so the join
// attributes them to the parent `SwiftDriver Compilation <target> ...`
// command via the target name lifted from the `in target '…'` suffix.
// Empty when the key is not a swift sub-event or omits the suffix.
func extractSwiftSubEventTarget(taskKey string) string {
	switch {
	case strings.HasPrefix(taskKey, "SwiftCompile "),
		strings.HasPrefix(taskKey, "SwiftEmitModule "),
		strings.HasPrefix(taskKey, "SwiftDriverJobDiscovery "):
		return extractTarget(taskKey)
	default:
		return ""
	}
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
