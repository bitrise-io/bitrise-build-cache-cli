//go:build unit

package wrapperless

import (
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/blobstats"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcactivitylog"
)

// writeXCActivityLog writes a gzipped xcactivitylog carrying a
// CompilationCacheMetrics line the reader can parse.
func writeXCActivityLog(t *testing.T, dir, body string) string {
	t.Helper()
	path := filepath.Join(dir, "log.xcactivitylog")

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, err := gz.Write([]byte(body))
	require.NoError(t, err)
	require.NoError(t, gz.Close())

	require.NoError(t, os.WriteFile(path, buf.Bytes(), 0o644)) //nolint:gosec // test file

	return path
}

// OpCount is the successful-transfer count (hits), MissCount is the miss
// count. Total attempts = hits + misses.
func blobDownload(hits, miss int64) *blobstats.Snapshot {
	return &blobstats.Snapshot{
		Download: blobstats.DirectionSnapshot{OpCount: hits, MissCount: miss},
	}
}

func blobAndKVDownload(blobHits, blobMiss, kvHits, kvMiss int64) *blobstats.Snapshot {
	return &blobstats.Snapshot{
		Download: blobstats.DirectionSnapshot{OpCount: blobHits, MissCount: blobMiss},
		KV: &blobstats.ProtocolSnapshot{
			Download: blobstats.DirectionSnapshot{OpCount: kvHits, MissCount: kvMiss},
		},
	}
}

func TestComputeHitStats(t *testing.T) {
	dir := t.TempDir()
	logBody := "prelude\nnote: 3 hits / 4 cacheable tasks (75%)\ntail\n"
	logPath := writeXCActivityLog(t, dir, logBody)

	cases := []struct {
		name   string
		bucket Bucket
		want   HitStats
	}{
		{
			name:   "empty bucket yields zero",
			bucket: Bucket{},
			want:   HitStats{},
		},
		{
			name:   "blob-only: 8 hits + 2 misses = 0.8",
			bucket: Bucket{BlobStats: blobDownload(8, 2)},
			want:   HitStats{Rate: 0.8, Hits: 8, Total: 10},
		},
		{
			name:   "blob zero total stays zero",
			bucket: Bucket{BlobStats: blobDownload(0, 0)},
			want:   HitStats{},
		},
		{
			name:   "zero hits, many misses stays 0",
			bucket: Bucket{BlobStats: blobDownload(0, 5)},
			want:   HitStats{Rate: 0, Hits: 0, Total: 5},
		},
		{
			name: "blob+KV: KV overrides blob",
			// Blob is 8 hits + 2 misses = 0.8; KV is 2 hits + 2 misses = 0.5, wins.
			bucket: Bucket{BlobStats: blobAndKVDownload(8, 2, 2, 2)},
			want:   HitStats{Rate: 0.5, Hits: 2, Total: 4},
		},
		{
			name: "blob+KV with KV zero total: KV skipped, blob stays",
			// KV OpCount + MissCount == 0 so KV tier doesn't apply.
			bucket: Bucket{BlobStats: blobAndKVDownload(5, 5, 0, 0)},
			want:   HitStats{Rate: 0.5, Hits: 5, Total: 10},
		},
		{
			name: "blob+log: log overrides blob (0.75 vs 0.8)",
			bucket: Bucket{
				BlobStats:         blobDownload(8, 2),
				XCActivityLogPath: logPath,
			},
			want: HitStats{Rate: 0.75, Hits: 3, Total: 4},
		},
		{
			name: "blob+KV+log: log overrides KV (0.75 vs 0.5)",
			bucket: Bucket{
				BlobStats:         blobAndKVDownload(8, 2, 2, 2),
				XCActivityLogPath: logPath,
			},
			want: HitStats{Rate: 0.75, Hits: 3, Total: 4},
		},
		{
			name: "log path set but file missing: tier skipped",
			bucket: Bucket{
				BlobStats:         blobDownload(8, 2),
				XCActivityLogPath: filepath.Join(dir, "nope.xcactivitylog"),
			},
			want: HitStats{Rate: 0.8, Hits: 8, Total: 10},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := computeHitStats(tc.bucket, readBucketLog(tc.bucket, nil))
			assert.InDelta(t, tc.want.Rate, got.Rate, 0.001)
			assert.Equal(t, tc.want.Hits, got.Hits)
			assert.Equal(t, tc.want.Total, got.Total)
		})
	}
}

func TestReadBucketLog_NoPathIsFileMissing(t *testing.T) {
	assert.Equal(t, xcactivitylog.OutcomeFileMissing, readBucketLog(Bucket{}, nil).Outcome) //nolint:exhaustruct
}

func TestReadBucketLog_ForwardsLogger(t *testing.T) {
	buf := &bytes.Buffer{}
	logger := log.NewLogger(log.WithOutput(buf), log.WithDebugLog(true))
	path := writeXCActivityLog(t, t.TempDir(), "note: 3 hits / 4 cacheable tasks (75%)\n")

	m := readBucketLog(Bucket{XCActivityLogPath: path}, logger)
	assert.Equal(t, 4, m.Total)
	assert.Contains(t, buf.String(), "diagnostic note fallback")
}
