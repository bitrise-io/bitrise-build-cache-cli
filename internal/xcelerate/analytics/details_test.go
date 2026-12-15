//go:build unit

package analytics_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/analytics"
)

type detailsRequest struct {
	method  string
	path    string
	headers http.Header
	body    []byte
}

type detailsServer struct {
	mu   sync.Mutex
	reqs []detailsRequest
}

func (s *detailsServer) requests() []detailsRequest {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Clone(s.reqs)
}

func newDetailsServer(t *testing.T, status int, respBody string) (*httptest.Server, *detailsServer) {
	t.Helper()

	s := &detailsServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		s.mu.Lock()
		s.reqs = append(s.reqs, detailsRequest{method: r.Method, path: r.URL.Path, headers: r.Header.Clone(), body: raw})
		s.mu.Unlock()
		w.WriteHeader(status)
		_, _ = w.Write([]byte(respBody))
	}))
	t.Cleanup(srv.Close)

	return srv, s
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
	srv, s := newDetailsServer(t, http.StatusOK, "")
	var logs bytes.Buffer
	client, err := analytics.NewClient(srv.URL, func() string { return "tok" }, log.NewLogger(log.WithOutput(&logs), log.WithDebugLog(true)))
	require.NoError(t, err)

	require.NoError(t, client.PutInvocationDetails(context.Background(), "inv-1", map[string]any{"build": map[string]any{"title": "App"}}))

	reqs := s.requests()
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
	srv, s := newDetailsServer(t, http.StatusOK, "")
	tokens := []string{"first", "second"}
	next := func() string {
		tok := tokens[0]
		tokens = tokens[1:]

		return tok
	}
	client, err := analytics.NewClient(srv.URL, next, log.NewLogger())
	require.NoError(t, err)

	require.NoError(t, client.PutInvocationDetails(context.Background(), "inv-1", struct{}{}))
	require.NoError(t, client.PutInvocationDetails(context.Background(), "inv-1", struct{}{}))

	reqs := s.requests()
	require.Len(t, reqs, 2)
	assert.Equal(t, "Bearer first", reqs[0].headers.Get("Authorization"))
	assert.Equal(t, "Bearer second", reqs[1].headers.Get("Authorization"))
}

func TestClient_PutInvocationDetails_UnencodableReportSendsNothing(t *testing.T) {
	srv, s := newDetailsServer(t, http.StatusOK, "")
	client, err := analytics.NewClient(srv.URL, nil, log.NewLogger())
	require.NoError(t, err)

	require.Error(t, client.PutInvocationDetails(context.Background(), "inv-1", make(chan int)))
	assert.Empty(t, s.requests())
}

func TestClient_PutInvocationDetails_Non2xxIsErrorWithoutRetry(t *testing.T) {
	srv, s := newDetailsServer(t, http.StatusNotFound, "no such route")
	client, err := analytics.NewClient(srv.URL, nil, log.NewLogger())
	require.NoError(t, err)

	err = client.PutInvocationDetails(context.Background(), "inv-1", struct{}{})

	require.EqualError(t, err, "HTTP 404: no such route")
	assert.Len(t, s.requests(), 1)
}

func TestClient_PutInvocationDetails_HonorsCanceledContext(t *testing.T) {
	srv, s := newDetailsServer(t, http.StatusOK, "")
	client, err := analytics.NewClient(srv.URL, nil, log.NewLogger())
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err = client.PutInvocationDetails(ctx, "inv-1", struct{}{})

	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, s.requests())
}
