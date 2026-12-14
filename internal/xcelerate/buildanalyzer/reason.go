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
)

// Classify sets ExecutionReason, Iteration and Signature on every Task with a ManifestKey, from its
// Command rule; tasks without one (compilation-cache queries, build-service setup, …) keep an empty
// ExecutionReason. snap must be read from the build.db the report's own build left, before any later
// build. A ctx error leaves report untouched.
func Classify(ctx context.Context, report *Report, snap builddb.Snapshot) error {
	if report == nil {
		return nil
	}

	tasks := slices.Clone(report.Tasks)

	for i := range tasks {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("classify: %w", err)
		}

		task := &tasks[i]
		task.ExecutionReason, task.Iteration, task.Signature = "", 0, ""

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
	}

	report.Tasks = tasks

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
