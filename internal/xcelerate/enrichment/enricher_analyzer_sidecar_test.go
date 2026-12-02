//go:build unit

package enrichment

import (
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/blobstats"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/analytics"
)

// analyzerSidecarTestPutter captures PutInvocation calls without failing them
// so Enrich() always reaches the post-appendLocalLog spawn site.
type analyzerSidecarTestPutter struct {
	mu    sync.Mutex
	calls []analytics.Invocation
}

func (p *analyzerSidecarTestPutter) PutInvocation(inv analytics.Invocation) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.calls = append(p.calls, inv)

	return nil
}

// stageOKLogDirect is a package-internal helper mirroring stageOKLog in
// enricher_test.go. Duplicated because enricher_test.go lives in
// enrichment_test and is not importable from package enrichment.
func stageOKLogDirect(t *testing.T) (manifestPath, logName string) {
	t.Helper()

	dir := t.TempDir()
	manifestDir := filepath.Join(dir, "Logs", "Build")
	require.NoError(t, os.MkdirAll(manifestDir, 0o755))

	logName = "AAAA-BBBB.xcactivitylog"

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, err := gz.Write([]byte("note: 7 hits / 10 cacheable tasks (70%)\n"))
	require.NoError(t, err)
	require.NoError(t, gz.Close())
	require.NoError(t, os.WriteFile(filepath.Join(manifestDir, logName), buf.Bytes(), 0o600))

	return filepath.Join(manifestDir, "LogStoreManifest.plist"), logName
}

func analyzerSidecarEntry(logName string) ManifestEntry {
	now := time.Now()

	return ManifestEntry{ //nolint:exhaustruct
		UUID:       "manifest-anchor-uuid",
		Signature:  "Build MyScheme",
		SchemeName: "MyScheme",
		FileName:   logName,
		Status:     "S",
		Start:      now,
		Stop:       now.Add(3 * time.Second),
	}
}

func TestEnricher_ProcessGroup_SpawnsAnalyzerSidecarJobOnce(t *testing.T) {
	sidecar := &analyzerSidecarSpawnerMock{}
	e := &Enricher{ //nolint:exhaustruct
		Client:          &analyzerSidecarTestPutter{},
		AnalyzerSidecar: sidecar,
	}

	manifestPath, logName := stageOKLogDirect(t)
	e.Enrich(manifestPath, ManifestEntryGroup{Entries: []ManifestEntry{analyzerSidecarEntry(logName)}})

	calls := sidecar.SpawnCalls()
	require.Len(t, calls, 1)

	job := calls[0].Job
	assert.Equal(t, "manifest-anchor-uuid", job.InvocationID)
	assert.Equal(t, filepath.Join(filepath.Dir(manifestPath), logName), job.LogPath)
	assert.Equal(t, "MyScheme", job.Scheme, "scheme must mirror group.SchemeName()")
	assert.Equal(t, "build [MyScheme]", job.Command, "command must mirror group.Command()")
	assert.Empty(t, job.DerivedData, "derived data is climbed from the log path")
	assert.True(t, job.BuildDBGrace)
}

func TestEnricher_ProcessGroup_SkipsSidecarWithoutManifestPath(t *testing.T) {
	sidecar := &analyzerSidecarSpawnerMock{}
	putter := &analyzerSidecarTestPutter{}
	e := &Enricher{ //nolint:exhaustruct
		Client:          putter,
		AnalyzerSidecar: sidecar,
	}

	// The boundary bridge re-PUTs a manifest's entries, FileName included, with no manifest path.
	group := CloneManifestGroupWithSidecar(ManifestEntryGroup{Entries: []ManifestEntry{analyzerSidecarEntry("AAAA-BBBB.xcactivitylog")}}, &blobstats.Snapshot{}, nil)

	e.Enrich("", group)

	require.Len(t, putter.calls, 1, "the PUT must still happen")
	assert.Empty(t, sidecar.SpawnCalls())
}

func TestEnricher_ProcessGroup_SkipsSidecarWhenPrimaryHasNoFileName(t *testing.T) {
	sidecar := &analyzerSidecarSpawnerMock{}
	putter := &analyzerSidecarTestPutter{}
	e := &Enricher{ //nolint:exhaustruct
		Client:          putter,
		AnalyzerSidecar: sidecar,
	}

	manifestPath, _ := stageOKLogDirect(t)
	entry := analyzerSidecarEntry("")
	// The override passes the hit-rate gate, which an entry without FileName fails.
	group := ManifestEntryGroup{Entries: []ManifestEntry{entry}, overrideInvocationID: "override-invocation-id"}

	e.Enrich(manifestPath, group)

	require.Len(t, putter.calls, 1, "the PUT must still happen")
	assert.Empty(t, sidecar.SpawnCalls())
}

func TestEnricher_ProcessGroup_SkipsSidecarWhenNil(t *testing.T) {
	putter := &analyzerSidecarTestPutter{}
	e := &Enricher{ //nolint:exhaustruct
		Client: putter,
	}

	manifestPath, logName := stageOKLogDirect(t)
	e.Enrich(manifestPath, ManifestEntryGroup{Entries: []ManifestEntry{analyzerSidecarEntry(logName)}})

	assert.Len(t, putter.calls, 1)
}
