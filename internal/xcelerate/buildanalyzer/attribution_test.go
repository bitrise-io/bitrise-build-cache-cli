//go:build unit

package buildanalyzer

import (
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/builddb"
)

// ranTasks is a report of logged tasks, one per manifest key, each task keyed by it.
func ranTasks(manifestKeys ...string) *Report {
	report := &Report{taskKeys: map[string]string{}}
	for _, key := range manifestKeys {
		report.Tasks = append(report.Tasks, Task{Key: key, ManifestKey: key, Ran: true})
		report.taskKeys[key] = key
	}

	return report
}

// rules gives each key a row built at builtAt whose value last changed at computedAt.
func rules(builtAt, computedAt int64, keys ...string) map[string]builddb.RuleResult {
	out := make(map[string]builddb.RuleResult, len(keys))
	for _, key := range keys {
		out[key] = builddb.RuleResult{Key: key, Iteration: builtAt, ComputedAt: computedAt}
	}

	return out
}

func merge(sets ...map[string]builddb.RuleResult) map[string]builddb.RuleResult {
	out := map[string]builddb.RuleResult{}
	for _, set := range sets {
		maps.Copy(out, set)
	}

	return out
}

func TestClassify_AttributesARerunToTheChangedCommandsUpstream(t *testing.T) {
	snap := builddb.Snapshot{
		Iteration: 2,
		Rules:     rules(2, 2, "CA", "CB", "CC", "N/src/a.swift", "N/obj/a.o", "N/obj/b.o"),
		Deps: map[string][]string{
			"CA":        {"N/src/a.swift"},
			"N/obj/a.o": {"CA"},
			"CB":        {"N/obj/a.o"},
			"N/obj/b.o": {"CB"},
			"CC":        {"N/obj/b.o"},
		},
	}
	report := ranTasks("A", "B", "C")

	require.NoError(t, Classify(t.Context(), report, snap))

	a, b, c := report.Tasks[0], report.Tasks[1], report.Tasks[2]
	assert.True(t, a.RootCause, "only a source file changed under A")
	assert.Zero(t, a.UpstreamChangedCount)
	assert.Empty(t, a.ChangeCauseKeys)
	assert.False(t, b.RootCause)
	assert.Equal(t, 1, b.UpstreamChangedCount)
	assert.Equal(t, []string{"A"}, b.ChangeCauseKeys)
	assert.Equal(t, 2, c.UpstreamChangedCount, "A reached C through B")
	assert.Equal(t, []string{"B"}, c.ChangeCauseKeys, "the nearest cause only")
	assert.Equal(t, []string{"A"}, report.RootCauseKeys)
}

func TestClassify_ARerunThatKeptItsValueCausesNothing(t *testing.T) {
	for name, snap := range map[string]builddb.Snapshot{
		// An always-run script phase: it and its output ran, neither changed.
		"producer kept its value": {
			Iteration: 2,
			Rules:     merge(rules(2, 1, "CLint", "N/obj/lint.stamp"), rules(2, 2, "CC")),
			Deps:      map[string][]string{"N/obj/lint.stamp": {"CLint"}, "CC": {"N/obj/lint.stamp"}},
		},
		// A swiftmodule the driver rewrote byte for byte.
		"output kept its value": {
			Iteration: 2,
			Rules:     merge(rules(2, 2, "CLint", "CC"), rules(2, 1, "N/obj/lint.stamp")),
			Deps:      map[string][]string{"N/obj/lint.stamp": {"CLint"}, "CC": {"N/obj/lint.stamp"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			report := ranTasks("Lint", "C")

			require.NoError(t, Classify(t.Context(), report, snap))

			c := report.Tasks[1]
			assert.Equal(t, ReasonRanThisBuild, c.ExecutionReason)
			assert.True(t, c.RootCause)
			assert.Zero(t, c.UpstreamChangedCount)
			assert.Empty(t, c.ChangeCauseKeys)
			assert.Equal(t, []string{"C", "Lint"}, report.RootCauseKeys)
		})
	}
}

func TestClassify_WalksThroughEveryKindOfChangedInput(t *testing.T) {
	// A Copy of a driver's output reads it as a directory tree: N(dir/) -> S -> D -> N -> C.
	snap := builddb.Snapshot{
		Iteration: 5,
		Rules:     rules(5, 5, "CRequirements", "N/obj/x.abi.json", "D/obj/x.abi.json", "S\x00/obj/x.abi.json", "N/obj/x.abi.json/", "CCopy"),
		Deps: map[string][]string{
			"N/obj/x.abi.json":     {"CRequirements"},
			"D/obj/x.abi.json":     {"N/obj/x.abi.json"},
			"S\x00/obj/x.abi.json": {"D/obj/x.abi.json"},
			"N/obj/x.abi.json/":    {"S\x00/obj/x.abi.json"},
			"CCopy":                {"N/obj/x.abi.json/"},
		},
	}
	report := ranTasks("Requirements", "Copy")

	require.NoError(t, Classify(t.Context(), report, snap))

	assert.Equal(t, []string{"Requirements"}, report.Tasks[1].ChangeCauseKeys)
	assert.Equal(t, 1, report.Tasks[1].UpstreamChangedCount)
	assert.Equal(t, []string{"Requirements"}, report.RootCauseKeys)
}

func TestClassify_WalksThroughACommandNoTaskRepresents(t *testing.T) {
	snap := builddb.Snapshot{
		Iteration: 2,
		Rules:     rules(2, 2, "CA", "CGate", "CT", "N/src/a.swift", "N/obj/a.o", "N<gate>"),
		Deps: map[string][]string{
			"CA":        {"N/src/a.swift"},
			"N/obj/a.o": {"CA"},
			"CGate":     {"N/obj/a.o"},
			"N<gate>":   {"CGate"},
			"CT":        {"N<gate>"},
		},
	}
	report := ranTasks("A", "T")

	require.NoError(t, Classify(t.Context(), report, snap))

	task := report.Tasks[1]
	assert.False(t, task.RootCause)
	assert.Equal(t, 2, task.UpstreamChangedCount, "the Gate counts too")
	assert.Equal(t, []string{"A"}, task.ChangeCauseKeys)
	assert.Equal(t, []string{"A"}, report.RootCauseKeys)
}

func TestClassify_NamesARootNoTaskRepresentsByItsManifestKey(t *testing.T) {
	snap := builddb.Snapshot{
		Iteration: 2,
		Rules:     merge(rules(2, 2, "CGate", "CT", "N<gate>"), rules(1, 1, "N/unchanged")),
		Deps: map[string][]string{
			"CGate":   {"N/unchanged"},
			"N<gate>": {"CGate"},
			"CT":      {"N<gate>"},
		},
	}
	report := ranTasks("T")

	require.NoError(t, Classify(t.Context(), report, snap))

	task := report.Tasks[0]
	assert.False(t, task.RootCause)
	assert.Equal(t, 1, task.UpstreamChangedCount)
	assert.Equal(t, []string{"Gate"}, task.ChangeCauseKeys)
	assert.Equal(t, []string{"Gate"}, report.RootCauseKeys)
}

func TestClassify_NamesTheRootsBeyondCommandsNoTaskRepresents(t *testing.T) {
	// T <- {A, Gate1}; Gate1 <- {B, Gate2}; Gate2 reran with no changed input.
	snap := builddb.Snapshot{
		Iteration: 3,
		Rules: merge(
			rules(3, 3, "CA", "CB", "CGate1", "CGate2", "CT", "N/src/a", "N/src/b", "N/a.o", "N/b.o", "N<g1>", "N<g2>"),
			rules(1, 1, "N/unchanged"),
		),
		Deps: map[string][]string{
			"CA":     {"N/src/a"},
			"CB":     {"N/src/b"},
			"N/a.o":  {"CA"},
			"N/b.o":  {"CB"},
			"CGate2": {"N/unchanged"},
			"N<g2>":  {"CGate2"},
			"CGate1": {"N/b.o", "N<g2>"},
			"N<g1>":  {"CGate1"},
			"CT":     {"N/a.o", "N<g1>"},
		},
	}
	report := ranTasks("A", "B", "T")

	require.NoError(t, Classify(t.Context(), report, snap))

	task := report.Tasks[2]
	assert.Equal(t, 4, task.UpstreamChangedCount)
	assert.Equal(t, []string{"A", "B", "Gate2"}, task.ChangeCauseKeys, "Gate1 is walked through, not named")
	assert.Equal(t, []string{"A", "B", "Gate2"}, report.RootCauseKeys)
}

func TestClassify_CountsEachUpstreamCommandOnce(t *testing.T) {
	snap := builddb.Snapshot{
		Iteration: 3,
		Rules:     rules(3, 3, "CA", "CB", "CC", "CD", "NA1", "NA2", "NB", "NC"),
		Deps: map[string][]string{
			"NA1": {"CA"}, "NA2": {"CA"},
			"CB": {"NA1"}, "CC": {"NA2"},
			"NB": {"CB"}, "NC": {"CC"},
			// Two intermediates resolve to one producer.
			"CD": {"NB", "NC", "NA1", "NA2"},
		},
	}
	report := ranTasks("D", "A", "B", "C")

	require.NoError(t, Classify(t.Context(), report, snap))

	assert.Equal(t, 3, report.Tasks[0].UpstreamChangedCount)
	assert.Equal(t, []string{"A", "B", "C"}, report.Tasks[0].ChangeCauseKeys)
}

func TestClassify_AttributionEndsOnACycle(t *testing.T) {
	snap := builddb.Snapshot{
		Iteration: 2,
		Rules:     rules(2, 2, "CA", "CB", "NA", "NB"),
		Deps:      map[string][]string{"NA": {"CA"}, "NB": {"CB"}, "CA": {"NA", "NB"}, "CB": {"NA"}},
	}
	report := ranTasks("A", "B")

	require.NoError(t, Classify(t.Context(), report, snap))

	assert.Equal(t, 1, report.Tasks[0].UpstreamChangedCount)
	assert.Equal(t, []string{"B"}, report.Tasks[0].ChangeCauseKeys, "a task is not its own cause")
}

func TestClassify_ACycleNoTaskRepresentsStillNamesACause(t *testing.T) {
	snap := builddb.Snapshot{
		Iteration: 2,
		Rules:     rules(2, 2, "CG1", "CG2", "CT", "N<g1>", "N<g2>"),
		Deps:      map[string][]string{"N<g1>": {"CG1"}, "N<g2>": {"CG2"}, "CG1": {"N<g2>"}, "CG2": {"N<g1>"}, "CT": {"N<g1>"}},
	}
	report := ranTasks("T")

	require.NoError(t, Classify(t.Context(), report, snap))

	assert.Equal(t, 2, report.Tasks[0].UpstreamChangedCount)
	assert.Equal(t, []string{"G1"}, report.Tasks[0].ChangeCauseKeys, "the nearest stands in, as nothing upstream is a root")
	assert.Empty(t, report.RootCauseKeys)
}

func TestClassify_AttributesNothingOnABuildDBsFirstBuild(t *testing.T) {
	snap := builddb.Snapshot{
		Iteration: 1,
		Rules:     rules(1, 1, "CA", "CB", "N/obj/a.o"),
		Deps:      map[string][]string{"N/obj/a.o": {"CA"}, "CB": {"N/obj/a.o"}},
	}
	report := ranTasks("A", "B")
	report.Tasks = append(report.Tasks, Task{Key: "Unlogged", ManifestKey: "A"})

	require.NoError(t, Classify(t.Context(), report, snap))

	for _, task := range report.Tasks {
		assert.Contains(t, []ExecutionReason{ReasonRanThisBuild, ReasonRanUnlogged}, task.ExecutionReason, task.Key)
		assert.False(t, task.RootCause, task.Key)
		assert.Zero(t, task.UpstreamChangedCount, task.Key)
		assert.Empty(t, task.ChangeCauseKeys, task.Key)
	}
	assert.Empty(t, report.RootCauseKeys)
}

func TestClassify_FlagsATruncatedChangeCauseKeys(t *testing.T) {
	for _, n := range []int{keyListLimit, keyListLimit + 2} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			snap := builddb.Snapshot{Iteration: 2, Rules: rules(2, 2, "Cleaf"), Deps: map[string][]string{}}
			report := ranTasks("leaf")
			for i := range n {
				command, node := fmt.Sprintf("dep%02d", i), fmt.Sprintf("N/obj/%02d.o", i)
				snap.Rules[builddb.CommandKey(command)] = builddb.RuleResult{Key: builddb.CommandKey(command), Iteration: 2, ComputedAt: 2}
				snap.Rules[node] = builddb.RuleResult{Key: node, Iteration: 2, ComputedAt: 2}
				snap.Deps[node] = []string{builddb.CommandKey(command)}
				snap.Deps["Cleaf"] = append(snap.Deps["Cleaf"], node)
				report.taskKeys[command] = command
			}

			require.NoError(t, Classify(t.Context(), report, snap))

			leaf := report.Tasks[0]
			require.Len(t, leaf.ChangeCauseKeys, keyListLimit)
			assert.Equal(t, "dep00", leaf.ChangeCauseKeys[0])
			assert.Equal(t, "dep09", leaf.ChangeCauseKeys[keyListLimit-1])
			assert.Equal(t, n > keyListLimit, leaf.ChangeCauseKeysTruncated)
			assert.Equal(t, n, leaf.UpstreamChangedCount)
		})
	}
}

func TestClassify_ListsARootNoTaskRepresentsPastTheCauseCut(t *testing.T) {
	deps := make([]string, keyListLimit)
	for i := range deps {
		deps[i] = fmt.Sprintf("dep%02d", i)
	}
	report := ranTasks(append([]string{"leaf"}, deps...)...)
	snap := builddb.Snapshot{
		Iteration: 2,
		Rules:     rules(2, 2, "Cleaf", "CzzGate", "N<gate>"),
		Deps:      map[string][]string{"N<gate>": {"CzzGate"}, "Cleaf": {"N<gate>"}},
	}
	for _, command := range deps {
		node := "N/obj/" + command + ".o"
		maps.Copy(snap.Rules, rules(2, 2, builddb.CommandKey(command), node))
		snap.Deps[node] = []string{builddb.CommandKey(command)}
		snap.Deps["Cleaf"] = append(snap.Deps["Cleaf"], node)
	}

	require.NoError(t, Classify(t.Context(), report, snap))

	leaf := report.Tasks[0]
	assert.Equal(t, deps, leaf.ChangeCauseKeys, "zzGate sorts last and is cut")
	assert.True(t, leaf.ChangeCauseKeysTruncated)
	assert.Equal(t, keyListLimit+1, leaf.UpstreamChangedCount)
	assert.Equal(t, append(slices.Clone(deps), "zzGate"), report.RootCauseKeys)
}

func TestClassify_AttributesOnlyRulesThatRanThisBuild(t *testing.T) {
	snap := builddb.Snapshot{
		Iteration: 4,
		Rules:     merge(rules(4, 4, "CA", "NA", "CUnlogged"), rules(2, 2, "CSkipped")),
		Deps:      map[string][]string{"NA": {"CA"}, "CUnlogged": {"NA"}, "CSkipped": {"NA"}},
	}
	report := ranTasks("A")
	report.Tasks = append(report.Tasks,
		Task{Key: "Unlogged", ManifestKey: "Unlogged"},
		Task{Key: "Skipped", ManifestKey: "Skipped"},
		Task{Key: "NeverBuilt", ManifestKey: "NeverBuilt", Ran: true},
	)

	require.NoError(t, Classify(t.Context(), report, snap))

	unlogged := report.Tasks[1]
	assert.Equal(t, ReasonRanUnlogged, unlogged.ExecutionReason)
	assert.Equal(t, []string{"A"}, unlogged.ChangeCauseKeys)
	for _, task := range report.Tasks[2:] {
		assert.False(t, task.RootCause, task.Key)
		assert.Zero(t, task.UpstreamChangedCount, task.Key)
		assert.Empty(t, task.ChangeCauseKeys, task.Key)
	}
	assert.Equal(t, []string{"A"}, report.RootCauseKeys)
}
