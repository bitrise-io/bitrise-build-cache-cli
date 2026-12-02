//go:build unit

package buildanalyzer

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// layeredBuild is a build where every command reads fanIn outputs of the layer below; ranEvery picks which ran.
func layeredBuild(layers, width, fanIn, ranEvery int) (Report, Snapshot) {
	const iteration = 2

	snap := Snapshot{Iteration: iteration, Rules: map[string]RuleResult{}, Deps: map[string][]string{}}
	report := Report{}

	for l := range layers {
		for i := range width {
			manifestKey := fmt.Sprintf("P0:target-T%d:Compile %d", l, i)
			cmd := "C" + manifestKey
			out := fmt.Sprintf("N/out/%d/%d.o", l, i)

			ran := (l*width+i)%ranEvery == 0
			builtAt := int64(iteration)
			if !ran {
				builtAt = iteration - 1
			}

			snap.Rules[cmd] = RuleResult{Key: cmd, Iteration: builtAt}
			snap.Deps[out] = []string{cmd}

			if l > 0 {
				for j := range fanIn {
					snap.Deps[cmd] = append(snap.Deps[cmd], fmt.Sprintf("N/out/%d/%d.o", l-1, (i*7+j*13)%width))
				}
			}

			report.Tasks = append(report.Tasks, Task{Key: manifestKey, ManifestKey: manifestKey, Ran: ran})
		}
	}

	return report, snap
}

func TestClassify_UpstreamRanCountMatchesTransitiveWalk(t *testing.T) {
	report, snap := layeredBuild(12, 30, 3, 3)
	// A cycle and a Command-to-Command edge, which the walk must also handle.
	snap.Deps["CP0:target-T0:Compile 0"] = []string{"N/out/11/0.o", "CP0:target-T5:Compile 3"}

	require.NoError(t, Classify(t.Context(), &report, snap))

	checked := 0
	for _, task := range report.Tasks {
		if task.ExecutionReason != ReasonRanThisBuild {
			continue
		}

		want := len(UpstreamRanCommands(snap, "C"+task.ManifestKey))
		assert.Equal(t, want, task.UpstreamRanCount, task.Key)
		assert.Equal(t, want == 0, task.RootCause, task.Key)
		checked++
	}

	assert.Greater(t, checked, 100)
}

func TestClassify_StopsOnCancelledContext(t *testing.T) {
	report, snap := layeredBuild(3, 10, 2, 1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := Classify(ctx, &report, snap)

	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, report.Tasks[0].ExecutionReason)
}

func BenchmarkClassify_CleanBuild(b *testing.B) {
	for _, size := range []struct{ layers, width int }{{20, 100}, {70, 200}} {
		b.Run(fmt.Sprintf("tasks=%d", size.layers*size.width), func(b *testing.B) {
			base, snap := layeredBuild(size.layers, size.width, 3, 1)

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
	report, snap := layeredBuild(3, 10, 2, 1)

	err := Classify(&stopAfter{Context: t.Context(), n: 20}, &report, snap)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	for _, task := range report.Tasks {
		assert.Empty(t, task.ExecutionReason, task.Key)
	}
}
