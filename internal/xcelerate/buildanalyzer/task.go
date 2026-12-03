// Package buildanalyzer post-mortem reads a gzipped .xcactivitylog and reports
// its executed command sections — see docs/xcode-build-analyzer.md.
package buildanalyzer

import "time"

// Task is a single IDEActivityLogCommandInvocationSection.
type Task struct {
	// Key is the section signature, e.g.
	// `Ld /path/Foo.app/Foo normal (in target 'Foo' from project 'Foo')`.
	Key string `json:"key"`
	// Target is a best-effort extraction of the target name from the section
	// signature; empty when the signature doesn't include a `in target 'X'`
	// clause (preparation / compute-graph sections).
	Target string `json:"target,omitempty"`
	// Tool is a best-effort first-word of the signature (`Ld`, `SwiftCompile`,
	// `CompileC`, …).
	Tool      string        `json:"tool,omitempty"`
	StartedAt time.Time     `json:"startedAt"`
	Duration  time.Duration `json:"duration"`
	Errors    []string      `json:"errors,omitempty"`

	// Ran is true when the Task appears in the activity log.
	Ran bool `json:"ran,omitempty"`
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

// Report is what the xcactivitylog says about a build.
type Report struct {
	Build BuildMeta `json:"build"`
	Tasks []Task    `json:"tasks"`
}
