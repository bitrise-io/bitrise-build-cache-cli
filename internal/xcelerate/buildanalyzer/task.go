// Package buildanalyzer post-mortem reads a gzipped .xcactivitylog and reports
// its executed command sections — see docs/xcode-build-analyzer.md.
package buildanalyzer

import "time"

// Task is a single IDEActivityLogCommandInvocationSection, extended with
// manifest-sourced Planned/Ran/Inputs/Outputs when a manifest join succeeds.
type Task struct {
	// Key is the section signature, e.g.
	// `Ld /path/Foo.app/Foo normal (in target 'Foo' from project 'Foo')`;
	// on a planned-only Task, its Command's description, followed by
	// ` (in target 'Foo')` when it has one, or the manifest key when that
	// doesn't end in `:` and the description. A Task holding its Command's file
	// lists takes the full manifest key where another row has that key too.
	// In a normalized report its roots are virtual names; a key that would
	// then name two tasks takes the manifest key or a ` #<n>` suffix.
	Key string `json:"key"`
	// Target is the name in the signature's `in target 'X'` clause, or in the
	// manifest key on a planned-only Task; empty when there is none
	// (preparation / compute-graph sections).
	Target string `json:"target,omitempty"`
	// Tool is the action, the first word of the signature, or of the
	// description on a planned-only Task (`Ld`, `SwiftCompile`, …);
	// llbuild's own tool label is often a generic `shell`.
	Tool string `json:"tool,omitempty"`
	// StartedAt and Duration are zero, and left out of the JSON, on a planned-only Task.
	StartedAt time.Time     `json:"startedAt,omitzero"`
	Duration  time.Duration `json:"duration,omitzero"`

	// Planned is true when JoinManifest matched this Task to a Command: by
	// description and target, or, for a swift-driver sub-event row, to its
	// target's driver.
	Planned bool `json:"planned,omitempty"`
	// Ran is true when the Task appears in the activity log.
	Ran bool `json:"ran,omitempty"`
	// Inputs / Outputs are the matched Command's llbuild-declared file
	// paths. A driver's go on one row only, its own or else its first
	// sub-event's, so the other sub-event rows leave them empty. In a
	// normalized report their roots are virtual names.
	Inputs  []string `json:"inputs,omitempty"`
	Outputs []string `json:"outputs,omitempty"`
	// Args is the matched Command's argv, which only `shell` Commands carry.
	Args []string `json:"args,omitempty"`

	// Priority is the manifest key's `P<N>:`, swift-build's TaskPriority: a
	// higher one is scheduled first among ready tasks.
	Priority int `json:"priority,omitempty"`
	// ManifestKey is the matched Command's full llbuild key, `P<N>:` prefix
	// included; Dependency edges reference Key, not this. In a normalized
	// report its roots are virtual names, so it may no longer name its
	// build.db rule.
	ManifestKey string `json:"manifestKey,omitempty"`

	// ExecutionReason is the build.db bucket; empty when no build.db was read or the task has no
	// ManifestKey. A swift-driver sub-event shares its driver's ManifestKey, so it carries the driver
	// rule's reason, Iteration, Signature, attribution, ValueChanged and prior diff.
	ExecutionReason ExecutionReason `json:"executionReason,omitempty"`
	// Iteration is the llbuild build-counter the rule row carries: the snapshot's current iteration
	// when the task ran this build, lower when its result was reused from an earlier build. Zero when
	// no row was matched or its `built_at` is NULL.
	Iteration int64 `json:"iteration,omitempty"`
	// Signature is the rule's llbuild signature, hex-encoded; llbuild reruns
	// a rule whose signature changed. Empty when no build.db row matched or
	// its signature is NULL.
	Signature string `json:"signature,omitempty"`

	// UpstreamChangedCount counts the Commands whose changed value reached this task through inputs
	// that changed this build; set, like RootCause and ChangeCauseKeys, when the task's rule ran this
	// build and it was not the build.db's first.
	UpstreamChangedCount int `json:"upstreamChangedCount,omitempty"`
	// RootCause marks a rerun no changed Command explains: a changed source file or command line, a
	// missing output, a task that runs every build, or, with a prior, a rule new since it that llbuild
	// ran, which has no cause list.
	RootCause bool `json:"rootCause,omitempty"`
	// ChangeCauseKeys are the Task.Keys of the nearest of those Commands, sorted, at most 10;
	// ChangeCauseKeysTruncated marks a list cut there. A Command no task represents, such as a Gate,
	// is walked through to the nearest beyond it; one with no changed Command upstream (or, when the
	// walk reaches only a cycle of such Commands, the nearest) is named by its manifest key.
	ChangeCauseKeys          []string `json:"changeCauseKeys,omitempty"`
	ChangeCauseKeysTruncated bool     `json:"changeCauseKeysTruncated,omitempty"`
	// allCauseKeys is the sorted list ChangeCauseKeys is cut from, to cut again once keys are renamed.
	allCauseKeys []string

	// ValueChanged marks a rule that ran this build and changed its value, a successful Command's
	// outputs' stats: its computed_at is the build's iteration. A rule new this build has it, as its
	// first value is new; no rule has it on the build.db's first build, nor a skipped-failed-input or
	// skipped-not-started one. A failed or cancelled Command has it too when its last value was a
	// success; its value then records the failure, not its outputs.
	ValueChanged bool `json:"valueChanged,omitempty"`
	// PriorValueHash and CurrentValueHash are the first 8 bytes of each value's SHA-256, hex, on a
	// ValueChanged rule the prior has a row for. They and the fields after them need a prior.
	PriorValueHash   string `json:"priorValueHash,omitempty"`
	CurrentValueHash string `json:"currentValueHash,omitempty"`
	// SignatureChanged marks a rule whose signature differs from the prior build.db's: swift-build
	// planned the task differently, an in-process task's action state included, which llbuild reruns
	// a rule for. PriorSignature is the prior's, hex.
	SignatureChanged bool   `json:"signatureChanged,omitempty"`
	PriorSignature   string `json:"priorSignature,omitempty"`
}

// BuildMeta is the log's longest build section.
type BuildMeta struct {
	Title string `json:"title,omitempty"`
	// Scheme and Command are the host's, from RunOptions.
	Scheme     string        `json:"scheme,omitempty"`
	Command    string        `json:"command,omitempty"`
	StartedAt  time.Time     `json:"startedAt,omitzero"`
	FinishedAt time.Time     `json:"finishedAt,omitzero"`
	Duration   time.Duration `json:"duration"`
	// BuildDescriptionHash names the `XCBuildData/<hash>.xcbuilddata` the log's build ran with.
	BuildDescriptionHash string `json:"buildDescriptionHash,omitempty"`
	// PlanHash names the plan Run joined: BuildDescriptionHash, or the newest plan standing in for an
	// unnamed one; empty when Run joined none.
	PlanHash string `json:"planHash,omitempty"`
	// DerivedDataPath is the DerivedData Run read; in a normalized report it reads under the roots
	// that hold it, never as /^dd, so it still tells two DerivedDatas apart.
	DerivedDataPath string `json:"derivedDataPath,omitempty"`
}

// Dependency is a directed edge in the task graph, derived from the
// manifest commands' input/output paths: when Command B inputs a path Command
// A outputs, B depends on A and the join emits one `Dependency{From, To}` for
// the pair, however many paths link them, holding the Task.Keys that
// represent A and B. A directory-tree input `p/` links the producers of `p`
// and of every output under `p/`. Ordering that runs through a Command with
// no description, such as a Gate, is not in the graph.
type Dependency struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// Report is what the xcactivitylog says about a build; JoinManifest extends
// Tasks in place with Planned/Ran/Inputs/Outputs, appends planned-only Tasks
// (Ran=false), and populates Dependencies.
type Report struct {
	// Partial is why Run left build data out, the first stage's that degraded; empty on a full report.
	Partial PartialReason `json:"partial,omitempty"`
	// Unjoined names the build data Run left out: manifest, build.db, inputFiles.
	Unjoined []string `json:"unjoined,omitempty"`
	// Prior is what became of RunOptions.PriorBuildDB; zero when Run did not read build.db, or its mtime
	// did not pair it with the log.
	Prior Prior `json:"prior,omitzero"`

	Build        BuildMeta    `json:"build"`
	Tasks        []Task       `json:"tasks"`
	Dependencies []Dependency `json:"dependencies,omitempty"`
	// RootCauseKeys are the Task.Keys that represent the RootCause tasks' Commands, and the manifest
	// keys of the roots no task represents that a task's walk named, even past its ChangeCauseKeys
	// cut, sorted.
	RootCauseKeys []string `json:"rootCauseKeys,omitempty"`

	// InputFiles are the files the plan read, sorted by path.
	InputFiles []InputFile `json:"inputFiles,omitempty"`
	// InputFilesTruncated marks InputFiles cut at their cap.
	InputFilesTruncated bool `json:"inputFilesTruncated,omitempty"`
	// InputFileHashesIncomplete marks InputFiles whose hashing ran out of its budget.
	InputFileHashesIncomplete bool `json:"inputFileHashesIncomplete,omitempty"`

	// taskKeys maps a joined Command's manifest key to the Task.Key that represents it.
	taskKeys map[string]string
}
