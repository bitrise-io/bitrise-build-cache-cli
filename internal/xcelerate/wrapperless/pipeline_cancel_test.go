//go:build unit

package wrapperless

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/analytics"
)

const pipelineLogUUID = "2DDBC2EC-3E69-4EBE-AAAB-7DD0520BF9F6"

type capturePutter struct {
	calls []analytics.Invocation
}

func (c *capturePutter) PutInvocation(inv analytics.Invocation) error {
	c.calls = append(c.calls, inv)

	return nil
}

func writeRootTailLog(t *testing.T, flags, result string) string {
	t.Helper()
	body := `SLF013#31"3 hits / 4 cacheable tasks (75%)-0(0#--` + flags + `---36"` + pipelineLogUUID + result + `-0(0#`

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, err := gz.Write([]byte(body))
	require.NoError(t, err)
	require.NoError(t, gz.Close())

	path := filepath.Join(t.TempDir(), pipelineLogUUID+".xcactivitylog")
	require.NoError(t, os.WriteFile(path, buf.Bytes(), 0o644)) //nolint:gosec // test file

	return path
}

func TestPipeline_OnBucketReady_CancelFromXCActivityLog(t *testing.T) {
	cases := []struct {
		name          string
		logPath       string
		success       bool
		wantSuccess   bool
		wantCancelled bool
		wantError     string
		wantHitRate   float32
	}{
		{
			name:          "cancelled log overrides manifest success",
			logPath:       writeRootTailLog(t, "1#1#0#0#", `13"Build stopped`),
			success:       true,
			wantCancelled: true,
			wantError:     "cancelled by user",
			wantHitRate:   0.75,
		},
		{
			name:        "successful log keeps manifest success",
			logPath:     writeRootTailLog(t, "0#0#0#0#", `15"Build succeeded`),
			success:     true,
			wantSuccess: true,
			wantHitRate: 0.75,
		},
		{
			name:        "failed log keeps manifest failure",
			logPath:     writeRootTailLog(t, "1#0#0#0#", `12"Build failed`),
			wantError:   "xcode build failed",
			wantHitRate: 0.75,
		},
		{
			name:        "unknown cancel state keeps manifest success",
			logPath:     filepath.Join(t.TempDir(), pipelineLogUUID+".xcactivitylog"),
			success:     true,
			wantSuccess: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			putter := &capturePutter{}
			p := &Pipeline{Emitter: &Emitter{Client: putter}} //nolint:exhaustruct

			p.onBucketReady(Bucket{ //nolint:exhaustruct
				InvocationID:      "inv-1",
				StartAt:           time.Unix(1, 0),
				Success:           tc.success,
				SuccessKnown:      true,
				Reason:            BucketReasonEndMatched,
				XCActivityLogPath: tc.logPath,
			})

			require.Len(t, putter.calls, 1)
			inv := putter.calls[0]
			assert.Equal(t, tc.wantSuccess, inv.Success)
			assert.Equal(t, tc.wantCancelled, inv.Cancelled)
			assert.Equal(t, tc.wantError, inv.Error)
			assert.InDelta(t, tc.wantHitRate, inv.HitRate, 0.001)
		})
	}
}

func TestPipeline_OnBucketReady_CancelNormalisesPersistedBucket(t *testing.T) {
	pending := filepath.Join(t.TempDir(), "pending-enriched.ndjson")
	p := &Pipeline{ //nolint:exhaustruct
		Emitter:  &Emitter{PendingEnrichedPath: pending}, //nolint:exhaustruct
		putQueue: make(chan putJob),
	}

	p.onBucketReady(Bucket{ //nolint:exhaustruct
		InvocationID:      "inv-1",
		Success:           true,
		Reason:            BucketReasonEndMatched,
		XCActivityLogPath: writeRootTailLog(t, "1#1#0#0#", `13"Build stopped`),
	})

	raw, err := os.ReadFile(pending)
	require.NoError(t, err)

	var payload Payload
	require.NoError(t, json.Unmarshal(bytes.TrimSpace(raw), &payload))
	assert.True(t, payload.Bucket.Cancelled)
	assert.False(t, payload.Bucket.Success)
	assert.True(t, payload.Bucket.SuccessKnown)
}

type captureChildStats struct {
	calls []ChildStats
}

func (c *captureChildStats) WriteChildStats(stats ChildStats) error {
	c.calls = append(c.calls, stats)

	return nil
}

func TestPipeline_OnBucketReady_CancelledChildStatsAreFailed(t *testing.T) {
	stats := &captureChildStats{}
	p := &Pipeline{Emitter: &Emitter{Client: &capturePutter{}, ChildStats: stats}} //nolint:exhaustruct

	p.onBucketReady(Bucket{ //nolint:exhaustruct
		InvocationID:       "inv-1",
		Success:            true,
		SuccessKnown:       true,
		Reason:             BucketReasonEndMatched,
		XCActivityLogPath:  writeRootTailLog(t, "1#1#0#0#", `13"Build stopped`),
		ParentInvocationID: "rn-parent",
	})

	require.Len(t, stats.calls, 1)
	assert.True(t, stats.calls[0].Failed, "a cancelled child must not count as a successful one in the parent roll-up")
	assert.Equal(t, HitStats{Rate: 0.75, Hits: 3, Total: 4}, stats.calls[0].HitStats)
}
