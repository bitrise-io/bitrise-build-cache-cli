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

	// A full 8-byte signature, so each task pays the hex encoding a real row does.
	signature := []byte{0x9f, 0xc2, 0xe7, 0x15, 0x83, 0xcb, 0xe7, 0xbe}
	snap := builddb.Snapshot{Iteration: iteration, Rules: make(map[string]builddb.RuleResult, n)}
	report := Report{Tasks: make([]Task, 0, n)}

	for i := range n {
		manifestKey := fmt.Sprintf("P0:target-T%d:Compile %d", i/100, i)
		key := builddb.CommandKey(manifestKey)
		snap.Rules[key] = builddb.RuleResult{Key: key, Iteration: iteration, Signature: signature}
		report.Tasks = append(report.Tasks, Task{Key: manifestKey, ManifestKey: manifestKey, Ran: true})
	}

	return report, snap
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
