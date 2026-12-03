// Package buildanalyzer post-mortem reads a gzipped .xcactivitylog and reports
// its executed command sections — see docs/xcode-build-analyzer.md.
package buildanalyzer

import "time"

// Task is a single IDEActivityLogCommandInvocationSection, extended with
// manifest-sourced Planned/Ran/Inputs/Outputs when a manifest join succeeds.
type Task struct {
	// Key is the section signature, e.g.
	// `Ld /path/Foo.app/Foo normal (in target 'Foo' from project 'Foo')`.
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

	// Planned is true when JoinManifest found a Command matching this Task's
	// Key (via signature or description).
	Planned bool `json:"planned,omitempty"`
	// Ran is true when the Task appears in the activity log — i.e. every Task
	// in Report.Tasks starts with Ran=true. The field exists so the renderer
	// sees Planned-only Commands (synthesized Tasks with Ran=false) through
	// the same code path.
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

	// Priority is the llbuild scheduler priority parsed off the manifest key's
	// `P<N>:` prefix (0 when the prefix is absent — phony / Gate / virtual
	// nodes). Lower runs earlier.
	Priority int `json:"priority,omitempty"`
	// ManifestKey preserves the full unparsed llbuild key (with the `P<N>:`
	// prefix) so callers who need to correlate back to a specific manifest
	// entry still can; the primary Key field holds the stripped form that
	// Dependency edges reference.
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
// emits `Dependency{From: A.Key, To: B.Key}`.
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
