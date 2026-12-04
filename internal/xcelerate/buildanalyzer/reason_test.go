//go:build unit

package buildanalyzer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestClassify_FourBuckets covers every branch of reasonForRule.
// Each case pins a Task against a Snapshot with a known iteration and asserts
// the ExecutionReason + Iteration + Signature derivation.
func TestClassify_FourBuckets(t *testing.T) {
	snap := Snapshot{
		Iteration: 10,
		Rules: map[string]RuleResult{
			"CP0:::ran-this-build-rule": {
				Key:       "CP0:::ran-this-build-rule",
				Iteration: 10,
				Signature: []byte{0xDE, 0xAD, 0xBE, 0xEF},
			},
			"CP0:::skipped-rule": {
				Key:       "CP0:::skipped-rule",
				Iteration: 3,
				Signature: []byte{0x01, 0x02},
			},
			"CP0:::future-rule": {
				Key:       "CP0:::future-rule",
				Iteration: 42,
				Signature: []byte{0xAA},
			},
			"CP0:::stale-rule": {
				Key:       "CP0:::stale-rule",
				Iteration: 3,
			},
			"CP0:::no-iteration-rule": {
				Key: "CP0:::no-iteration-rule",
			},
		},
	}

	report := &Report{
		Tasks: []Task{
			{Key: "ran-this-build-rule", ManifestKey: "P0:::ran-this-build-rule", Ran: true},
			{Key: "skipped-rule", ManifestKey: "P0:::skipped-rule", Ran: false},
			{Key: "future-rule", ManifestKey: "P0:::future-rule", Ran: true},
			{Key: "no-such-rule", ManifestKey: "P0:::no-such-rule", Ran: true},
			{Key: "stale-rule", ManifestKey: "P0:::stale-rule", Ran: true},
			{Key: "no-iteration-rule", ManifestKey: "P0:::no-iteration-rule", Ran: false},
		},
	}

	require.NoError(t, Classify(t.Context(), report, snap))

	require.Equal(t, ReasonRanThisBuild, report.Tasks[0].ExecutionReason)
	require.Equal(t, int64(10), report.Tasks[0].Iteration)
	require.Equal(t, "deadbeef", report.Tasks[0].Signature)

	require.Equal(t, ReasonSkippedUpToDate, report.Tasks[1].ExecutionReason)
	require.Equal(t, int64(3), report.Tasks[1].Iteration)
	require.Equal(t, "0102", report.Tasks[1].Signature)

	require.Equal(t, ReasonUnclassified, report.Tasks[2].ExecutionReason)

	require.Equal(t, ReasonCold, report.Tasks[3].ExecutionReason)
	require.Equal(t, int64(0), report.Tasks[3].Iteration)
	require.Empty(t, report.Tasks[3].Signature)

	require.Equal(t, ReasonUnclassified, report.Tasks[4].ExecutionReason, "the log says it ran, the row says llbuild did not rerun it")
	require.Equal(t, ReasonUnclassified, report.Tasks[5].ExecutionReason, "a row with no iteration is not a reused one")
}

// TestClassify_IterationZeroFallback verifies the "snap.Iteration == 0" path
// where the activity-log Ran flag is the only signal; rules get RanThisBuild
// when Ran=true and SkippedUpToDate otherwise, and missing rows still trip
// ReasonCold.
func TestClassify_IterationZeroFallback(t *testing.T) {
	snap := Snapshot{
		Iteration: 0,
		Rules: map[string]RuleResult{
			"CA": {Key: "CA", Signature: []byte{0x01}},
			"CB": {Key: "CB", Signature: []byte{0x02}},
		},
	}

	report := &Report{
		Tasks: []Task{
			{Key: "A", ManifestKey: "A", Ran: true},
			{Key: "B", ManifestKey: "B", Ran: false},
			{Key: "C", ManifestKey: "C", Ran: true},
		},
	}

	require.NoError(t, Classify(t.Context(), report, snap))

	require.Equal(t, ReasonRanThisBuild, report.Tasks[0].ExecutionReason)
	require.Equal(t, ReasonSkippedUpToDate, report.Tasks[1].ExecutionReason)
	require.Equal(t, ReasonCold, report.Tasks[2].ExecutionReason)
}

// nodeKeyForTest / commandKeyForTest generate unique keys with the right
// prefix tag so the walker treats them as Node / Command. Kept trivial.
func nodeKeyForTest(i int) string {
	return "N/tmp/node" + itoaForTest(i) + ".o"
}

func commandKeyForTest(i int) string {
	return "CP0:::Cmd" + itoaForTest(i)
}

func itoaForTest(i int) string {
	// avoid strconv import in this small helper
	if i == 0 {
		return "0"
	}
	const digits = "0123456789"
	var buf [8]byte
	pos := len(buf)
	for i > 0 {
		pos--
		buf[pos] = digits[i%10]
		i /= 10
	}
	return string(buf[pos:])
}

// TestClassify_OnlyTheCommandRuleMatches: a task is classified only through
// its `C` + ManifestKey rule — never by its Key, never without a ManifestKey.
func TestClassify_OnlyTheCommandRuleMatches(t *testing.T) {
	snap := Snapshot{
		Iteration: 5,
		Rules: map[string]RuleResult{
			"CP0:::Ld X":  {Key: "CP0:::Ld X", Iteration: 5, Signature: []byte{0xFF}},
			"P0:::Ld Y":   {Key: "P0:::Ld Y", Iteration: 5},
			"CSetupCache": {Key: "CSetupCache", Iteration: 5},
			"SetupCache":  {Key: "SetupCache", Iteration: 5},
		},
	}

	report := &Report{
		Tasks: []Task{
			{Key: "Ld X", ManifestKey: "P0:::Ld X", Ran: true},
			{Key: "Ld Y", ManifestKey: "P0:::Ld Y", Ran: true},
			{Key: "SetupCache", Ran: true},
		},
	}

	require.NoError(t, Classify(t.Context(), report, snap))

	assert.Equal(t, ReasonRanThisBuild, report.Tasks[0].ExecutionReason)
	assert.Equal(t, "ff", report.Tasks[0].Signature)
	assert.Equal(t, ReasonCold, report.Tasks[1].ExecutionReason, "an unprefixed key is not a command rule")
	assert.Empty(t, report.Tasks[2].ExecutionReason, "no ManifestKey, no llbuild command to classify")
	assert.Zero(t, report.Tasks[2].Iteration)
	assert.Empty(t, report.Tasks[2].Signature)
}

// TestClassify_ReEvaluatedCached_WhenRanIsFalse pins the new six-bucket
// branch: a rule whose iteration matches the snapshot's but whose Task has
// no activity-log section (Ran=false) reads as ReasonReEvaluatedCached —
// llbuild touched the rule but did not invoke the underlying command.
func TestClassify_ReEvaluatedCached_WhenRanIsFalse(t *testing.T) {
	snap := Snapshot{
		Iteration: 7,
		Rules: map[string]RuleResult{
			"CP0:::Touched": {Key: "CP0:::Touched", Iteration: 7, Signature: []byte{0x11}},
		},
	}

	report := &Report{
		Tasks: []Task{
			{Key: "Touched", ManifestKey: "P0:::Touched", Ran: false},
		},
	}

	require.NoError(t, Classify(t.Context(), report, snap))

	assert.Equal(t, ReasonReEvaluatedCached, report.Tasks[0].ExecutionReason)
}

func TestClassify_RerunReplacesEarlierResults(t *testing.T) {
	report := &Report{Tasks: []Task{{Key: "Ld X", ManifestKey: "P0:::Ld X", Ran: true}}}
	first := Snapshot{Iteration: 2, Rules: map[string]RuleResult{
		"CP0:::Ld X": {Key: "CP0:::Ld X", Iteration: 2, Signature: []byte{0xAB}},
	}}
	require.NoError(t, Classify(t.Context(), report, first))
	require.Equal(t, "ab", report.Tasks[0].Signature)

	require.NoError(t, Classify(t.Context(), report, Snapshot{Iteration: 3}))

	assert.Equal(t, ReasonCold, report.Tasks[0].ExecutionReason)
	assert.Zero(t, report.Tasks[0].Iteration)
	assert.Empty(t, report.Tasks[0].Signature)
}
