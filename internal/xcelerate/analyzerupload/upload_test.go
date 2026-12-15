//go:build unit

package analyzerupload

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/analytics"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
)

func TestProducer_UploadFailureIsAWarning(t *testing.T) {
	putter, _ := capturingPutter(errors.New("HTTP 404: not found"))
	p, logger := newTestProducer(t, putter, Budgets{}, reportRun(testReport()))

	spawnAndWait(t, p, Job{InvocationID: "inv-1", LogPath: "b.xcactivitylog"})

	assert.Equal(t, []string{"Invocation details upload failed id=inv-1: HTTP 404: not found"}, logger.lines("WARN"))
	assert.Empty(t, logger.lines("INFO"))
}

func TestProducer_UploadHasItsOwnDeadline(t *testing.T) {
	for name, tc := range map[string]struct {
		budgets Budgets
		want    time.Duration
	}{
		"default": {budgets: Budgets{Analysis: 100 * time.Millisecond}, want: 20 * time.Second},
		"set":     {budgets: Budgets{Analysis: 100 * time.Millisecond, Upload: 5 * time.Second}, want: 5 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			var (
				analysisDeadline time.Time
				uploadErr        error
				uploadDeadline   time.Time
				uploadStart      time.Time
			)
			putter := &detailsPutterMock{PutInvocationDetailsFunc: func(ctx context.Context, _ string, _ any) error {
				uploadStart = time.Now()
				uploadErr = ctx.Err()
				uploadDeadline, _ = ctx.Deadline()

				return nil
			}}
			p, _ := newTestProducer(t, putter, tc.budgets, func(ctx context.Context, _ string, _ buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error) {
				analysisDeadline, _ = ctx.Deadline()
				<-ctx.Done()

				return testReport(), nil, nil
			})

			spawnAndWait(t, p, Job{InvocationID: "inv-1", LogPath: "b.xcactivitylog"})

			require.NoError(t, uploadErr, "an analysis that used up its budget must not starve the upload")
			assert.True(t, uploadDeadline.After(analysisDeadline))
			assert.LessOrEqual(t, uploadDeadline.Sub(uploadStart), tc.want)
			assert.Greater(t, uploadDeadline.Sub(uploadStart), tc.want-time.Second)
		})
	}
}

func TestProducer_UploadBudgetOutIsAFailure(t *testing.T) {
	putter := &detailsPutterMock{PutInvocationDetailsFunc: func(ctx context.Context, _ string, _ any) error {
		<-ctx.Done()

		return fmt.Errorf("failed to perform HTTP request: %w", ctx.Err())
	}}
	p, logger := newTestProducer(t, putter, Budgets{Upload: 50 * time.Millisecond}, reportRun(testReport()))

	spawnAndWait(t, p, Job{InvocationID: "inv-1", LogPath: "b.xcactivitylog"})

	assert.Equal(t, []string{"Invocation details upload failed id=inv-1: failed to perform HTTP request: timed out"}, logger.lines("WARN"))
	for _, e := range logger.all() {
		assert.NotContains(t, e.line, context.DeadlineExceeded.Error())
	}
}

func TestProducer_UploadsThroughTheAnalyticsClient(t *testing.T) {
	for name, tc := range map[string]struct {
		status   int
		wantInfo []string
		wantWarn string
	}{
		"saved":     {status: http.StatusOK, wantInfo: []string{"Invocation details uploaded id=inv-1"}},
		"not found": {status: http.StatusNotFound, wantWarn: "Invocation details upload failed id=inv-1: HTTP 404"},
	} {
		t.Run(name, func(t *testing.T) {
			var (
				mu  sync.Mutex
				got []goldenRequest
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				got = append(got, goldenRequest{method: r.Method, path: r.URL.Path, header: r.Header.Clone()})
				mu.Unlock()
				w.WriteHeader(tc.status)
			}))
			t.Cleanup(srv.Close)
			client, err := analytics.NewClient(srv.URL, nil, log.NewLogger())
			require.NoError(t, err)
			p, logger := newTestProducer(t, client, Budgets{}, reportRun(testReport()))

			spawnAndWait(t, p, Job{InvocationID: "inv-1", LogPath: "b.xcactivitylog"})

			mu.Lock()
			defer mu.Unlock()
			require.Len(t, got, 1)
			assert.Equal(t, http.MethodPut, got[0].method)
			assert.Equal(t, "/invocations/inv-1/details", got[0].path)
			assert.Equal(t, "gzip", got[0].header.Get("Content-Encoding"))
			assert.Equal(t, "1", got[0].header.Get("Version"))
			assert.Equal(t, tc.wantInfo, logger.lines("INFO"))
			if tc.wantWarn == "" {
				assert.Empty(t, logger.lines("WARN"))
			} else {
				require.Len(t, logger.lines("WARN"), 1)
				assert.Contains(t, logger.lines("WARN")[0], tc.wantWarn)
			}
		})
	}
}

func TestDescribe_HidesDeadlineText(t *testing.T) {
	assert.Equal(t, "buildanalyzer.Run: timed out", describe(fmt.Errorf("buildanalyzer.Run: %w", context.DeadlineExceeded)))
}
