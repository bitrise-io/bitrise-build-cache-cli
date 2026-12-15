//go:build unit

package buildanalyzer_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
)

func TestReport_WriteJSON_MatchesMarshal(t *testing.T) {
	tricky := `"tasks":null,"tasks":[] <script>&</script> ` + "  \x00 \xff"
	task := func(key string) buildanalyzer.Task {
		return buildanalyzer.Task{
			Key: key, Target: "T", Tool: "Ld", StartedAt: time.Unix(1, 0).UTC(), Duration: time.Second,
			Planned: true, Ran: true, Inputs: []string{"/^src/a"}, Outputs: []string{"/^dd/b"}, Args: []string{tricky},
			Priority: 2, ManifestKey: "P2:" + key, ExecutionReason: "rule-value-changed", Iteration: 3,
			Signature: "ab", UpstreamChangedCount: 1, RootCause: true, ChangeCauseKeys: []string{tricky},
			ChangeCauseKeysTruncated: true, ValueChanged: true, ValueHash: "cd",
		}
	}
	full := buildanalyzer.Report{
		Partial:  buildanalyzer.PartialBuildDBMissing,
		Unjoined: []string{tricky},
		Build:    buildanalyzer.BuildMeta{Title: tricky, Scheme: `"tasks":null`, Duration: time.Minute},
		Tasks:    []buildanalyzer.Task{task("a"), task(tricky), {}},
		Dependencies: []buildanalyzer.Dependency{
			{From: tricky, To: `"tasks":null`},
		},
		RootCauseKeys:             []string{`"tasks":null`},
		InputFiles:                []buildanalyzer.InputFile{{Path: tricky, Readers: 1}},
		InputFilesTruncated:       true,
		InputFileHashesIncomplete: true,
	}

	tests := map[string]buildanalyzer.Report{
		"zero":           {},
		"nil tasks":      {Build: buildanalyzer.BuildMeta{Title: tricky}, RootCauseKeys: []string{"k"}},
		"empty tasks":    {Tasks: []buildanalyzer.Task{}, RootCauseKeys: []string{"k"}},
		"one zero task":  {Tasks: []buildanalyzer.Task{{}}},
		"tricky strings": full,
	}
	for name, rep := range tests {
		t.Run(name, func(t *testing.T) {
			want, err := json.Marshal(rep)
			require.NoError(t, err)

			var got bytes.Buffer
			require.NoError(t, rep.WriteJSON(&got))

			assert.Equal(t, string(want), got.String())
		})
	}
}

type failingWriter struct{ after, writes int }

func (w *failingWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.after == 0 {
		return 0, errors.New("disk full")
	}
	w.after--

	return len(p), nil
}

func TestReport_WriteJSON_ReturnsTheWriterError(t *testing.T) {
	rep := buildanalyzer.Report{Tasks: []buildanalyzer.Task{{Key: "a"}, {Key: "b"}}}

	counted := &failingWriter{after: math.MaxInt}
	require.NoError(t, rep.WriteJSON(counted))
	require.Equal(t, len(rep.Tasks)+4, counted.writes, "one Write per task, plus before, [, ] and after")

	for after := range counted.writes {
		require.ErrorContains(t, rep.WriteJSON(&failingWriter{after: after}), "disk full", "failing after %d writes", after)
	}
}
