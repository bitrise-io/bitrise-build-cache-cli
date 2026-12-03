package wrapperless

import (
	"github.com/bitrise-io/go-utils/v2/log"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcactivitylog"
)

// HitStats is the enriched row's hit rate plus the counts it was derived
// from, which the parent's child-stats ledger weights by.
type HitStats struct {
	Rate  float32
	Hits  int64
	Total int64
}

// computeHitStats picks the enriched row's hit rate across three tiers,
// highest priority wins:
//
//  1. blob — proxy CAS GETs
//  2. KV   — proxy KV GETs (overlays blob; KV is cache-key decisions, not blob
//     fetches those decisions cause, so it reflects the user signal more
//     faithfully)
//  3. xcactivitylog's cacheable-task counts — Xcode's own log-parsed number,
//     the only signal that survives when the proxy observes zero CAS traffic
//     (warm local cache). Overlays KV because Xcode counts cacheable tasks,
//     not cache requests.
//
// Mirrors the wrapper's precedence; see cmd/xcode/xcodebuild.go:getHitRateFromSessionAndRunStats.
// Keep in lockstep. Multi-operation logs: attachment sums all, note fallback takes the first, wrapper stdout the last.
//
// DirectionSnapshot.OpCount counts successful transfers (hits), not total
// attempts — RecordMiss() bumps MissCount only, leaving OpCount at zero. So
// the denominator is OpCount + MissCount, matching the wrapper's
// hits / (hits + misses) formula.
func computeHitStats(bucket Bucket, logMetrics xcactivitylog.Metrics) HitStats {
	var hs HitStats

	fromCounts := func(hits, total int64) {
		if total > 0 {
			hs = HitStats{Rate: float32(hits) / float32(total), Hits: hits, Total: total}
		}
	}

	if bs := bucket.BlobStats; bs != nil {
		fromCounts(bs.Download.OpCount, bs.Download.OpCount+bs.Download.MissCount)
		if bs.KV != nil {
			fromCounts(bs.KV.Download.OpCount, bs.KV.Download.OpCount+bs.KV.Download.MissCount)
		}
	}

	if logMetrics.Total > 0 {
		hs = HitStats{Rate: logMetrics.HitRate, Hits: int64(logMetrics.Hits), Total: int64(logMetrics.Total)}
	}

	return hs
}

func readBucketLog(bucket Bucket, logger log.Logger) xcactivitylog.Metrics {
	if bucket.XCActivityLogPath == "" {
		return xcactivitylog.Metrics{Outcome: xcactivitylog.OutcomeFileMissing}
	}

	m, _ := xcactivitylog.ReadCompilationCacheMetricsWithLogger(bucket.XCActivityLogPath, logger)

	return m
}
