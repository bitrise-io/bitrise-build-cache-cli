//go:build unit

package wrapperless

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/analytics"
)

type analyzerTestPutter struct {
	mu    sync.Mutex
	calls []analytics.Invocation
}

func (p *analyzerTestPutter) PutInvocation(inv analytics.Invocation) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.calls = append(p.calls, inv)

	return nil
}

func analyzerTestBucket() Bucket {
	return Bucket{ //nolint:exhaustruct
		InvocationID: "11111111-2222-3333-4444-555555555555",
		StartAt:      time.Unix(100, 0),
		EndAt:        time.Unix(110, 0),
		Scheme:       "Seek",
		Action:       PrimaryActionBuild,
		Success:      true,
		SuccessKnown: true,
		Duration:     10 * time.Second,
	}
}

func TestEmitter_EmitEnriched_SpawnsAnalyzerSidecarJobOnce(t *testing.T) {
	sidecar := &analyzerSidecarSpawnerMock{}
	e := &Emitter{ //nolint:exhaustruct
		Client:          &analyzerTestPutter{},
		AnalyzerSidecar: sidecar,
	}

	bucket := analyzerTestBucket()
	bucket.XCActivityLogPath = "/DD/Logs/Build/UUID.xcactivitylog"

	e.EmitEnriched(bucket, 0.5)

	calls := sidecar.SpawnCalls()
	require.Len(t, calls, 1)

	job := calls[0].Job
	assert.Equal(t, bucket.InvocationID, job.InvocationID)
	assert.Equal(t, "/DD/Logs/Build/UUID.xcactivitylog", job.LogPath)
	assert.Equal(t, "Seek", job.Scheme, "scheme must mirror bucket.Scheme")
	assert.Equal(t, "build [Seek]", job.Command, "command must be the inv.Command computed by shortCommand(bucket)")
	assert.True(t, job.BuildDBGrace)
}

func TestEmitter_EmitEnriched_SkipsSidecarWhenLogPathEmpty(t *testing.T) {
	sidecar := &analyzerSidecarSpawnerMock{}
	e := &Emitter{ //nolint:exhaustruct
		Client:          &analyzerTestPutter{},
		AnalyzerSidecar: sidecar,
	}

	e.EmitEnriched(analyzerTestBucket(), 0.5)

	assert.Empty(t, sidecar.SpawnCalls())
}

func TestEmitter_EmitEnriched_SkipsSidecarWhenNil(t *testing.T) {
	putter := &analyzerTestPutter{}
	e := &Emitter{ //nolint:exhaustruct
		Client: putter,
	}

	bucket := analyzerTestBucket()
	bucket.XCActivityLogPath = "/some/path/UUID.xcactivitylog"

	e.EmitEnriched(bucket, 0.5)

	assert.Len(t, putter.calls, 1)
}
