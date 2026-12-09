package buildanalyzer

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/builddb"
)

type priorDiff struct {
	newSincePrior                    bool
	priorValueHash, currentValueHash string
	signatureChanged                 bool
	priorSignature                   string
}

// priorDiffs diffs each rule against the prior once: a swift driver's rule backs every one of its sub-events.
type priorDiffs struct {
	prior  map[string]builddb.RuleResult
	byRule map[string]priorDiff
}

// apply reports whether the prior has no row for the rule; if llbuild ran it, it ran as never built.
func (p priorDiffs) apply(task *Task, ruleKey string, rule builddb.RuleResult) bool {
	d, ok := p.byRule[ruleKey]
	if !ok {
		// ValueChanged follows from the rule, so any of its tasks' will do.
		d = p.diff(ruleKey, rule, task.ValueChanged)
		p.byRule[ruleKey] = d
	}

	if d.newSincePrior && task.ExecutionReason == ReasonRanThisBuild {
		task.ExecutionReason = ReasonNewTask
	}

	task.PriorValueHash, task.CurrentValueHash = d.priorValueHash, d.currentValueHash
	task.SignatureChanged, task.PriorSignature = d.signatureChanged, d.priorSignature

	return d.newSincePrior
}

func (p priorDiffs) diff(ruleKey string, rule builddb.RuleResult, valueChanged bool) priorDiff {
	before, ok := p.prior[ruleKey]
	if !ok {
		return priorDiff{newSincePrior: true}
	}

	var d priorDiff
	if valueChanged {
		d.priorValueHash, d.currentValueHash = valueHash(before.Value), valueHash(rule.Value)
	}

	if !bytes.Equal(before.Signature, rule.Signature) {
		d.signatureChanged, d.priorSignature = true, hex.EncodeToString(before.Signature)
	}

	return d
}

func clearPriorDiff(task *Task) {
	task.PriorValueHash, task.CurrentValueHash = "", ""
	task.SignatureChanged, task.PriorSignature = false, ""
}

func valueHash(value []byte) string {
	sum := sha256.Sum256(value)

	return hex.EncodeToString(sum[:8])
}
