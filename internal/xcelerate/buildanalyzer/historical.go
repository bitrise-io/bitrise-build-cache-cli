package buildanalyzer

import (
	"context"
	"fmt"
	"time"
)

// PickSnapshotForLog picks the best snapshot pair for classifying a build
// whose activity-log finished at logFinishedAt.
//
// Semantics: snapshots are captured AFTER a build completes to freeze the
// state that build left behind. For a log that finished at T:
//
//   - current  = earliest snapshot taken in T's second or later (the post-build
//     capture that reflects this log's end state). When none exists it
//     is zero, meaning the live build.db.
//   - prior    = newest snapshot taken before T's second (the previous build's
//     end state — baseline for signature-diff). Empty when no
//     pre-log snapshot exists.
//
// Snapshot names carry whole seconds, so a capture in the same second the build
// finished counts as post-log.
//
// Iteration is intentionally NOT used: Xcode doesn't embed info.iteration in
// the xcactivitylog, and Clean Build Folder resets it. Timestamp is the
// monotone signal we control.
func PickSnapshotForLog(storeRoot, buildHex string, logFinishedAt time.Time) (SnapshotMeta, SnapshotMeta, bool) {
	list, err := ListSnapshots(storeRoot, buildHex)
	if err != nil {
		return SnapshotMeta{}, SnapshotMeta{}, false
	}

	if len(list) == 0 {
		return SnapshotMeta{}, SnapshotMeta{}, false
	}

	var postLog, preLog []SnapshotMeta
	for _, meta := range list {
		if meta.Timestamp.Unix() >= logFinishedAt.Unix() {
			postLog = append(postLog, meta)
		} else {
			preLog = append(preLog, meta)
		}
	}

	var current, prior SnapshotMeta

	switch {
	case len(postLog) > 0:
		current = postLog[len(postLog)-1]
		if len(preLog) > 0 {
			prior = preLog[0]
		}
	case len(preLog) > 0:
		prior = preLog[0]
	default:
		return SnapshotMeta{}, SnapshotMeta{}, false
	}

	return current, prior, true
}

// ReadSnapshotPair opens the current + prior snapshot paths and returns the
// Snapshot values with PriorRules populated on the current — the shape
// Classify expects.
//
// An empty priorPath leaves PriorRules nil, so Classify runs the single-snapshot
// path. So does a prior that fails to read or is not the state the current build
// started from; the current Snapshot then comes back with a non-fatal error.
func ReadSnapshotPair(ctx context.Context, currentPath, priorPath string) (Snapshot, error) {
	current, err := ReadBuildDB(ctx, currentPath)
	if err != nil {
		return Snapshot{}, err
	}

	if priorPath == "" {
		return current, nil
	}

	prior, err := ReadBuildDB(ctx, priorPath)
	if err != nil {
		// Soft-fail: return current without PriorRules. The caller can log
		// the error on stderr but the classifier still produces a useful
		// single-snapshot result.
		return current, err
	}

	if !precedes(prior, current) {
		return current, fmt.Errorf("prior snapshot at iteration %d is not the state build %d started from", prior.Iteration, current.Iteration)
	}

	current.PriorRules = prior.Rules

	return current, nil
}

// precedes reports whether no build ran between prior and current: one would leave a rule built in between.
func precedes(prior, current Snapshot) bool {
	if current.Iteration == 0 {
		return true
	}

	if prior.Iteration >= current.Iteration {
		return false
	}

	for _, rule := range current.Rules {
		if rule.Iteration > prior.Iteration && rule.Iteration < current.Iteration {
			return false
		}
	}

	return true
}
