package buildanalyzer

import (
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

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
