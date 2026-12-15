//go:build unit

package enrichment_test

import (
	"bytes"
	"path/filepath"
	"testing"
	"time"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/common"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/invocations"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/redaction/redactiontest"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/analytics"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/enrichment"
)

type recordingAppender struct {
	records []invocations.Record
}

func (r *recordingAppender) Append(rec invocations.Record) error {
	r.records = append(r.records, rec)

	return nil
}

func TestVisitURL_Shape(t *testing.T) {
	assert.Equal(t, "https://app.bitrise.io/build-cache/invocations/xcode/abc", enrichment.VisitURL("abc"))
}

func TestEnricher_AppendsWrapperlessToLocalLog(t *testing.T) {
	dir := t.TempDir()
	store := &enrichment.Store{Path: filepath.Join(dir, "pending.ndjson")}

	mock := &InvocationPutterMock{
		PutInvocationFunc: func(_ analytics.Invocation) error { return nil },
	}

	appender := &recordingAppender{}
	var logs bytes.Buffer

	e := &enrichment.Enricher{
		Logger:           log.NewLogger(log.WithOutput(&logs)),
		Store:            store,
		Client:           mock,
		LocalLogAppender: appender,
		Metadata:         common.CacheConfigMetadata{Envs: map[string]string{"BITRISE_SECRET_ENV_KEY_LIST": "S", "S": "build"}},
	}

	manifestPath, logName := stageOKLog(t)
	entry := enrichment.ManifestEntry{
		UUID:      "wrapperless",
		Signature: "Build MyScheme",
		FileName:  logName,
		Status:    "S",
		Start:     time.Date(2026, 10, 8, 10, 0, 0, 0, time.UTC),
		Stop:      time.Date(2026, 10, 8, 10, 0, 5, 0, time.UTC),
	}

	e.Enrich(manifestPath, singleEntryGroup(entry))

	require.Len(t, appender.records, 1, "successful wrapperless PUT must append exactly one local-log record")
	rec := appender.records[0]
	assert.NotEmpty(t, rec.InvocationID)
	assert.Equal(t, invocations.ToolXcode, rec.Tool)
	assert.NotEmpty(t, rec.Command, "command must be derived from manifest Signature")
	assert.NotContains(t, rec.Command, "build", "the local log must get the redacted command")
	assert.Equal(t, mock.PutInvocationCalls()[0].Inv.Command, rec.Command)
	assert.Equal(t, 0, rec.ExitCode)
	assert.Contains(t, logs.String(), "Enriched invocation PUT")
	assert.NotContains(t, logs.String(), redactiontest.MarkerBody())
}
