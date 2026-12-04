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
	// ` (in target 'Foo')` when it has one. A Task holding its Command's file
	// lists takes the full manifest key where another row has that key too.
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
	Errors    []string      `json:"errors,omitempty"`

	// Planned is true when JoinManifest matched this Task to a Command: by
	// description and target, or, for a swift-driver sub-event row, to its
	// target's driver.
	Planned bool `json:"planned,omitempty"`
	// Ran is true when the Task appears in the activity log.
	Ran bool `json:"ran,omitempty"`
	// Inputs / Outputs are the matched Command's llbuild-declared file
	// paths. A driver's go on one row only, its own or else its first
	// sub-event's, so the other sub-event rows leave them empty.
	Inputs  []string `json:"inputs,omitempty"`
	Outputs []string `json:"outputs,omitempty"`
	// Args is the matched Command's argv, which only `shell` Commands carry.
	Args []string `json:"args,omitempty"`

	// Priority is the manifest key's `P<N>:`, swift-build's TaskPriority: a
	// higher one is scheduled first among ready tasks.
	Priority int `json:"priority,omitempty"`
	// ManifestKey is the matched Command's full llbuild key, `P<N>:` prefix
	// included; Dependency edges reference Key, not this.
	ManifestKey string `json:"manifestKey,omitempty"`

	// ExecutionReason is populated by Classify from the build.db join; empty when no build.db was read
	// or the task has no ManifestKey. A swift-driver sub-event shares its driver's ManifestKey, so it
	// carries the driver rule's reason, Iteration and Signature.
	ExecutionReason ExecutionReason `json:"executionReason,omitempty"`
	// Iteration is the llbuild build-counter the rule row carries — equal to
	// the snapshot's current iteration when the task ran this build, lower
	// when its result was reused from an earlier build. Zero when no row was
	// matched.
	Iteration int64 `json:"iteration,omitempty"`
	// Signature is the llbuild rule signature hex-encoded. This is the
	// key-identity hash, stable per rule key — it does NOT change when the
	// rule's output/inputs change (that signal lives in the rule's Value
	// BLOB, surfaced as CurrentValueHex when a prior snapshot is available).
	// Empty when the task had no build.db row (cold rule, or no snapshot
	// joined).
	Signature string `json:"signature,omitempty"`
}

// BuildMeta is the log's longest build section.
type BuildMeta struct {
	Title      string        `json:"title,omitempty"`
	StartedAt  time.Time     `json:"startedAt"`
	FinishedAt time.Time     `json:"finishedAt"`
	Duration   time.Duration `json:"duration"`
	// BuildDescriptionHash names the `XCBuildData/<hash>.xcbuilddata` the log's build ran with.
	BuildDescriptionHash string `json:"buildDescriptionHash,omitempty"`
}

// Dependency is a directed edge in the task graph, derived from the
// manifest commands' input/output file paths: when Command A lists file F as
// an output and Command B lists F as an input, B depends on A and the join
// emits `Dependency{From, To}` holding the Task.Keys that represent A and B.
// Ordering that runs through description-less Gate nodes is not in the graph.
type Dependency struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// Report is what the xcactivitylog says about a build; JoinManifest extends
// Tasks in place with Planned/Ran/Inputs/Outputs, appends planned-only Tasks
// (Ran=false), and populates Dependencies.
type Report struct {
	Build        BuildMeta    `json:"build"`
	Tasks        []Task       `json:"tasks"`
	Dependencies []Dependency `json:"dependencies,omitempty"`
}
