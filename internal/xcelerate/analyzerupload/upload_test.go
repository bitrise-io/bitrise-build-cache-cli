//go:build unit

package analyzerupload

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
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
	for name, tc := range map[string]struct {
		err      error
		wantWarn string
	}{
		"not found":   {err: &analytics.HTTPError{StatusCode: http.StatusNotFound, Body: []byte("not found")}, wantWarn: "HTTP 404"},
		"unavailable": {err: fmt.Errorf("wrapped: %w", &analytics.HTTPError{StatusCode: http.StatusServiceUnavailable, Body: []byte("try later")}), wantWarn: "HTTP 503"},
		"transport":   {err: errors.New(`failed to perform HTTP request: Put "https://analytics.invalid/invocations/inv-1/details": connection refused`), wantWarn: "request failed"},
	} {
		t.Run(name, func(t *testing.T) {
			putter, _ := capturingPutter(tc.err)
			p, logger := newTestProducer(t, putter, Budgets{}, reportRun(testReport()))

			spawnAndWait(t, p, Job{InvocationID: "inv-1", LogPath: existingLog(t)})

			assert.Equal(t, []string{"Invocation details upload failed id=inv-1: " + tc.wantWarn}, logger.lines("WARN"))
			assert.True(t, logger.debugHas("Invocation details upload failed id=inv-1: "+tc.err.Error()))
			assert.Empty(t, logger.lines("INFO"))
		})
	}
}

func TestProducer_UploadHasItsOwnDeadline(t *testing.T) {
	for name, tc := range map[string]struct {
		budgets Budgets
		want    time.Duration
	}{
		"default": {budgets: Budgets{Analysis: 2 * time.Second}, want: 20 * time.Second},
		"set":     {budgets: Budgets{Analysis: 2 * time.Second, Upload: 5 * time.Second}, want: 5 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			var (
				analysisDeadline time.Time
				uploadDeadline   time.Time
				uploadStart      time.Time
			)
			putter := &detailsPutterMock{PutInvocationDetailsFunc: func(ctx context.Context, _ string, _ any) error {
				uploadStart = time.Now()
				uploadDeadline, _ = ctx.Deadline()

				return nil
			}}
			p, _ := newTestProducer(t, putter, tc.budgets, func(ctx context.Context, _ string, _ buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error) {
				analysisDeadline, _ = ctx.Deadline()

				return testReport(), nil, nil
			})

			spawnAndWait(t, p, Job{InvocationID: "inv-1", LogPath: existingLog(t)})

			assert.True(t, uploadDeadline.After(analysisDeadline), "the upload's deadline must not come from the analysis's")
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

	spawnAndWait(t, p, Job{InvocationID: "inv-1", LogPath: existingLog(t)})

	assert.Equal(t, []string{"Invocation details upload failed id=inv-1: timed out"}, logger.lines("WARN"))
	assert.True(t, logger.debugHas("Invocation details upload failed id=inv-1: failed to perform HTTP request: timed out"))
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

			spawnAndWait(t, p, Job{InvocationID: "inv-1", LogPath: existingLog(t)})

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
				assert.Equal(t, []string{tc.wantWarn}, logger.lines("WARN"))
			}
		})
	}
}

func TestProducer_StopByInThePastStopsBeforeItReturns(t *testing.T) {
	run := &fakeRun{}
	putter := okPutter()
	p, logger := newTestProducer(t, putter, Budgets{}, run.run)

	p.StopBy(time.Now().Add(-time.Second))
	require.Error(t, p.stopCtx.Err())

	spawnAndWait(t, p, Job{InvocationID: "inv-1", LogPath: existingLog(t)})

	assert.Empty(t, run.recorded())
	assert.Empty(t, putter.PutInvocationDetailsCalls())
	assert.Equal(t, []string{"Invocation details upload skipped id=inv-1: past the exit deadline"}, logger.lines("INFO"))
}

func TestProducer_StopByCutsOffAnInFlightUpload(t *testing.T) {
	started := make(chan struct{})
	putter := &detailsPutterMock{PutInvocationDetailsFunc: func(ctx context.Context, _ string, _ any) error {
		close(started)
		<-ctx.Done()

		return fmt.Errorf("failed to perform HTTP request: %w", ctx.Err())
	}}
	p, logger := newTestProducer(t, putter, Budgets{}, reportRun(testReport()))

	p.Spawn(Job{InvocationID: "inv-1", LogPath: existingLog(t)})
	await(t, started)
	p.StopBy(time.Now().Add(20 * time.Millisecond))

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.True(t, p.Wait(ctx), "the upload outlived StopBy's deadline")
	assert.Equal(t, []string{"Invocation details upload cut off at the exit deadline id=inv-1"}, logger.lines("WARN"))
	assert.True(t, logger.debugHas("Invocation details upload cut off at the exit deadline id=inv-1: failed to perform HTTP request: context canceled"))
}

type redactFunc func(buildanalyzer.Report) buildanalyzer.Report

func (f redactFunc) Redact(rep buildanalyzer.Report) buildanalyzer.Report { return f(rep) }

func TestProducer_StopDuringRedactionSkipsTheUpload(t *testing.T) {
	putter := okPutter()
	p, logger := newTestProducer(t, putter, Budgets{}, reportRun(testReport()))

	p.upload("inv-1", testReport(), redactFunc(func(rep buildanalyzer.Report) buildanalyzer.Report {
		p.StopBy(time.Now().Add(-time.Second))

		return rep
	}))

	assert.Empty(t, putter.PutInvocationDetailsCalls())
	assert.Equal(t, []string{"Invocation details upload skipped id=inv-1: past the exit deadline"}, logger.lines("INFO"))
}

func TestProducer_StopByEarliestDeadlineWins(t *testing.T) {
	for name, offsets := range map[string][]time.Duration{
		"earlier after later": {time.Hour, 50 * time.Millisecond},
		"later after earlier": {50 * time.Millisecond, time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := newTestProducer(t, okPutter(), Budgets{}, reportRun(testReport()))

			for _, offset := range offsets {
				p.StopBy(time.Now().Add(offset))
			}

			assert.Eventually(t, p.stopped, time.Second, time.Millisecond)
		})
	}
}

func TestProducer_StopByEndsASlotWait(t *testing.T) {
	gate, release := newGate(t)
	started := make(chan string, 3)
	putter := okPutter()
	p, logger := newTestProducer(t, putter, Budgets{}, gatedRun(gate, started))
	p.Spawn(Job{InvocationID: "inv-1", LogPath: existingLog(t), Scheme: "inv-1"})
	p.Spawn(Job{InvocationID: "inv-2", LogPath: existingLog(t), Scheme: "inv-2"})
	await(t, started)
	await(t, started)
	p.Spawn(Job{InvocationID: "inv-3", LogPath: existingLog(t), Scheme: "inv-3"})

	p.StopBy(time.Now().Add(20 * time.Millisecond))
	assert.Eventually(t, func() bool {
		return slices.Contains(logger.lines("INFO"), "Invocation details upload skipped id=inv-3: past the exit deadline")
	}, time.Second, time.Millisecond)

	release()
	waitIdle(t, p)
	assert.Empty(t, started, "the waiting job never ran")
	assert.Empty(t, putter.PutInvocationDetailsCalls())
}

func TestProducer_StopByEndsARunningAnalysis(t *testing.T) {
	started := make(chan struct{})
	putter := okPutter()
	p, logger := newTestProducer(t, putter, Budgets{}, func(ctx context.Context, _ string, _ buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error) {
		close(started)
		<-ctx.Done()

		return buildanalyzer.Report{}, nil, fmt.Errorf("buildanalyzer.Run: %w", ctx.Err())
	})

	p.Spawn(Job{InvocationID: "inv-1", LogPath: existingLog(t)})
	await(t, started)
	p.StopBy(time.Now().Add(20 * time.Millisecond))

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	require.True(t, p.Wait(ctx), "the analysis outlived StopBy's deadline")
	assert.Empty(t, putter.PutInvocationDetailsCalls())
	assert.Equal(t, []string{"Invocation details upload skipped id=inv-1: past the exit deadline"}, logger.lines("INFO"))
}

func TestProducer_ARejectionAtTheExitDeadlineIsAFailure(t *testing.T) {
	var p *Producer
	putter := &detailsPutterMock{PutInvocationDetailsFunc: func(context.Context, string, any) error {
		p.StopBy(time.Now().Add(-time.Second))

		return &analytics.HTTPError{StatusCode: http.StatusUnauthorized, Body: []byte("unauthorized")}
	}}
	p, logger := newTestProducer(t, putter, Budgets{}, reportRun(testReport()))

	spawnAndWait(t, p, Job{InvocationID: "inv-1", LogPath: existingLog(t)})

	assert.Equal(t, []string{"Invocation details upload failed id=inv-1: HTTP 401"}, logger.lines("WARN"))
}

func TestProducer_AnAnalysisTimeoutIsNotCutOffByALaterStop(t *testing.T) {
	var p *Producer
	p, logger := newTestProducer(t, okPutter(), Budgets{}, func(context.Context, string, buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error) {
		p.StopBy(time.Now().Add(-time.Second))

		return buildanalyzer.Report{}, nil, fmt.Errorf("buildanalyzer.Run: %w", context.DeadlineExceeded)
	})

	spawnAndWait(t, p, Job{InvocationID: "inv-1", LogPath: existingLog(t)})

	assert.True(t, logger.debugHas("skipped id=inv-1: analysis failed: buildanalyzer.Run: timed out"))
	assert.Equal(t, []string{"Invocation details skipped id=inv-1: analysis failed"}, logger.lines("INFO"))
}

func TestDescribe_HidesDeadlineText(t *testing.T) {
	assert.Equal(t, "buildanalyzer.Run: timed out", describe(fmt.Errorf("buildanalyzer.Run: %w", context.DeadlineExceeded)))
}
