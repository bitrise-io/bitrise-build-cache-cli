//go:build unit

package buildanalyzer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/builddb"
)

func withPrior(t *testing.T, current, prior builddb.Snapshot) builddb.Snapshot {
	t.Helper()

	snap, err := current.WithPrior(prior)
	require.NoError(t, err)

	return snap
}

func TestClassify_ValueChangedIsARunThatChangedTheValue(t *testing.T) {
	snap := builddb.Snapshot{Iteration: 3, Rules: merge(
		rules(3, 3, "CChanged", "CUnlogged"),
		rules(3, 2, "CKept"),
		rules(2, 2, "CSkipped"),
	)}
	report := &Report{Tasks: []Task{
		{Key: "Changed", ManifestKey: "Changed", Ran: true},
		{Key: "Unlogged", ManifestKey: "Unlogged"},
		{Key: "Kept", ManifestKey: "Kept", Ran: true},
		{Key: "Skipped", ManifestKey: "Skipped"},
		{Key: "NeverBuilt", ManifestKey: "NeverBuilt", Ran: true},
	}}

	require.NoError(t, Classify(t.Context(), report, snap))

	for _, task := range report.Tasks {
		want := task.Key == "Changed" || task.Key == "Unlogged"
		assert.Equal(t, want, task.ValueChanged, task.Key)
		assert.Empty(t, task.PriorValueHash, "no prior to hash")
	}

	first := ranTasks("A")
	require.NoError(t, Classify(t.Context(), first, builddb.Snapshot{Iteration: 1, Rules: rules(1, 1, "CA")}))
	assert.False(t, first.Tasks[0].ValueChanged, "a first build changes every value")
}

func TestClassify_ValueHashesNeedAPrior(t *testing.T) {
	current := builddb.Snapshot{Iteration: 2, Rules: map[string]builddb.RuleResult{
		"CA":    {Key: "CA", Iteration: 2, ComputedAt: 2, Signature: []byte{1}, Value: []byte{1, 2, 3, 4, 0xbb, 0}},
		"CKept": {Key: "CKept", Iteration: 1, ComputedAt: 1},
	}}
	prior := builddb.Snapshot{Iteration: 1, Rules: map[string]builddb.RuleResult{
		"CA":    {Key: "CA", Iteration: 1, ComputedAt: 1, Signature: []byte{1}, Value: []byte{1, 2, 3, 4, 0xaa, 0}},
		"CKept": {Key: "CKept", Iteration: 1, ComputedAt: 1},
	}}
	report := ranTasks("A")

	require.NoError(t, Classify(t.Context(), report, withPrior(t, current, prior)))

	task := report.Tasks[0]
	assert.Equal(t, ReasonRanThisBuild, task.ExecutionReason)
	assert.True(t, task.ValueChanged)
	assert.Equal(t, "0c1e1c1c8203f5b1", task.PriorValueHash)
	assert.Equal(t, "b709ac05da003fb5", task.CurrentValueHash)
	assert.False(t, task.SignatureChanged, "the command's definition did not change")
	assert.Empty(t, task.PriorSignature)

	require.NoError(t, Classify(t.Context(), report, current))

	task = report.Tasks[0]
	assert.True(t, task.ValueChanged)
	assert.Empty(t, task.PriorValueHash)
	assert.Empty(t, task.CurrentValueHash)
}

func TestClassify_SignatureChangedFromTheSignature(t *testing.T) {
	current := builddb.Snapshot{Iteration: 2, Rules: map[string]builddb.RuleResult{
		"CA":    {Key: "CA", Iteration: 2, ComputedAt: 1, Signature: []byte{0, 0, 0, 0, 0, 0, 0, 2}, Value: []byte{7}},
		"CKept": {Key: "CKept", Iteration: 1, ComputedAt: 1},
	}}
	prior := builddb.Snapshot{Iteration: 1, Rules: map[string]builddb.RuleResult{
		"CA":    {Key: "CA", Iteration: 1, ComputedAt: 1, Signature: []byte{0, 0, 0, 0, 0, 0, 0, 1}, Value: []byte{7}},
		"CKept": {Key: "CKept", Iteration: 1, ComputedAt: 1},
	}}
	report := ranTasks("A")

	require.NoError(t, Classify(t.Context(), report, withPrior(t, current, prior)))

	task := report.Tasks[0]
	assert.True(t, task.SignatureChanged)
	assert.Equal(t, "0000000000000001", task.PriorSignature)
	assert.Equal(t, "0000000000000002", task.Signature)
	assert.False(t, task.ValueChanged, "the rerun reproduced the value")
	assert.Empty(t, task.PriorValueHash)
	assert.Equal(t, ReasonRanThisBuild, task.ExecutionReason, "a changed signature is no reason of its own")
}

func TestClassify_NewTaskIsARanTaskThePriorHasNoRowFor(t *testing.T) {
	current := builddb.Snapshot{Iteration: 2, Rules: merge(rules(2, 2, "CNew", "CKnown", "CUnlogged"), rules(1, 1, "CSkipped"))}
	prior := builddb.Snapshot{Iteration: 1, Rules: merge(rules(1, 1, "CKnown", "CSkipped"))}
	report := &Report{Tasks: []Task{
		{Key: "New", ManifestKey: "New", Ran: true},
		{Key: "Known", ManifestKey: "Known", Ran: true},
		{Key: "Unlogged", ManifestKey: "Unlogged"},
		{Key: "Skipped", ManifestKey: "Skipped"},
		{Key: "NeverBuilt", ManifestKey: "NeverBuilt", Ran: true},
	}}

	require.NoError(t, Classify(t.Context(), report, withPrior(t, current, prior)))

	assert.Equal(t, ReasonNewTask, report.Tasks[0].ExecutionReason)
	assert.True(t, report.Tasks[0].ValueChanged, "its first value is new")
	assert.Empty(t, report.Tasks[0].PriorValueHash, "no prior value to hash")
	assert.Equal(t, ReasonRanThisBuild, report.Tasks[1].ExecutionReason)
	assert.Equal(t, ReasonRanUnlogged, report.Tasks[2].ExecutionReason, "new-task needs a log section")
	assert.Equal(t, ReasonSkippedUpToDate, report.Tasks[3].ExecutionReason)
	assert.Equal(t, ReasonNeverBuilt, report.Tasks[4].ExecutionReason)

	require.NoError(t, Classify(t.Context(), report, current))
	assert.Equal(t, ReasonRanThisBuild, report.Tasks[0].ExecutionReason, "no prior, no new-task")
}

func TestClassify_DiffsASharedRuleOnceForAllItsTasks(t *testing.T) {
	current := builddb.Snapshot{Iteration: 2, Rules: merge(
		map[string]builddb.RuleResult{"CDriver": {Key: "CDriver", Iteration: 2, ComputedAt: 2, Signature: []byte{2}, Value: []byte{2}}},
		rules(2, 2, "CNew"),
		rules(1, 1, "CKept"),
	)}
	prior := builddb.Snapshot{Iteration: 1, Rules: merge(
		map[string]builddb.RuleResult{"CDriver": {Key: "CDriver", Iteration: 1, ComputedAt: 1, Signature: []byte{1}, Value: []byte{1}}},
		rules(1, 1, "CKept"),
	)}
	report := &Report{Tasks: []Task{
		{Key: "Driver", ManifestKey: "Driver", Ran: true},
		{Key: "Compile a.swift", ManifestKey: "Driver", Ran: true},
		{Key: "Compile b.swift", ManifestKey: "Driver", Ran: true},
		{Key: "New", ManifestKey: "New", Ran: true},
		{Key: "New, unlogged", ManifestKey: "New"},
	}}

	require.NoError(t, Classify(t.Context(), report, withPrior(t, current, prior)))

	driver := report.Tasks[0]
	require.NotEmpty(t, driver.PriorValueHash)
	require.True(t, driver.SignatureChanged)
	for _, sub := range report.Tasks[1:3] {
		sub.Key = driver.Key
		assert.Equal(t, driver, sub)
	}

	assert.Equal(t, ReasonNewTask, report.Tasks[3].ExecutionReason)
	assert.Equal(t, ReasonRanUnlogged, report.Tasks[4].ExecutionReason, "new-task is each task's own")
	assert.True(t, report.Tasks[4].RootCause)

	diffs := priorDiffs{prior: prior.Rules, byRule: map[string]priorDiff{}}
	task, rule := report.Tasks[1], current.Rules["CDriver"]
	allocs := testing.AllocsPerRun(10, func() { diffs.apply(&task, "CDriver", rule) })
	assert.Zero(t, allocs, "only a rule's first task hashes its values")
}

func TestClassify_ARuleNewSinceThePriorIsARootCauseWithNoCauses(t *testing.T) {
	current := builddb.Snapshot{
		Iteration: 2,
		Rules:     merge(rules(2, 2, "CKnown", "N/obj/known.o", "CNew", "N/obj/new.o", "CDown"), rules(1, 1, "CKept")),
		Deps: map[string][]string{
			"N/obj/known.o": {"CKnown"},
			"CNew":          {"N/obj/known.o"},
			"N/obj/new.o":   {"CNew"},
			"CDown":         {"N/obj/new.o"},
		},
	}
	prior := builddb.Snapshot{Iteration: 1, Rules: rules(1, 1, "CKnown", "N/obj/known.o", "CDown", "CKept")}

	for reason, logged := range map[ExecutionReason]bool{ReasonNewTask: true, ReasonRanUnlogged: false} {
		t.Run(string(reason), func(t *testing.T) {
			report := ranTasks("Known", "New", "Down")
			report.Tasks[1].Ran = logged

			require.NoError(t, Classify(t.Context(), report, withPrior(t, current, prior)))

			newTask, down := report.Tasks[1], report.Tasks[2]
			require.Equal(t, reason, newTask.ExecutionReason)
			assert.True(t, newTask.RootCause)
			assert.Zero(t, newTask.UpstreamChangedCount, "a changed input did not make it run")
			assert.Empty(t, newTask.ChangeCauseKeys)
			assert.False(t, newTask.ChangeCauseKeysTruncated)
			assert.Equal(t, []string{"New"}, down.ChangeCauseKeys, "its downstream still names it")
			assert.Equal(t, 2, down.UpstreamChangedCount)
			assert.Equal(t, []string{"Known", "New"}, report.RootCauseKeys)
		})
	}

	report := ranTasks("Known", "New", "Down")
	report.Tasks[1].Ran = false

	require.NoError(t, Classify(t.Context(), report, current))

	assert.False(t, report.Tasks[1].RootCause, "without a prior it is not known to be new")
	assert.Equal(t, []string{"Known"}, report.Tasks[1].ChangeCauseKeys)

	first := ranTasks("A")
	// A first build reruns every rule, so only a NULL built_at's 0 is a kept row WithPrior can check.
	firstSnap := withPrior(t, builddb.Snapshot{Iteration: 1, Rules: merge(rules(1, 1, "CA"), rules(0, 0, "CNull"))}, builddb.Snapshot{Rules: rules(0, 0, "CNull")})
	require.NotNil(t, firstSnap.Prior())

	require.NoError(t, Classify(t.Context(), first, firstSnap))

	assert.Equal(t, ReasonRanThisBuild, first.Tasks[0].ExecutionReason, "a build.db's first build is not diffed")
	assert.False(t, first.Tasks[0].RootCause)
	assert.Empty(t, first.RootCauseKeys)
}

func TestClassify_RerunClearsThePriorDiff(t *testing.T) {
	current := builddb.Snapshot{
		Iteration: 2,
		Rules: map[string]builddb.RuleResult{
			"CA":    {Key: "CA", Iteration: 2, ComputedAt: 2, Signature: []byte{2}, Value: []byte{2}},
			"CKept": {Key: "CKept", Iteration: 1, ComputedAt: 1},
		},
	}
	prior := builddb.Snapshot{Iteration: 1, Rules: map[string]builddb.RuleResult{
		"CA":    {Key: "CA", Iteration: 1, ComputedAt: 1, Signature: []byte{1}, Value: []byte{1}},
		"CKept": {Key: "CKept", Iteration: 1, ComputedAt: 1},
	}}
	report := ranTasks("A")

	require.NoError(t, Classify(t.Context(), report, withPrior(t, current, prior)))
	require.NotEmpty(t, report.Tasks[0].PriorValueHash)
	require.True(t, report.Tasks[0].SignatureChanged)

	require.NoError(t, Classify(t.Context(), report, current))

	task := report.Tasks[0]
	assert.Empty(t, task.PriorValueHash)
	assert.Empty(t, task.CurrentValueHash)
	assert.False(t, task.SignatureChanged)
	assert.Empty(t, task.PriorSignature)

	require.NoError(t, Classify(t.Context(), report, builddb.Snapshot{Iteration: 2}))
	assert.False(t, report.Tasks[0].ValueChanged)
}
