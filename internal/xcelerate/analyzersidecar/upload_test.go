//go:build unit

package analyzersidecar

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	utilsMocks "github.com/bitrise-io/go-utils/v2/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
)

func uploadTestReport() buildanalyzer.Report {
	return buildanalyzer.Report{
		Build: buildanalyzer.BuildMeta{Title: "Build Foo"},
		Tasks: []buildanalyzer.Task{{Key: "Ld /Foo", Target: "Foo", Tool: "linker"}},
	}
}

func uploadOn() bool { return true }

func uploadTestLogger() *utilsMocks.Logger {
	logger := &utilsMocks.Logger{}
	logger.On("Debugf", mock.Anything, mock.Anything).Return()
	logger.On("Infof", mock.Anything, mock.Anything).Return()
	logger.On("Warnf", mock.Anything, mock.Anything, mock.Anything).Return()

	return logger
}

func capturingPutter(err error) (*detailsPutterMock, *[]byte) {
	var sent []byte
	putter := &detailsPutterMock{
		PutInvocationDetailsFunc: func(_ context.Context, _ string, report json.RawMessage) error {
			sent = report

			return err
		},
	}

	return putter, &sent
}

func reportRunFn(rep buildanalyzer.Report) func(context.Context, string, buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error) {
	return func(context.Context, string, buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error) {
		return rep, nil, nil
	}
}

func TestUploader_SendsTheReport(t *testing.T) {
	putter, sent := capturingPutter(nil)
	logger := uploadTestLogger()
	u := NewUploader(putter, uploadOn, nil, logger)

	u.Upload(context.Background(), "inv-1", uploadTestReport())

	require.Len(t, putter.PutInvocationDetailsCalls(), 1)
	assert.Equal(t, "inv-1", putter.PutInvocationDetailsCalls()[0].InvocationID)
	want, err := json.Marshal(uploadTestReport())
	require.NoError(t, err)
	assert.JSONEq(t, string(want), string(*sent))
	logger.AssertCalled(t, "Infof", "Invocation details uploaded id=%s", "inv-1")
	logger.AssertNotCalled(t, "Warnf", mock.Anything, mock.Anything, mock.Anything)
}

func TestUploader_FailureIsAWarning(t *testing.T) {
	uploadErr := errors.New("HTTP 404")
	putter, _ := capturingPutter(uploadErr)
	logger := uploadTestLogger()
	u := NewUploader(putter, uploadOn, nil, logger)

	u.Upload(context.Background(), "inv-1", uploadTestReport())

	logger.AssertCalled(t, "Warnf", "Invocation details upload failed id=%s: %v", "inv-1", uploadErr)
	logger.AssertNotCalled(t, "Infof", mock.Anything, mock.Anything)
}

func TestUploader_NilLoggerStillUploads(t *testing.T) {
	putter, _ := capturingPutter(nil)

	NewUploader(putter, uploadOn, nil, nil).Upload(context.Background(), "inv-1", uploadTestReport())

	require.Len(t, putter.PutInvocationDetailsCalls(), 1)
}

func TestUploader_AsksTheGateBeforeEveryUpload(t *testing.T) {
	putter, _ := capturingPutter(nil)
	gate := []bool{true, false, true}
	u := NewUploader(putter, func() bool {
		open := gate[0]
		gate = gate[1:]

		return open
	}, nil, uploadTestLogger())

	for _, id := range []string{"inv-1", "inv-2", "inv-3"} {
		u.Upload(context.Background(), id, uploadTestReport())
	}

	calls := putter.PutInvocationDetailsCalls()
	require.Len(t, calls, 2)
	assert.Equal(t, "inv-1", calls[0].InvocationID)
	assert.Equal(t, "inv-3", calls[1].InvocationID)
}

func TestUploader_NilGateIsOff(t *testing.T) {
	putter, _ := capturingPutter(nil)

	NewUploader(putter, nil, nil, uploadTestLogger()).Upload(context.Background(), "inv-1", uploadTestReport())

	assert.Empty(t, putter.PutInvocationDetailsCalls())
}

func TestUploader_UploadHasItsOwnDeadline(t *testing.T) {
	var (
		uploadErr      error
		uploadDeadline time.Time
	)
	putter := &detailsPutterMock{
		PutInvocationDetailsFunc: func(ctx context.Context, _ string, _ json.RawMessage) error {
			uploadErr = ctx.Err()
			uploadDeadline, _ = ctx.Deadline()

			return nil
		},
	}
	u := NewUploader(putter, uploadOn, nil, uploadTestLogger())

	exhausted, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	start := time.Now()
	u.Upload(exhausted, "inv-1", uploadTestReport())

	require.NoError(t, uploadErr, "a parse that used up the caller's deadline must not starve the upload")
	assert.WithinRange(t, uploadDeadline, start.Add(detailsUploadTimeout), time.Now().Add(detailsUploadTimeout))
}

func TestProducer_SidecarFailureStillUploads(t *testing.T) {
	producer, _ := newTestProducer(t, reportRunFn(uploadTestReport()))
	notADir := t.TempDir() + "/home"
	require.NoError(t, os.WriteFile(notADir, nil, 0o600))
	producer.Writer.Paths = paths.FromHome(notADir)
	putter, _ := capturingPutter(nil)
	producer.Uploader = NewUploader(putter, uploadOn, nil, uploadTestLogger())
	logs := writeLogs(t, t.TempDir(), "only.xcactivitylog")

	spawnAndWait(t, producer, Job{InvocationID: "inv-1", LogPath: logs[0]})

	require.Len(t, putter.PutInvocationDetailsCalls(), 1)
}

func TestProducer_SkipUploadStillWritesTheSidecar(t *testing.T) {
	for name, gate := range map[string]bool{"gate on": true, "gate off": false} {
		t.Run(name, func(t *testing.T) {
			producer, p := newTestProducer(t, reportRunFn(uploadTestReport()))
			putter, _ := capturingPutter(nil)
			logger := uploadTestLogger()
			producer.Uploader = NewUploader(putter, func() bool { return gate }, nil, logger)
			logs := writeLogs(t, t.TempDir(), "only.xcactivitylog")

			spawnAndWait(t, producer, Job{InvocationID: "inv-1", LogPath: logs[0], SkipUpload: true})

			assert.Equal(t, "Build Foo", readSidecar(t, p, "inv-1").Build.Title)
			assert.Empty(t, putter.PutInvocationDetailsCalls())
			if gate {
				logger.AssertCalled(t, "Debugf", "Invocation details upload skipped id=%s (invocation not saved)", "inv-1")
			} else {
				logger.AssertNotCalled(t, "Debugf", "Invocation details upload skipped id=%s (invocation not saved)", "inv-1")
			}
		})
	}
}

func TestUploader_StopBySkipsLaterUploads(t *testing.T) {
	putter, _ := capturingPutter(nil)
	logger := uploadTestLogger()
	u := NewUploader(putter, uploadOn, nil, logger)

	u.StopBy(time.Now().Add(-time.Second))
	require.Eventually(t, func() bool { return u.stopContext().Err() != nil }, time.Second, time.Millisecond)
	u.Upload(context.Background(), "inv-1", uploadTestReport())

	assert.Empty(t, putter.PutInvocationDetailsCalls())
	logger.AssertCalled(t, "Infof", "Invocation details upload skipped id=%s: past the exit deadline", "inv-1")
}

func TestUploader_StopByCutsOffAnInFlightUpload(t *testing.T) {
	started := make(chan struct{})
	putter := &detailsPutterMock{
		PutInvocationDetailsFunc: func(ctx context.Context, _ string, _ json.RawMessage) error {
			close(started)
			<-ctx.Done()

			return ctx.Err()
		},
	}
	logger := uploadTestLogger()
	u := NewUploader(putter, uploadOn, nil, logger)

	done := make(chan struct{})
	go func() {
		defer close(done)
		u.Upload(context.Background(), "inv-1", uploadTestReport())
	}()
	<-started
	u.StopBy(time.Now().Add(20 * time.Millisecond))

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the upload outlived StopBy's deadline")
	}
	logger.AssertCalled(t, "Warnf", "Invocation details upload cut off at the exit deadline id=%s: %v", "inv-1", context.Canceled)
}

func TestProducer_StopUploadsByIsNilSafe(t *testing.T) {
	var nilProducer *Producer
	nilProducer.StopUploadsBy(time.Now())
	(&Producer{}).StopUploadsBy(time.Now())
}
