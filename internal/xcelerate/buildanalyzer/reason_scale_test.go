//go:build unit

package buildanalyzer

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/builddb"
)

// ranBuild is a build of n tasks that all ran.
func ranBuild(n int) (Report, builddb.Snapshot) {
	const iteration = 2

	// A full 8-byte signature and a two-output command's 165-byte value: each task pays what a real row does.
	signature := []byte{0x9f, 0xc2, 0xe7, 0x15, 0x83, 0xcb, 0xe7, 0xbe}
	value := make([]byte, 165)
	snap := builddb.Snapshot{Iteration: iteration, Rules: make(map[string]builddb.RuleResult, n)}
	report := Report{Tasks: make([]Task, 0, n), taskKeys: make(map[string]string, n)}

	for i := range n {
		manifestKey := fmt.Sprintf("P0:target-T%d:Compile %d", i/100, i)
		key := builddb.CommandKey(manifestKey)
		snap.Rules[key] = builddb.RuleResult{Key: key, Iteration: iteration, Signature: signature, Value: value}
		report.Tasks = append(report.Tasks, Task{Key: manifestKey, ManifestKey: manifestKey, Ran: true})
		report.taskKeys[manifestKey] = manifestKey
	}

	return report, snap
}

// driverBuild is one swift driver's n sub-events, all backed by its rule; on Nuke 81 sub-events share a 10,805-byte value.
func driverBuild(n int) (Report, builddb.Snapshot) {
	const iteration = 2

	manifestKey := "P0:target-T0:SwiftDriver Compilation"
	key := builddb.CommandKey(manifestKey)
	snap := builddb.Snapshot{Iteration: iteration, Rules: map[string]builddb.RuleResult{
		key: {Key: key, Iteration: iteration, Value: make([]byte, 133*n)},
	}}
	report := Report{Tasks: make([]Task, 0, n)}

	for i := range n {
		report.Tasks = append(report.Tasks, Task{Key: fmt.Sprintf("SwiftCompile %d.swift", i), ManifestKey: manifestKey, Ran: true})
	}

	return report, snap
}

// layeredBuild is a build whose layers read the layer before through output nodes, some via a
// directory listing; a rule changes, reruns keeping its value, or is reused by its index.
func layeredBuild(layers, width, fanIn int) (Report, builddb.Snapshot) {
	const iteration = 3

	snap := builddb.Snapshot{Iteration: iteration, Rules: map[string]builddb.RuleResult{}, Deps: map[string][]string{}}
	report := Report{taskKeys: map[string]string{}}
	add := func(key string, n int) {
		builtAt, computedAt := int64(iteration), int64(iteration)
		switch n % 4 {
		case 1:
			computedAt = 1
		case 2:
			builtAt, computedAt = 1, 1
		}
		snap.Rules[key] = builddb.RuleResult{Key: key, Iteration: builtAt, ComputedAt: computedAt}
	}

	for layer := range layers {
		for i := range width {
			n := layer*width + i
			manifestKey := fmt.Sprintf("P0:target-T%d:Compile %d", layer, i)
			command, output := builddb.CommandKey(manifestKey), fmt.Sprintf("N/out/%d/%d.o", layer, i)
			add(command, n)
			add(output, n+i%5)
			snap.Deps[output] = []string{command}
			report.Tasks = append(report.Tasks, Task{Key: manifestKey, ManifestKey: manifestKey, Ran: snap.Rules[command].Iteration == iteration})
			report.taskKeys[manifestKey] = manifestKey

			if layer == 0 {
				continue
			}

			for k := range fanIn {
				input := fmt.Sprintf("N/out/%d/%d.o", layer-1, (i+k*7)%width)
				if k%3 == 2 {
					listing := "D" + input[1:]
					add(listing, n+k)
					snap.Deps[listing] = []string{input}
					input = listing
				}
				snap.Deps[command] = append(snap.Deps[command], input)
			}
		}
	}

	return report, snap
}

// everyThirdUnrepresented drops every third task, so its Command has no task, as a Gate.
func everyThirdUnrepresented(built Report) (Report, map[string]bool) {
	report := Report{taskKeys: map[string]string{}}
	unrepresented := map[string]bool{}
	for i, task := range built.Tasks {
		if i%3 == 0 {
			unrepresented[task.ManifestKey] = true

			continue
		}
		report.Tasks = append(report.Tasks, task)
		report.taskKeys[task.ManifestKey] = task.Key
	}

	return report, unrepresented
}

// changedUpstream is the plain walk Classify's index must agree with.
func changedUpstream(snap builddb.Snapshot, start string) map[string]bool {
	found, seen := map[string]bool{}, map[string]bool{start: true}

	var walk func(key string)
	walk = func(key string) {
		for _, dep := range snap.Deps[key] {
			if seen[dep] || snap.Rules[dep].ComputedAt != snap.Iteration {
				continue
			}

			seen[dep] = true
			if builddb.IsCommandKey(dep) {
				found[dep] = true
			}
			walk(dep)
		}
	}
	walk(start)

	return found
}

func TestClassify_UpstreamChangedCountMatchesAPlainWalk(t *testing.T) {
	report, snap := layeredBuild(12, 30, 4)
	// A cycle back from the last layer.
	first := "CP0:target-T0:Compile 0"
	snap.Deps[first] = append(snap.Deps[first], "N/out/11/0.o", "N/out/11/1.o", "N/out/11/3.o")

	require.NoError(t, Classify(t.Context(), &report, snap))

	attributed, roots := 0, 0
	for _, task := range report.Tasks {
		if snap.Rules[builddb.CommandKey(task.ManifestKey)].Iteration != snap.Iteration {
			assert.Zero(t, task.UpstreamChangedCount, task.Key)
			assert.False(t, task.RootCause, task.Key)

			continue
		}

		want := len(changedUpstream(snap, builddb.CommandKey(task.ManifestKey)))
		assert.Equal(t, want, task.UpstreamChangedCount, task.Key)
		assert.Equal(t, want == 0, task.RootCause, task.Key)
		assert.Equal(t, want == 0, len(task.ChangeCauseKeys) == 0, task.Key)
		attributed++
		if task.RootCause {
			roots++
		}
	}

	assert.Greater(t, attributed, 200)
	assert.Greater(t, roots, 30, "the fixture keeps unchanged reruns that explain nothing")
	assert.Less(t, roots, attributed-100)
}

func TestClassify_ANonZeroUpstreamCountAlwaysNamesACause(t *testing.T) {
	built, snap := layeredBuild(12, 30, 3)
	first := builddb.CommandKey("P0:target-T0:Compile 0")
	snap.Deps[first] = append(snap.Deps[first], "N/out/11/0.o", "N/out/11/1.o", "N/out/11/3.o")
	report, unrepresented := everyThirdUnrepresented(built)

	require.NoError(t, Classify(t.Context(), &report, snap))

	namedUnrepresented := 0
	for _, task := range report.Tasks {
		if task.UpstreamChangedCount == 0 {
			continue
		}

		assert.NotEmpty(t, task.ChangeCauseKeys, task.Key)
		for _, key := range task.ChangeCauseKeys {
			if !unrepresented[key] {
				continue
			}

			namedUnrepresented++
			assert.Empty(t, changedUpstream(snap, builddb.CommandKey(key)), "%q is named only as a root", key)
			assert.Contains(t, report.RootCauseKeys, key)
		}
	}
	assert.Positive(t, namedUnrepresented, "the fixture names roots no task represents")
}

func TestClassify_StopsOnCancelledContext(t *testing.T) {
	report, snap := ranBuild(30)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := Classify(ctx, &report, snap)

	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, report.Tasks[0].ExecutionReason)
}

func BenchmarkClassify_CleanBuild(b *testing.B) {
	for _, n := range []int{2000, 14000} {
		b.Run(fmt.Sprintf("tasks=%d", n), func(b *testing.B) {
			base, snap := ranBuild(n)

			for b.Loop() {
				report := base
				report.Tasks = append([]Task(nil), base.Tasks...)
				require.NoError(b, Classify(b.Context(), &report, snap))
			}
		})
	}
}

func BenchmarkClassify_OneDriversSubEvents(b *testing.B) {
	for _, n := range []int{100, 2000} {
		b.Run(fmt.Sprintf("tasks=%d", n), func(b *testing.B) {
			base, snap := driverBuild(n)

			for b.Loop() {
				report := base
				require.NoError(b, Classify(b.Context(), &report, snap))
			}
		})
	}
}

func BenchmarkClassify_Attribution(b *testing.B) {
	for _, width := range []int{100, 700} {
		b.Run(fmt.Sprintf("tasks=%d", 20*width), func(b *testing.B) {
			base, snap := layeredBuild(20, width, 4)

			for b.Loop() {
				report := base
				require.NoError(b, Classify(b.Context(), &report, snap))
			}
		})
	}
}

// BenchmarkClassify_AttributionEveryRuleChanged is the worst case: no walk stops at an unchanged input.
// Its every-third-unrepresented shape measures the naming walk through Commands no task represents.
func BenchmarkClassify_AttributionEveryRuleChanged(b *testing.B) {
	for _, shape := range []struct {
		layers, width           int
		everyThirdUnrepresented bool
	}{{20, 700, false}, {60, 250, false}, {150, 100, false}, {150, 100, true}} {
		name := fmt.Sprintf("layers=%d/width=%d", shape.layers, shape.width)
		if shape.everyThirdUnrepresented {
			name += "/every-third-unrepresented"
		}
		b.Run(name, func(b *testing.B) {
			base, snap := layeredBuild(shape.layers, shape.width, 4)
			for key, rule := range snap.Rules {
				rule.Iteration, rule.ComputedAt = snap.Iteration, snap.Iteration
				snap.Rules[key] = rule
			}
			for i := range base.Tasks {
				base.Tasks[i].Ran = true
			}
			if shape.everyThirdUnrepresented {
				base, _ = everyThirdUnrepresented(base)
			}

			for b.Loop() {
				report := base
				require.NoError(b, Classify(b.Context(), &report, snap))
			}
		})
	}
}

// stopAfter ends after n Err polls.
type stopAfter struct {
	context.Context //nolint:containedctx // test double

	n int
}

func (c *stopAfter) Err() error {
	c.n--
	if c.n < 0 {
		return context.DeadlineExceeded
	}

	return nil
}

func TestClassify_StoppedMidwayLeavesReportUntouched(t *testing.T) {
	report, snap := ranBuild(30)

	err := Classify(&stopAfter{Context: t.Context(), n: 20}, &report, snap)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	for _, task := range report.Tasks {
		assert.Empty(t, task.ExecutionReason, task.Key)
	}
}

func TestClassify_StoppedDuringTheLastTaskLeavesReportUntouched(t *testing.T) {
	report, snap := ranBuild(30)

	err := Classify(&stopAfter{Context: t.Context(), n: len(report.Tasks)}, &report, snap)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	for _, task := range report.Tasks {
		assert.Empty(t, task.ExecutionReason, task.Key)
	}
}
