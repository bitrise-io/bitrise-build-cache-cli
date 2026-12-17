package buildanalyzer

import (
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/buildplan"
)

// JoinManifest extends report in place: it matches each ran Task to the
// Command its llbuild key names, else to the one of its normalized
// description and target, sets Planned=true and
// fills Inputs/Outputs/Args; appends a synthetic Task (Ran=false,
// Planned=true) for every Command that had no activity-log section; and
// derives Dependency edges from the Commands' input/output file paths.
// Commands with no description (phony, Gate included, and stale-file-removal)
// are skipped.
//
// report.Tasks must be in ReadReport's order: a file-less SwiftCompile row's
// driver is read off the row before it.
func JoinManifest(report *Report, manifest buildplan.Manifest) {
	entries := describedCommands(manifest)

	byKey := make(map[string]commandEntry, len(entries))
	byDescription := make(map[string][]commandEntry, len(entries))
	// Swift sub-event rows have no command of their own and attach to their target's driver.
	swiftDrivers := make(swiftDriverIndex)

	for i := range entries {
		entry := &entries[i]
		if driver, ok := parseSwiftDriver(entry.cmd); ok {
			entry.project = driver.project
			entry.scope = keyScope(entry.manifestKey, entry.cmd.Description)
			swiftDrivers.add(driver, *entry)
		}

		byKey[entry.manifestKey] = *entry
		desc := normalizeMatchKey(entry.cmd.Description)
		byDescription[desc] = append(byDescription[desc], *entry)
	}

	j := rowJoin{tasks: report.Tasks, rows: make(map[string]int, len(entries)), matched: make([]bool, len(report.Tasks))}
	j.byLLBuildKey(byKey)
	j.byDescription(byDescription)
	rows, matched := j.rows, j.matched

	// A driver's file lists go on one task only: its own row, else its first sub-event.
	for i := range report.Tasks {
		if matched[i] {
			continue
		}

		hit, ok := matchSwiftDriver(report.Tasks, i, swiftDrivers)
		if !ok {
			continue
		}

		task := &report.Tasks[i]
		task.Planned = true
		task.ManifestKey = hit.manifestKey
		task.Priority = hit.priority

		if _, done := rows[hit.manifestKey]; done {
			continue
		}

		rows[hit.manifestKey] = i
		task.Inputs, task.Outputs, task.Args = hit.cmd.Inputs, hit.cmd.Outputs, hit.cmd.Args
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
	report.taskKeys = taskKeys
}

// Private — manifest join

// rowJoin records which row represents each Command.
type rowJoin struct {
	tasks []Task
	// rows maps a manifest key to the index of the row that represents its Command.
	rows    map[string]int
	matched []bool
}

func (j *rowJoin) join(i int, hit commandEntry) {
	j.matched[i] = true
	j.rows[hit.manifestKey] = i
	task := &j.tasks[i]
	task.Planned = true
	task.ManifestKey = hit.manifestKey
	task.Priority = hit.priority
	task.Inputs, task.Outputs, task.Args = hit.cmd.Inputs, hit.cmd.Outputs, hit.cmd.Args
}

// byLLBuildKey joins each row to the Command its llbuild key names; a second row naming one is a repeat of it, not another Command's row.
func (j *rowJoin) byLLBuildKey(byKey map[string]commandEntry) {
	for i := range j.tasks {
		hit, ok := byKey[j.tasks[i].llbuildKey]
		if _, done := j.rows[hit.manifestKey]; ok {
			j.matched[i] = true
			if !done {
				j.join(i, hit)
			}
		}
	}
}

// byDescription joins the rows left to a Command of their description, of their own target first: untargeted rows match last, so they can't take a command from its own target's row.
func (j *rowJoin) byDescription(byDescription map[string][]commandEntry) {
	for _, match := range []targetMatch{sameTarget, oneUntargeted} {
		for i := range j.tasks {
			if j.matched[i] {
				continue
			}

			key := j.tasks[i].Key
			if hit, ok := pickCommand(byDescription[normalizeMatchKey(stripInTargetSuffix(key))], extractTarget(key), extractProject(key), match, j.rows); ok {
				j.join(i, hit)
			}
		}
	}
}

// describedCommands lists the Commands that carry a description, sorted by
// key since map order would shuffle the planned-only Tasks between runs.
func describedCommands(manifest buildplan.Manifest) []commandEntry {
	entries := make([]commandEntry, 0, len(manifest.Commands))
	for key, cmd := range manifest.Commands {
		if cmd.Description == "" {
			continue
		}

		priority, target := buildplan.ParseKey(key)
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

// targetMatch is how a row's target must relate to its command's.
type targetMatch int

const (
	sameTarget targetMatch = iota
	// oneUntargeted pairs a row and a command of which exactly one has no target.
	oneUntargeted
)

// pickCommand returns, of cands no row has taken whose target relates to the
// row's as match says, the first of the row's project, else the first; false
// when there is none.
func pickCommand(cands []commandEntry, target, project string, match targetMatch, taken map[string]int) (commandEntry, bool) {
	var (
		first commandEntry
		found bool
	)

	for _, c := range cands {
		fits := c.target == target
		if match == oneUntargeted {
			fits = (c.target == "") != (target == "")
		}

		if _, done := taken[c.manifestKey]; !fits || done {
			continue
		}

		// Same-named targets of two projects share their drivers' descriptions.
		if project == "" || c.project == project {
			return c, true
		}

		if !found {
			first, found = c, true
		}
	}

	return first, found
}

// matchSwiftDriver attributes the swift-driver sub-event row tasks[i] to its
// target's driver for its arch: `SwiftDriver Compilation Requirements` for the
// emit-module job's rows, `SwiftDriver Compilation` for the rest, the driver's
// planning row included.
func matchSwiftDriver(tasks []Task, i int, swiftDrivers swiftDriverIndex) (commandEntry, bool) {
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

	driver.scope = tasks[i].scope
	entry, lookup := swiftDrivers.find(driver)
	// A plan with no Requirements driver emits the module in the plain one.
	if lookup == driverMissing && driver.requirements {
		driver.requirements = false
		entry, lookup = swiftDrivers.find(driver)
	}

	return entry, lookup == driverFound
}

const (
	swiftCompileAction      = "SwiftCompile"
	swiftEmitModuleAction   = "SwiftEmitModule"
	swiftJobDiscoveryAction = "SwiftDriverJobDiscovery"
	// swiftPlanningAction starts `SwiftDriver <target> <variant> <arch> <compiler>`,
	// unescaped, unlike the driver's own `SwiftDriver\ Compilation` row.
	swiftPlanningAction = "SwiftDriver"
)

const swiftRequirementsDriverTool = "swift-driver-compilation-requirement"

// swiftDriver names a target's swift driver command for one `<variant> <arch>`,
// and the project and key scope it belongs to, "" when unknown.
type swiftDriver struct {
	target, variantArch, project, scope string
	requirements                        bool
}

// swiftDriverIndex lists each driver slot's Commands, keyed by a swiftDriver
// with no project or scope.
type swiftDriverIndex map[swiftDriver][]commandEntry

type driverLookup int

const (
	driverMissing driverLookup = iota
	driverFound
	driverAmbiguous
)

func (idx swiftDriverIndex) add(driver swiftDriver, entry commandEntry) {
	driver.project, driver.scope = "", ""
	idx[driver] = append(idx[driver], entry)
}

// find returns driver's slot's lone Command, else the single one of its
// scope, else of its project; driverAmbiguous when no single one is.
func (idx swiftDriverIndex) find(driver swiftDriver) (commandEntry, driverLookup) {
	project, scope := driver.project, driver.scope
	driver.project, driver.scope = "", ""
	cands := idx[driver]

	switch len(cands) {
	case 0:
		return commandEntry{}, driverMissing
	case 1:
		// A lone driver is taken as is, so a misread project costs only ties.
		return cands[0], driverFound
	}

	if hit, ok := single(cands, func(c commandEntry) bool { return scope != "" && c.scope == scope }); ok {
		return hit, driverFound
	}

	if hit, ok := single(cands, func(c commandEntry) bool { return c.project != "" && c.project == project }); ok {
		return hit, driverFound
	}

	return commandEntry{}, driverAmbiguous
}

// single returns the one of cands that fits; false when none or several do.
func single(cands []commandEntry, fits func(commandEntry) bool) (commandEntry, bool) {
	var (
		hit     commandEntry
		matches int
	)

	for _, c := range cands {
		if fits(c) {
			hit = c
			matches++
		}
	}

	return hit, matches == 1
}

// swiftVariantArch returns the leading `<variant> <arch>` pair, as in `normal arm64 …`.
func swiftVariantArch(s string) string {
	fields := strings.Fields(s)
	if len(fields) < 2 {
		return ""
	}

	return fields[0] + " " + fields[1]
}

// commandEntry is a described Command with what its manifest key encodes,
// and, for a swift driver, the project its intermediates dir names and its key scope.
type commandEntry struct {
	manifestKey string
	target      string
	project     string
	scope       string
	priority    int
	cmd         buildplan.Command
}

// keyScope is buildplan.KeyScope of a key and description, both as the join matches them.
func keyScope(key, description string) string {
	if key == "" {
		return ""
	}

	return buildplan.KeyScope(normalizeMatchKey(key), normalizeMatchKey(description))
}

// deriveDependencies emits one edge per pair of Commands where one inputs a
// path the other outputs, naming each by its Task.Key in taskKeys. A
// directory-tree input `p/` links the producers of `p` and of every output
// under `p/`.
func deriveDependencies(entries []commandEntry, taskKeys map[string]string) []Dependency {
	producers := make(map[string][]string, len(entries))
	for _, e := range entries {
		for _, out := range e.cmd.Outputs {
			producers[out] = append(producers[out], taskKeys[e.manifestKey])
		}
	}

	outputs := slices.Sorted(maps.Keys(producers))
	seen := make(map[Dependency]struct{}, len(entries))
	deps := make([]Dependency, 0, len(entries))

	link := func(out, to string) {
		for _, from := range producers[out] {
			dep := Dependency{From: from, To: to}
			if _, dup := seen[dep]; dup || from == to {
				continue
			}
			seen[dep] = struct{}{}

			deps = append(deps, dep)
		}
	}

	for _, e := range entries {
		to := taskKeys[e.manifestKey]
		for _, in := range e.cmd.Inputs {
			link(in, to)

			dir, isTree := strings.CutSuffix(in, "/")
			if !isTree || dir == "" {
				continue
			}

			link(dir, to)

			start, _ := slices.BinarySearch(outputs, in)
			for _, out := range outputs[start:] {
				if !strings.HasPrefix(out, in) {
					break
				}

				link(out, to)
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

// parseSwiftDriver reads `SwiftDriver Compilation [Requirements ]<target>
// <variant> <arch> <compiler>`, whose target may hold spaces; false when cmd
// is no such command. The tool label, not the description, tells the
// Requirements driver apart, since a target's name may start with `Requirements `.
func parseSwiftDriver(cmd buildplan.Command) (swiftDriver, bool) {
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

	driver := swiftDriver{target: rest[:cut], variantArch: swiftVariantArch(rest[cut+1:]), requirements: requirements}
	driver.project = driverProject(cmd.Outputs, driver.variantArch)

	return driver, true
}

// driverProject reads the project off the first output under a driver's
// `<Project>.build/<config>/<target dir>/Objects-<variant>/<arch>/`; "" when
// there is none, or its dir three levels up is no `.build`.
func driverProject(outputs []string, variantArch string) string {
	variant, arch, _ := strings.Cut(variantArch, " ")
	segment := "/Objects-" + variant + "/" + arch + "/"

	for _, out := range outputs {
		dir, _, found := strings.Cut(out, segment)
		if !found {
			continue
		}

		parts := strings.Split(dir, "/")
		if len(parts) < 3 {
			return ""
		}

		if project, ok := strings.CutSuffix(parts[len(parts)-3], ".build"); ok {
			return project
		}

		return ""
	}

	return ""
}

// splitSwiftSubEvent splits a swift-driver sub-event row's key into its
// action, its target's `SwiftDriver Compilation`, and the normalized rest of
// its description; empty for any other row.
func splitSwiftSubEvent(taskKey string) (string, swiftDriver, string) {
	action, rest, _ := strings.Cut(stripInTargetSuffix(taskKey), " ")

	switch action {
	case swiftCompileAction, swiftEmitModuleAction, swiftJobDiscoveryAction, swiftPlanningAction:
		target := extractTarget(taskKey)
		if target == "" {
			break
		}

		rest = normalizeMatchKey(rest)
		variantArch := rest

		if action == swiftPlanningAction {
			var ok bool
			if variantArch, ok = strings.CutPrefix(rest, target+" "); !ok {
				break
			}
		}

		return action, swiftDriver{target: target, variantArch: swiftVariantArch(variantArch), project: extractProject(taskKey)}, rest
	}

	return "", swiftDriver{}, ""
}
