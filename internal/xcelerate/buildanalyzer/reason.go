package buildanalyzer

import (
	"context"
	"encoding/hex"
	"fmt"
	"slices"
)

// ExecutionReason is the bucket a task falls into once joined against the
// build.db Snapshot.
type ExecutionReason string

const (
	// ReasonCold — the task's command has no build.db row: llbuild never finished it in this DerivedData.
	ReasonCold ExecutionReason = "cold"
	// ReasonRanThisBuild — the task's rule row carries the current build's
	// iteration counter AND the activity log confirmed the command actually
	// executed. Set only when both signals line up.
	ReasonRanThisBuild ExecutionReason = "ran-this-build"
	// ReasonRanUnlogged — llbuild ran the task this build, but no activity-log section joined it: Xcode
	// logs none for some tasks (e.g. `LinkAssetCatalogSignature`), or the join missed.
	ReasonRanUnlogged ExecutionReason = "ran-unlogged"
	// ReasonSkippedUpToDate — the task's rule row exists but carries an older
	// iteration, meaning llbuild reused the prior result. These are the
	// "incremental skipped" tasks that make warm builds fast.
	ReasonSkippedUpToDate ExecutionReason = "skipped-up-to-date"
	// ReasonUnclassified — the row contradicts the snapshot or the log: either iteration is zero, the row's is
	// newer than the snapshot's, or older although the log shows the task ran.
	ReasonUnclassified ExecutionReason = "unclassified"
)

// Classify sets ExecutionReason + Iteration + Signature on every Task that has
// a ManifestKey, from its Command rule `snap.Rules["C" + task.ManifestKey]`.
// Tasks without one (compilation-cache queries, build-service setup, …) have
// no manifest command to look up and keep an empty ExecutionReason.
// snap must be read from the build.db the report's own build left, before any later build.
//
// Classification compares rule.Iteration against snap.Iteration:
//   - no row                                       → ReasonCold
//   - rule.Iteration == snap.Iteration && Ran      → ReasonRanThisBuild
//   - rule.Iteration == snap.Iteration && !Ran     → ReasonRanUnlogged
//   - 0 < rule.Iteration < snap.Iteration && !Ran  → ReasonSkippedUpToDate
//   - anything else                                → ReasonUnclassified
//
// A ctx error leaves report untouched.
func Classify(ctx context.Context, report *Report, snap Snapshot) error {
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
			task.ExecutionReason = ReasonCold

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

// lookupRule finds the task's Command rule: build.db keys a command as `C` + its manifest key.
func lookupRule(rules map[string]RuleResult, task *Task) (RuleResult, bool) {
	rule, ok := rules["C"+task.ManifestKey]

	return rule, ok
}

// reasonForRule folds the iteration comparison and the log's Ran into a bucket.
func reasonForRule(rule RuleResult, iteration int64, ran bool) ExecutionReason {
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
