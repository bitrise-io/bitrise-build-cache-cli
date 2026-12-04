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
	"strconv"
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

// JoinManifest extends report in place: it matches each ran Task to the
// Command of its normalized description and target, sets Planned=true and
// fills Inputs/Outputs/Args; appends a synthetic Task (Ran=false,
// Planned=true) for every Command that had no activity-log section; and
// derives Dependency edges from the Commands' input/output file paths.
// Commands with no description (phony, Gate included, and stale-file-removal)
// are skipped.
//
// report.Tasks must be in ReadReport's order: a file-less SwiftCompile row's
// driver is read off the row before it.
func JoinManifest(report *Report, manifest Manifest) {
	entries := describedCommands(manifest)

	byDescription := make(map[string][]commandEntry, len(entries))
	// Swift sub-event rows have no command of their own and attach to their target's driver.
	swiftDrivers := make(map[swiftDriver]commandEntry)

	for _, entry := range entries {
		desc := normalizeMatchKey(entry.cmd.Description)
		byDescription[desc] = append(byDescription[desc], entry)

		if driver, ok := parseSwiftDriver(entry.cmd); ok {
			// entries is sorted, so a collision keeps the lowest key every run.
			if _, taken := swiftDrivers[driver]; !taken {
				swiftDrivers[driver] = entry
			}
		}
	}

	// rows maps a manifest key to the index of the row that represents its Command.
	rows := make(map[string]int, len(entries))
	// A driver's file lists go on one task only: its own row, else its first sub-event.
	var subEvents []int

	for i := range report.Tasks {
		task := &report.Tasks[i]

		hit, own := pickCommand(byDescription[normalizeMatchKey(stripInTargetSuffix(task.Key))], extractTarget(task.Key), rows)
		if !own {
			var ok bool
			if hit, ok = matchSwiftDriver(report.Tasks, i, swiftDrivers); !ok {
				continue
			}
		}

		task.Planned = true
		task.ManifestKey = hit.manifestKey
		task.Priority = hit.priority

		if !own {
			subEvents = append(subEvents, i)

			continue
		}

		rows[hit.manifestKey] = i
		task.Inputs = hit.cmd.Inputs
		task.Outputs = hit.cmd.Outputs
		task.Args = hit.cmd.Args
	}

	for _, i := range subEvents {
		task := &report.Tasks[i]
		if _, done := rows[task.ManifestKey]; done {
			continue
		}

		rows[task.ManifestKey] = i
		cmd := manifest.Commands[task.ManifestKey]
		task.Inputs, task.Outputs, task.Args = cmd.Inputs, cmd.Outputs, cmd.Args
	}

	var ran, plannedOnly []commandEntry
	for _, entry := range entries {
		if _, done := rows[entry.manifestKey]; done {
			ran = append(ran, entry)
		} else {
			plannedOnly = append(plannedOnly, entry)
		}
	}

	// taskKeys maps a manifest key to the Task.Key that represents its Command.
	taskKeys := make(map[string]string, len(entries))
	rowKey := func(entry commandEntry) string { return report.Tasks[rows[entry.manifestKey]].Key }

	// Rows representing no Command keep their keys, so an edge's end must avoid them too.
	for i, key := range uniqueTaskKeys(ran, rowKey, nonRepresentingRows(report.Tasks, rows)) {
		taskKeys[ran[i].manifestKey] = key
		report.Tasks[rows[ran[i].manifestKey]].Key = key
	}

	for i, key := range uniqueTaskKeys(plannedOnly, plannedTaskKey, report.Tasks) {
		entry := plannedOnly[i]
		taskKeys[entry.manifestKey] = key
		report.Tasks = append(report.Tasks, Task{
			Key:         key,
			ManifestKey: entry.manifestKey,
			Priority:    entry.priority,
			Tool:        extractTool(entry.cmd.Description),
			Target:      entry.target,
			Planned:     true,
			Ran:         false,
			Inputs:      entry.cmd.Inputs,
			Outputs:     entry.cmd.Outputs,
			Args:        entry.cmd.Args,
		})
	}

	report.Dependencies = deriveDependencies(entries, taskKeys)
}

// Private — manifest join

// describedCommands lists the Commands that carry a description, sorted by
// key since map order would shuffle the planned-only Tasks between runs.
func describedCommands(manifest Manifest) []commandEntry {
	entries := make([]commandEntry, 0, len(manifest.Commands))
	for key, cmd := range manifest.Commands {
		if cmd.Description == "" {
			continue
		}

		priority, target := parseManifestKey(key)
		entries = append(entries, commandEntry{
			manifestKey: key,
			target:      target,
			priority:    priority,
			cmd:         cmd,
		})
	}

	slices.SortFunc(entries, func(a, b commandEntry) int { return strings.Compare(a.manifestKey, b.manifestKey) })

	return entries
}

// pickCommand returns the first of cands no earlier row matched whose target
// is the row's, an empty target on either side matching any; false when there
// is none.
func pickCommand(cands []commandEntry, target string, matched map[string]int) (commandEntry, bool) {
	for _, c := range cands {
		if c.target != target && c.target != "" && target != "" {
			continue
		}

		if _, done := matched[c.manifestKey]; !done {
			return c, true
		}
	}

	return commandEntry{}, false
}

// matchSwiftDriver attributes the swift-driver sub-event row tasks[i] to its
// target's driver for its arch: `SwiftDriver Compilation Requirements` for the
// emit-module job's rows, `SwiftDriver Compilation` for the rest.
func matchSwiftDriver(tasks []Task, i int, swiftDrivers map[swiftDriver]commandEntry) (commandEntry, bool) {
	action, driver, rest := splitSwiftSubEvent(tasks[i].Key)

	switch action {
	case "":
		return commandEntry{}, false
	case swiftEmitModuleAction:
		driver.requirements = true
	case swiftJobDiscoveryAction:
		driver.requirements = strings.HasPrefix(rest, driver.variantArch+" Emitting module for ")
	case swiftCompileAction:
		// A file-less row is a section the log nests in the job row right before it.
		if rest == driver.variantArch && i > 0 {
			prevAction, prevDriver, _ := splitSwiftSubEvent(tasks[i-1].Key)
			driver.requirements = prevAction == swiftEmitModuleAction && prevDriver == driver
		}
	}

	entry, found := swiftDrivers[driver]

	return entry, found
}

const (
	swiftCompileAction      = "SwiftCompile"
	swiftEmitModuleAction   = "SwiftEmitModule"
	swiftJobDiscoveryAction = "SwiftDriverJobDiscovery"
)

const swiftRequirementsDriverTool = "swift-driver-compilation-requirement"

// swiftDriver names a target's swift driver command for one `<variant> <arch>`.
type swiftDriver struct {
	target, variantArch string
	requirements        bool
}

// swiftVariantArch returns the leading `<variant> <arch>` pair, as in `normal arm64 …`.
func swiftVariantArch(s string) string {
	fields := strings.Fields(s)
	if len(fields) < 2 {
		return ""
	}

	return fields[0] + " " + fields[1]
}

// commandEntry is a described Command with what its manifest key encodes.
type commandEntry struct {
	manifestKey string
	target      string
	priority    int
	cmd         ManifestCommand
}

// deriveDependencies emits one edge per file a Command outputs and another
// inputs, naming each Command by its Task.Key in taskKeys.
func deriveDependencies(entries []commandEntry, taskKeys map[string]string) []Dependency {
	producers := make(map[string][]string, len(entries))
	for _, e := range entries {
		for _, out := range e.cmd.Outputs {
			producers[out] = append(producers[out], taskKeys[e.manifestKey])
		}
	}

	seen := make(map[Dependency]struct{}, len(entries))
	deps := make([]Dependency, 0, len(entries))

	for _, e := range entries {
		to := taskKeys[e.manifestKey]
		for _, in := range e.cmd.Inputs {
			for _, from := range producers[in] {
				dep := Dependency{From: from, To: to}
				if _, dup := seen[dep]; dup || from == to {
					continue
				}
				seen[dep] = struct{}{}

				deps = append(deps, dep)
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

// stripInTargetSuffix peels off the ` (in target 'X' from project 'Y')`
// clause log signatures add and manifest descriptions lack.
func stripInTargetSuffix(key string) string {
	if idx := strings.Index(key, " (in target '"); idx > 0 {
		key = key[:idx]
	}

	return key
}

// normalizeMatchKey drops the backslash of every `\X` escape, which log
// signatures add and manifest descriptions lack, collapses whitespace runs to
// one space and trims; both sides of the join go through it.
func normalizeMatchKey(s string) string {
	var b strings.Builder
	b.Grow(len(s))

	pendingSpace := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' && i+1 < len(s) {
			i++
			c = s[i]
		}

		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			pendingSpace = b.Len() > 0

			continue
		}

		if pendingSpace {
			b.WriteByte(' ')
			pendingSpace = false
		}
		b.WriteByte(c)
	}

	return b.String()
}

// uniqueTaskKeys names each of entries by name, or by its full manifest key
// where another of entries, or a Task in taken, takes that name too: one
// target built for several SDKs, same-named targets of two projects, a
// package's product and target of one name.
func uniqueTaskKeys(entries []commandEntry, name func(commandEntry) string, taken []Task) []string {
	count := make(map[string]int, len(taken)+len(entries))
	for _, task := range taken {
		count[task.Key] = 1
	}

	keys := make([]string, len(entries))
	for i, entry := range entries {
		keys[i] = name(entry)
		count[keys[i]]++
	}

	for i, entry := range entries {
		if count[keys[i]] > 1 {
			keys[i] = entry.manifestKey
		}
	}

	return keys
}

// nonRepresentingRows returns the tasks that represent no Command in rows.
func nonRepresentingRows(tasks []Task, rows map[string]int) []Task {
	represents := make([]bool, len(tasks))
	for _, i := range rows {
		represents[i] = true
	}

	var others []Task
	for i, task := range tasks {
		if !represents[i] {
			others = append(others, task)
		}
	}

	return others
}

func plannedTaskKey(entry commandEntry) string {
	switch {
	case !strings.HasSuffix(entry.manifestKey, ":"+entry.cmd.Description):
		return entry.manifestKey
	case entry.target == "":
		return entry.cmd.Description
	default:
		return entry.cmd.Description + " (in target '" + entry.target + "')"
	}
}

// manifestKeyRegexp reads the priority and, when target-scoped, the target
// name off `P<N>:target-<name>-<guid>-…`; guid is 64 hex, or
// `PACKAGE-<KIND>:<name>` on a Swift package's target.
//
//nolint:gochecknoglobals // compiled once, read-only
var manifestKeyRegexp = regexp.MustCompile(`^P(\d+):(?:target-(.+?)-(?:[0-9a-f]{64}|PACKAGE-[A-Z]+:))?`)

func parseManifestKey(key string) (int, string) {
	m := manifestKeyRegexp.FindStringSubmatch(key)
	if m == nil {
		return 0, ""
	}

	priority, err := strconv.Atoi(m[1])
	if err != nil {
		priority = 0
	}

	return priority, m[2]
}

// parseSwiftDriver reads `SwiftDriver Compilation [Requirements ]<target>
// <variant> <arch> <compiler>`, whose target may hold spaces; false when cmd
// is no such command. The tool label, not the description, tells the
// Requirements driver apart, since a target's name may start with `Requirements `.
func parseSwiftDriver(cmd ManifestCommand) (swiftDriver, bool) {
	rest, ok := strings.CutPrefix(cmd.Description, "SwiftDriver Compilation ")
	if !ok {
		return swiftDriver{}, false
	}

	requirements := cmd.Tool == swiftRequirementsDriverTool
	if requirements {
		rest = strings.TrimPrefix(rest, "Requirements ")
	}

	cut := len(rest)
	for range 3 {
		if cut = strings.LastIndexByte(rest[:cut], ' '); cut <= 0 {
			return swiftDriver{}, false
		}
	}

	return swiftDriver{target: rest[:cut], variantArch: swiftVariantArch(rest[cut+1:]), requirements: requirements}, true
}

// splitSwiftSubEvent splits a swift-driver sub-event row's key into its
// action, its target's `SwiftDriver Compilation`, and the normalized rest of
// its description; empty for any other row.
func splitSwiftSubEvent(taskKey string) (string, swiftDriver, string) {
	action, rest, _ := strings.Cut(stripInTargetSuffix(taskKey), " ")

	switch action {
	case swiftCompileAction, swiftEmitModuleAction, swiftJobDiscoveryAction:
		if target := extractTarget(taskKey); target != "" {
			rest = normalizeMatchKey(rest)

			return action, swiftDriver{target: target, variantArch: swiftVariantArch(rest)}, rest
		}
	}

	return "", swiftDriver{}, ""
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

// buildDescriptionHashLen is the length of the lowercase hex Xcode names a build plan by.
const buildDescriptionHashLen = 32

// decodeBuildDescriptionSignature returns the 32-hex hash from an
// xcbuildSignature that hex-encodes 0x01 followed by that hash, else "".
func decodeBuildDescriptionSignature(str string) string {
	if len(str) != 2*(1+buildDescriptionHashLen) {
		return ""
	}

	raw, err := hex.DecodeString(str)
	if err != nil || raw[0] != 0x01 || !isBuildDescriptionHash(string(raw[1:])) {
		return ""
	}

	return string(raw[1:])
}

func isBuildDescriptionHash(s string) bool {
	if len(s) != buildDescriptionHashLen {
		return false
	}

	for i := range len(s) {
		if !isHex(s[i]) {
			return false
		}
	}

	return true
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

// targetFromSignatureRegexps pull the target name out of a signature's
// `(in target 'Foo' from project 'Foo')` clause, or `(in target 'Foo')` with
// no project; each is anchored on what ends the name, which may hold an
// apostrophe.
//
//nolint:gochecknoglobals // compiled once, read-only
var targetFromSignatureRegexps = []*regexp.Regexp{
	regexp.MustCompile(`in target '(.+?)' from project '`),
	regexp.MustCompile(`in target '(.+?)'\)`),
}

func extractTarget(signature string) string {
	for _, re := range targetFromSignatureRegexps {
		if m := re.FindStringSubmatch(signature); m != nil {
			return m[1]
		}
	}

	return ""
}

// extractTool returns the signature's first word (`Ld`, `SwiftCompile`, …),
// without the backslash a log signature escapes the next space with.
func extractTool(signature string) string {
	sig := strings.TrimSpace(signature)
	if i := strings.IndexAny(sig, " \t"); i > 0 {
		sig = sig[:i]
	}

	return strings.TrimSuffix(sig, `\`)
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
