//go:build unit

package analytics

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
)

type detailsRequest struct {
	method  string
	path    string
	headers http.Header
	body    []byte
}

// newDetailsServer records every request, then lets respond answer the n-th.
func newDetailsServer(t *testing.T, respond func(n int, w http.ResponseWriter, r *http.Request)) (*httptest.Server, func() []detailsRequest) {
	t.Helper()

	var (
		mu   sync.Mutex
		reqs []detailsRequest
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		mu.Lock()
		reqs = append(reqs, detailsRequest{method: r.Method, path: r.URL.Path, headers: r.Header.Clone(), body: raw})
		n := len(reqs)
		mu.Unlock()
		respond(n, w, r)
	}))
	t.Cleanup(srv.Close)

	return srv, func() []detailsRequest {
		mu.Lock()
		defer mu.Unlock()

		return slices.Clone(reqs)
	}
}

func respondWith(status int, body string) func(int, http.ResponseWriter, *http.Request) {
	return func(_ int, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

func newDetailsClient(t *testing.T, baseURL string, tokenSupplier func() string, logger log.Logger) *Client {
	t.Helper()

	client, err := NewClient(baseURL, tokenSupplier, logger)
	require.NoError(t, err)
	client.httpClient.RetryWaitMin = time.Millisecond
	client.httpClient.RetryWaitMax = 5 * time.Millisecond

	return client
}

// putWithin puts under a ctx of timeout, failing the test rather than hanging when the call outlives it.
func putWithin(t *testing.T, client *Client, timeout time.Duration) error {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- client.PutInvocationDetails(ctx, "inv-1", struct{}{}) }()

	select {
	case err := <-done:
		return err
	case <-time.After(timeout + 2*time.Second):
		t.Fatal("PutInvocationDetails outlived its ctx")

		return nil
	}
}

func gunzipBody(t *testing.T, b []byte) string {
	t.Helper()

	zr, err := gzip.NewReader(bytes.NewReader(b))
	require.NoError(t, err)
	out, err := io.ReadAll(zr)
	require.NoError(t, err)

	return string(out)
}

func TestClient_PutInvocationDetails_SendsGzippedVersionedEnvelope(t *testing.T) {
	srv, requests := newDetailsServer(t, respondWith(http.StatusOK, ""))
	var logs bytes.Buffer
	client := newDetailsClient(t, srv.URL, func() string { return "tok" }, log.NewLogger(log.WithOutput(&logs), log.WithDebugLog(true)))

	require.NoError(t, client.PutInvocationDetails(context.Background(), "inv-1", map[string]any{"build": map[string]any{"title": "App"}}))

	reqs := requests()
	require.Len(t, reqs, 1)
	got := reqs[0]
	assert.Equal(t, http.MethodPut, got.method)
	assert.Equal(t, "/invocations/inv-1/details", got.path)
	assert.Equal(t, "gzip", got.headers.Get("Content-Encoding"))
	assert.Equal(t, "application/json", got.headers.Get("Content-Type"))
	assert.Equal(t, "1", got.headers.Get("Version"))
	assert.Equal(t, "Bearer tok", got.headers.Get("Authorization"))
	assert.JSONEq(t, `{"schemaVersion":1,"report":{"build":{"title":"App"}}}`, gunzipBody(t, got.body))
	assert.Contains(t, logs.String(), srv.URL+"/invocations/inv-1/details")
	assert.NotContains(t, logs.String(), "App")
}

func TestClient_PutInvocationDetails_ReadsTheTokenPerCall(t *testing.T) {
	srv, requests := newDetailsServer(t, respondWith(http.StatusOK, ""))
	tokens := []string{"first", "second"}
	next := func() string {
		tok := tokens[0]
		tokens = tokens[1:]

		return tok
	}
	client := newDetailsClient(t, srv.URL, next, log.NewLogger())

	require.NoError(t, client.PutInvocationDetails(context.Background(), "inv-1", struct{}{}))
	require.NoError(t, client.PutInvocationDetails(context.Background(), "inv-1", struct{}{}))

	reqs := requests()
	require.Len(t, reqs, 2)
	assert.Equal(t, "Bearer first", reqs[0].headers.Get("Authorization"))
	assert.Equal(t, "Bearer second", reqs[1].headers.Get("Authorization"))
}

func TestClient_PutInvocationDetails_UnencodableReportSendsNothing(t *testing.T) {
	srv, requests := newDetailsServer(t, respondWith(http.StatusOK, ""))
	client := newDetailsClient(t, srv.URL, nil, log.NewLogger())

	require.Error(t, client.PutInvocationDetails(context.Background(), "inv-1", make(chan int)))
	assert.Empty(t, requests())
}

func TestClient_PutInvocationDetails_Non2xxIsErrorWithoutRetry(t *testing.T) {
	srv, requests := newDetailsServer(t, respondWith(http.StatusNotFound, "no such route"))
	client := newDetailsClient(t, srv.URL, nil, log.NewLogger())

	err := client.PutInvocationDetails(context.Background(), "inv-1", struct{}{})

	require.EqualError(t, err, "HTTP 404: no such route")
	var httpErr *HTTPError
	require.ErrorAs(t, err, &httpErr)
	assert.Equal(t, http.StatusNotFound, httpErr.StatusCode)
	assert.Len(t, requests(), 1)
}

func TestHTTPError_KeepsTheReadFailure(t *testing.T) {
	readErr := errors.New("connection reset")
	err := unwrapError(&http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(iotest.ErrReader(readErr))})

	require.EqualError(t, err, "HTTP 502: failed to read response body: connection reset")
	require.ErrorIs(t, err, readErr)
}

func TestClient_PutInvocationDetails_HonorsCanceledContext(t *testing.T) {
	srv, requests := newDetailsServer(t, respondWith(http.StatusOK, ""))
	client := newDetailsClient(t, srv.URL, nil, log.NewLogger())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := client.PutInvocationDetails(ctx, "inv-1", struct{}{})

	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, requests())
}

func TestClient_PutInvocationDetails_RetryReplaysTheSameBytes(t *testing.T) {
	srv, requests := newDetailsServer(t, func(n int, w http.ResponseWriter, _ *http.Request) {
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)

			return
		}
		w.WriteHeader(http.StatusOK)
	})
	client := newDetailsClient(t, srv.URL, func() string { return "tok" }, log.NewLogger())

	require.NoError(t, client.PutInvocationDetails(context.Background(), "inv-1", map[string]string{"k": "v"}))

	got := requests()
	require.Len(t, got, 2)
	assert.Equal(t, got[0].body, got[1].body)
	assert.JSONEq(t, `{"schemaVersion":1,"report":{"k":"v"}}`, gunzipBody(t, got[1].body))
	for _, h := range []string{"Authorization", "Content-Type", "Content-Encoding", "Version"} {
		assert.Equal(t, got[0].headers.Get(h), got[1].headers.Get(h), h)
	}
}

func TestClient_PutInvocationDetails_GivesUpAfterFourAttempts(t *testing.T) {
	srv, requests := newDetailsServer(t, respondWith(http.StatusInternalServerError, "boom"))
	client := newDetailsClient(t, srv.URL, nil, log.NewLogger())

	err := client.PutInvocationDetails(context.Background(), "inv-1", struct{}{})

	require.EqualError(t, err, "HTTP 500: boom")
	assert.Len(t, requests(), 4)
}

func TestClient_PutInvocationDetails_DeadlineCutsTheBackoff(t *testing.T) {
	srv, requests := newDetailsServer(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	client := newDetailsClient(t, srv.URL, nil, log.NewLogger())

	err := putWithin(t, client, 200*time.Millisecond)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Len(t, requests(), 1)
}

func TestClient_PutInvocationDetails_RetriesByStatus(t *testing.T) {
	tests := []struct {
		name     string
		first    int
		wantErr  string
		attempts int
	}{
		{name: "429 then 200", first: http.StatusTooManyRequests, attempts: 2},
		{name: "502 then 200", first: http.StatusBadGateway, attempts: 2},
		{name: "501", first: http.StatusNotImplemented, wantErr: "HTTP 501: ", attempts: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, requests := newDetailsServer(t, func(n int, w http.ResponseWriter, _ *http.Request) {
				if n == 1 {
					w.WriteHeader(tc.first)

					return
				}
				w.WriteHeader(http.StatusOK)
			})
			client := newDetailsClient(t, srv.URL, nil, log.NewLogger())

			err := client.PutInvocationDetails(context.Background(), "inv-1", struct{}{})

			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.wantErr)
			}
			assert.Len(t, requests(), tc.attempts)
		})
	}
}

func TestClient_PutInvocationDetails_DeadlineCutsAHangingAttempt(t *testing.T) {
	release := make(chan struct{})
	srv, requests := newDetailsServer(t, func(_ int, _ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	})
	t.Cleanup(func() { close(release) })
	client := newDetailsClient(t, srv.URL, nil, log.NewLogger())

	err := putWithin(t, client, 200*time.Millisecond)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Len(t, requests(), 1)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestClient_PutInvocationDetails_RetriesARefusedConnection(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	var dials int
	client := newDetailsClient(t, srv.URL, nil, log.NewLogger())
	client.httpClient.HTTPClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		dials++

		return http.DefaultTransport.RoundTrip(r)
	})

	err := client.PutInvocationDetails(context.Background(), "inv-1", struct{}{})

	require.ErrorContains(t, err, "failed to perform HTTP request")
	assert.Equal(t, 4, dials)
}

type closeRecorder struct {
	io.Reader

	closed bool
}

func (c *closeRecorder) Close() error {
	c.closed = true

	return nil
}

func TestClient_PutInvocationDetails_ClosesTheBodyOfAResponseItErrsOn(t *testing.T) {
	body := &closeRecorder{Reader: bytes.NewReader(nil)}
	client := newDetailsClient(t, "http://details.invalid", nil, log.NewLogger())
	client.httpClient.HTTPClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
	})
	client.httpClient.CheckRetry = func(context.Context, *http.Response, error) (bool, error) {
		return false, context.Canceled
	}

	err := client.PutInvocationDetails(context.Background(), "inv-1", struct{}{})

	require.ErrorIs(t, err, context.Canceled)
	assert.True(t, body.closed)
}

// Pins the shared client's redirect policy.
func TestClient_PutInvocationDetails_FollowsAFoundAsGet(t *testing.T) {
	srv, requests := newDetailsServer(t, func(n int, w http.ResponseWriter, r *http.Request) {
		if n == 1 {
			http.Redirect(w, r, "/login", http.StatusFound)

			return
		}
		w.WriteHeader(http.StatusOK)
	})
	client := newDetailsClient(t, srv.URL, nil, log.NewLogger())

	require.NoError(t, client.PutInvocationDetails(context.Background(), "inv-1", struct{}{}))

	reqs := requests()
	require.Len(t, reqs, 2)
	assert.Equal(t, http.MethodGet, reqs[1].method)
	assert.Equal(t, "/login", reqs[1].path)
	assert.Empty(t, reqs[1].body)
}

type streamedReport struct {
	v   any
	err error
}

func (s streamedReport) WriteJSON(w io.Writer) error {
	if s.err != nil {
		return s.err
	}
	b, err := json.Marshal(s.v)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	if _, err := w.Write(b); err != nil {
		return fmt.Errorf("write: %w", err)
	}

	return nil
}

func TestClient_PutInvocationDetails_StreamsTheBytesEncodeWould(t *testing.T) {
	srv, requests := newDetailsServer(t, respondWith(http.StatusOK, ""))
	client := newDetailsClient(t, srv.URL, nil, log.NewLogger())
	report := map[string]any{"title": "<App> & \u2028", "tasks": []int{1, 2}}

	require.NoError(t, client.PutInvocationDetails(context.Background(), "inv-1", streamedReport{v: report}))

	var want bytes.Buffer
	require.NoError(t, json.NewEncoder(&want).Encode(detailsEnvelope{SchemaVersion: detailsSchemaVersion, Report: report}))
	reqs := requests()
	require.Len(t, reqs, 1)
	assert.Equal(t, want.String(), gunzipBody(t, reqs[0].body))
}

type cancelMidStream struct{ cancel context.CancelFunc }

func (c cancelMidStream) WriteJSON(w io.Writer) error {
	if _, err := io.WriteString(w, "["); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	c.cancel()
	if _, err := io.WriteString(w, "]"); err != nil {
		return fmt.Errorf("write: %w", err)
	}

	return nil
}

func TestClient_PutInvocationDetails_ContextEndsTheEncode(t *testing.T) {
	srv, requests := newDetailsServer(t, respondWith(http.StatusOK, ""))
	client := newDetailsClient(t, srv.URL, nil, log.NewLogger())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	err := client.PutInvocationDetails(ctx, "inv-1", cancelMidStream{cancel: cancel})

	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "encode invocation details")
	assert.Empty(t, requests())
}

func TestClient_PutInvocationDetails_StreamErrorSendsNothing(t *testing.T) {
	srv, requests := newDetailsServer(t, respondWith(http.StatusOK, ""))
	client := newDetailsClient(t, srv.URL, nil, log.NewLogger())

	err := client.PutInvocationDetails(context.Background(), "inv-1", streamedReport{err: errors.New("boom")})

	require.ErrorContains(t, err, "boom")
	assert.Empty(t, requests())
}

func TestClient_PutInvocationDetails_TypedNilReportSendsNull(t *testing.T) {
	srv, requests := newDetailsServer(t, respondWith(http.StatusOK, ""))
	client := newDetailsClient(t, srv.URL, nil, log.NewLogger())
	var report *buildanalyzer.Report

	require.NoError(t, client.PutInvocationDetails(context.Background(), "inv-1", any(report)))

	reqs := requests()
	require.Len(t, reqs, 1)
	assert.JSONEq(t, `{"schemaVersion":1,"report":null}`, gunzipBody(t, reqs[0].body))
}
