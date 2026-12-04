// Package buildanalyzer post-mortem reads a gzipped .xcactivitylog and reports
// its executed command sections — see docs/xcode-build-analyzer.md.
package buildanalyzer

import "time"

// Task is a single IDEActivityLogCommandInvocationSection, extended with
// manifest-sourced Planned/Ran/Inputs/Outputs when a manifest join succeeds.
type Task struct {
	// Key is the section signature, e.g.
	// `Ld /path/Foo.app/Foo normal (in target 'Foo' from project 'Foo')`;
	// on a planned-only Task, its Command's description.
	Key string `json:"key"`
	// Target is a best-effort extraction of the target name from the section
	// signature; empty when the signature doesn't include a `in target 'X'`
	// clause (preparation / compute-graph sections).
	Target string `json:"target,omitempty"`
	// Tool is a best-effort first-word of the signature (`Ld`, `SwiftCompile`,
	// `CompileC`, …). JoinManifest overrides this with the manifest's
	// `tool` field when a Command match is found — that value is llbuild's
	// internal tool label (`swift-driver-compilation`, `linker`, `shell`, …)
	// and is more canonical than the signature prefix heuristic.
	Tool      string        `json:"tool,omitempty"`
	StartedAt time.Time     `json:"startedAt"`
	Duration  time.Duration `json:"duration"`
	Errors    []string      `json:"errors,omitempty"`

	// Planned is true when JoinManifest matched this Task to a Command: by
	// description and target, or, for a swift-driver sub-event row, to its
	// target's `SwiftDriver Compilation`.
	Planned bool `json:"planned,omitempty"`
	// Ran is true when the Task appears in the activity log; the planned-only
	// Tasks JoinManifest appends carry Ran=false.
	Ran bool `json:"ran,omitempty"`
	// Inputs / Outputs are llbuild-declared file paths from the matched
	// Command. Empty when no manifest match is available.
	Inputs  []string `json:"inputs,omitempty"`
	Outputs []string `json:"outputs,omitempty"`
	// Args is the matched llbuild Command's argv (first entry is the tool
	// binary; rest are its flags). Only a small subset of manifest Commands
	// carry args — orchestration / phony / Gate entries omit the field, and
	// the SwiftDriver compilation entry delegates its argv to the driver —
	// so most joined Tasks come out with Args empty.
	Args []string `json:"args,omitempty"`

	// Priority is the manifest key's `P<N>:`, swift-build's TaskPriority: a
	// higher one is scheduled first among ready tasks.
	Priority int `json:"priority,omitempty"`
	// ManifestKey is the matched Command's full llbuild key, `P<N>:` prefix
	// included; Dependency edges reference Key, not this.
	ManifestKey string `json:"manifestKey,omitempty"`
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
