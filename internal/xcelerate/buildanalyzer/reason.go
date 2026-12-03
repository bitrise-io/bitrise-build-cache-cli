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
	// ReasonCold — no rule_results row for this task in the current build.db.
	// Either the task is brand new or the DB has been wiped (clean build).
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
	// ReasonUnclassified — defensive fall-through when neither the iteration
	// comparison nor the time windowing lands cleanly. A non-zero count on a
	// real build points at a matching-key gap to chase.
	ReasonUnclassified ExecutionReason = "unclassified"
)

// Classify walks every Task on report and sets ExecutionReason + Iteration +
// Signature from the Snapshot. Lookup is three-tiered, mirroring the match
// order the manifest join uses:
//
//  1. snap.Rules["C" + task.ManifestKey]  — the llbuild Command rule-kind
//     prefix the build.db wraps around manifest keys.
//  2. snap.Rules[task.ManifestKey]        — in case the prefix was not applied
//     (tests, older schema).
//  3. snap.Rules[task.Key]                — activity-log-only fallback.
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

// lookupRule walks the three key-shape attempts described in Classify's
// docstring. The build.db wraps Command manifest keys with a `C` prefix and
// Node (file) keys with `N` — tasks always map to Command rules, so we try the
// `C`-prefixed form first before falling back to raw keys for test fixtures
// and activity-log-only rows.
func lookupRule(rules map[string]RuleResult, task *Task) (RuleResult, bool) {
	if task.ManifestKey != "" {
		if rule, ok := rules["C"+task.ManifestKey]; ok {
			return rule, true
		}
		if rule, ok := rules[task.ManifestKey]; ok {
			return rule, true
		}
	}

	if task.Key != "" {
		if rule, ok := rules["C"+task.Key]; ok {
			return rule, true
		}
		if rule, ok := rules[task.Key]; ok {
			return rule, true
		}
	}

	return RuleResult{}, false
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
