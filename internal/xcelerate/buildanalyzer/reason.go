package buildanalyzer

import (
	"context"
	"encoding/hex"
	"fmt"
	"slices"
)

// ExecutionReason is the bucket a task falls into once joined against the
// build.db Snapshot. `re-evaluated-cached` tells "llbuild re-checked this rule" from "llbuild actually invoked the
// command".
type ExecutionReason string

const (
	// ReasonCold — the task's command has no build.db row: llbuild never finished it in this DerivedData.
	ReasonCold ExecutionReason = "cold"
	// ReasonRanThisBuild — the task's rule row carries the current build's
	// iteration counter AND the activity log confirmed the command actually
	// executed. Set only when both signals line up.
	ReasonRanThisBuild ExecutionReason = "ran-this-build"
	// ReasonReEvaluatedCached — the task's rule row carries the current
	// build's iteration (llbuild re-checked inputs, saw they were valid) but
	// the activity log has no section for it (no process was spawned, the
	// prior result was reused). Separates "we looked at this rule" from "we
	// ran its command" — important on warm builds where llbuild touches
	// hundreds of rules but only a handful produce work.
	ReasonReEvaluatedCached ExecutionReason = "re-evaluated-cached"
	// ReasonSkippedUpToDate — the task's rule row exists but carries an older
	// iteration, meaning llbuild reused the prior result. These are the
	// "incremental skipped" tasks that make warm builds fast.
	ReasonSkippedUpToDate ExecutionReason = "skipped-up-to-date"
	// ReasonUnclassified — the row's iteration fits no other bucket: zero, or newer than the snapshot's.
	ReasonUnclassified ExecutionReason = "unclassified"
)

// Classify sets ExecutionReason + Iteration + Signature on every Task that has
// a ManifestKey, from its Command rule `snap.Rules["C" + task.ManifestKey]`.
// Tasks without one (compilation-cache queries, build-service setup, …) have
// no manifest command to look up and keep an empty ExecutionReason.
//
// Classification compares rule.Iteration against snap.Iteration:
//   - no row                                        → ReasonCold
//   - rule.Iteration == snap.Iteration && Ran       → ReasonRanThisBuild
//   - rule.Iteration == snap.Iteration && !Ran      → ReasonReEvaluatedCached
//   - rule.Iteration < snap.Iteration               → ReasonSkippedUpToDate
//   - rule.Iteration > snap.Iteration               → ReasonUnclassified
//
// When snap.Iteration is zero (e.g. the info row was empty) we fall back to
// activity-log Ran as the Ran/Skipped tiebreaker so warm-build output stays
// usable; the cold bucket still trips cleanly on missing rows.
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

// reasonForRule folds the iteration comparison into the six buckets. The
// `ran` flag splits the equal-iteration case: a matching iteration means
// llbuild re-evaluated the rule, but only an activity-log section proves
// the command actually executed — rules re-checked but not executed land
// in ReasonReEvaluatedCached so the operator can tell the two apart.
//
// The snap.Iteration == 0 fallback kicks in when the info row was empty
// (test fixtures with no info row, or an older schema that doesn't surface
// iteration) — in that mode the activity-log Ran flag is the only signal
// we have, and unknown-iteration rows read as Unclassified so the operator
// sees the ambiguity.
func reasonForRule(rule RuleResult, iteration int64, ran bool) ExecutionReason {
	if iteration == 0 {
		if ran {
			return ReasonRanThisBuild
		}

		return ReasonSkippedUpToDate
	}

	switch {
	case rule.Iteration == iteration && ran:
		return ReasonRanThisBuild
	case rule.Iteration == iteration && !ran:
		return ReasonReEvaluatedCached
	case rule.Iteration > 0 && rule.Iteration < iteration:
		return ReasonSkippedUpToDate
	default:
		return ReasonUnclassified
	}
}
