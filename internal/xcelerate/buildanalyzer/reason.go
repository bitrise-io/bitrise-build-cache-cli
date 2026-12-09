package buildanalyzer

import (
	"context"
	"encoding/hex"
	"fmt"
	"slices"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/builddb"
)

// ExecutionReason is the bucket a task falls into once joined against the build.db Snapshot.
type ExecutionReason string

const (
	// ReasonNeverBuilt — the task's command has no build.db row: llbuild never finished it in this DerivedData.
	ReasonNeverBuilt ExecutionReason = "never-built"
	// ReasonRanThisBuild — the task's rule row carries the current build's iteration AND the activity log
	// confirmed the command executed.
	ReasonRanThisBuild ExecutionReason = "ran-this-build"
	// ReasonRanUnlogged — llbuild ran the task this build, but no activity-log section joined it: Xcode
	// logs none for some tasks (e.g. `LinkAssetCatalogSignature`), or the join missed.
	ReasonRanUnlogged ExecutionReason = "ran-unlogged"
	// ReasonSkippedUpToDate — the task's rule row carries an older, non-zero iteration and no log section joined it:
	// llbuild reused an earlier build's result.
	ReasonSkippedUpToDate ExecutionReason = "skipped-up-to-date"
	// ReasonUnclassified — the row contradicts the snapshot or the log: either the snapshot's or the row's iteration
	// is zero (a NULL `built_at` reads as 0), the row's is newer than the snapshot's, or older although the log shows
	// the task ran.
	ReasonUnclassified ExecutionReason = "unclassified"
	// ReasonNewTask — ran-this-build, and the prior build.db has no row for the rule: llbuild ran it
	// because it had never built it.
	ReasonNewTask ExecutionReason = "new-task"
	// ReasonSkippedFailedInput — llbuild did not run the task this build because an input failed or is
	// missing: it wrote the rule's row anyway, its value a PropagatedFailureCommand.
	ReasonSkippedFailedInput ExecutionReason = "skipped-failed-input"
	// ReasonSkippedNotStarted — swift-build declined to start the task this build (shouldCommandStart), as
	// it does an asset catalog's unthinned variant outside previews: llbuild wrote the rule's row anyway,
	// its value a SkippedCommand.
	ReasonSkippedNotStarted ExecutionReason = "skipped-not-started"
)

// llbuild's BuildValue kinds, a value's first byte, of a command it did not run.
const (
	valueKindPropagatedFailure = 12
	valueKindSkippedCommand    = 14
)

// Classify sets ExecutionReason, Iteration, Signature and ValueChanged on every Task with a
// ManifestKey, from its Command rule; tasks without one (compilation-cache queries, build-service
// setup, …) keep an empty ExecutionReason. Except on a build.db's first build, a task whose rule
// ran this build is attributed to the changed Commands upstream of it, each named by its Task.Key
// or, with no task, its manifest key; a report JoinManifest did not fill in this process, such as
// one decoded from JSON, gets UpstreamChangedCount and RootCause but empty key lists. With a prior
// attached (WithPrior), each rule is also diffed against it, again except on the first build, and
// one it has no row for that llbuild ran is a root cause instead. snap must be read from the
// build.db the report's own build left, before any later build. A ctx error leaves report
// untouched.
func Classify(ctx context.Context, report *Report, snap builddb.Snapshot) error {
	if report == nil {
		return nil
	}

	// A first build reruns every rule without checking its inputs, so its causes would only be the graph.
	var causes *causeIndex
	if snap.Iteration > 1 {
		causes = newCauseIndex(snap, report.taskKeys)
	}

	diffs := priorDiffs{prior: snap.Prior(), byRule: map[string]priorDiff{}}
	tasks := slices.Clone(report.Tasks)

	for i := range tasks {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("classify: %w", err)
		}

		task := &tasks[i]
		task.ExecutionReason, task.Iteration, task.Signature = "", 0, ""
		task.UpstreamChangedCount, task.RootCause, task.ValueChanged = 0, false, false
		task.ChangeCauseKeys, task.ChangeCauseKeysTruncated = nil, false
		clearPriorDiff(task)

		if task.ManifestKey == "" {
			continue
		}

		rule, found := lookupRule(snap.Rules, task)
		if !found {
			task.ExecutionReason = ReasonNeverBuilt

			continue
		}

		task.Iteration = rule.Iteration
		if len(rule.Signature) > 0 {
			task.Signature = hex.EncodeToString(rule.Signature)
		}

		task.ExecutionReason = reasonForRule(rule, snap.Iteration, task.Ran)
		skipped := task.ExecutionReason == ReasonSkippedFailedInput || task.ExecutionReason == ReasonSkippedNotStarted
		// A first build gives every rule its first value, and a skipped command's only records the skip.
		task.ValueChanged = snap.Iteration > 1 && !skipped && rule.Iteration == snap.Iteration && rule.ComputedAt == snap.Iteration
		if causes == nil {
			continue
		}

		newSincePrior := snap.Prior() != nil && diffs.apply(task, builddb.CommandKey(task.ManifestKey), rule)
		switch {
		case skipped:
			// Not run, so no rerun to explain.
		case newSincePrior:
			// Its inputs did not make it run, so they explain nothing.
			task.RootCause = true
		case task.ExecutionReason == ReasonRanThisBuild || task.ExecutionReason == ReasonRanUnlogged:
			a := causes.attribute(builddb.CommandKey(task.ManifestKey))
			task.UpstreamChangedCount, task.RootCause = a.upstream, a.upstream == 0
			task.ChangeCauseKeys, task.ChangeCauseKeysTruncated = a.causes, a.truncated
		}
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("classify: %w", err)
	}

	report.Tasks = tasks
	report.RootCauseKeys = rootCauseKeys(tasks, report.taskKeys, causes)

	return nil
}

// lookupRule finds the task's Command rule.
func lookupRule(rules map[string]builddb.RuleResult, task *Task) (builddb.RuleResult, bool) {
	rule, ok := rules[builddb.CommandKey(task.ManifestKey)]

	return rule, ok
}

func reasonForRule(rule builddb.RuleResult, iteration int64, ran bool) ExecutionReason {
	switch {
	case iteration == 0:
		// llbuild commits a build's rows with its iteration, which starts at 1.
		return ReasonUnclassified
	case rule.Iteration == iteration && len(rule.Value) > 0 && rule.Value[0] == valueKindPropagatedFailure:
		// A joined log section is its missing input's error, or another task's: llbuild never started it.
		return ReasonSkippedFailedInput
	case rule.Iteration == iteration && len(rule.Value) > 0 && rule.Value[0] == valueKindSkippedCommand:
		// swift-build logs no section for it, so one that joined is another task's.
		return ReasonSkippedNotStarted
	case rule.Iteration == iteration && ran:
		return ReasonRanThisBuild
	case rule.Iteration == iteration:
		return ReasonRanUnlogged
	case rule.Iteration > 0 && rule.Iteration < iteration && !ran:
		return ReasonSkippedUpToDate
	default:
		return ReasonUnclassified
	}
}
