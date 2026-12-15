//go:build unit

package analytics

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type attempt struct {
	headers http.Header
	body    []byte
}

func newRetryingDetailsClient(t *testing.T, respond func(n int, w http.ResponseWriter)) (*Client, func() []attempt) {
	t.Helper()

	var (
		mu       sync.Mutex
		attempts []attempt
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		mu.Lock()
		attempts = append(attempts, attempt{headers: r.Header.Clone(), body: raw})
		n := len(attempts)
		mu.Unlock()
		respond(n, w)
	}))
	t.Cleanup(srv.Close)

	client, err := NewClient(srv.URL, func() string { return "tok" }, log.NewLogger())
	require.NoError(t, err)
	client.httpClient.RetryWaitMin = time.Millisecond
	client.httpClient.RetryWaitMax = 5 * time.Millisecond

	return client, func() []attempt {
		mu.Lock()
		defer mu.Unlock()

		return append([]attempt(nil), attempts...)
	}
}

func TestClient_PutInvocationDetails_RetryReplaysTheSameBytes(t *testing.T) {
	client, attempts := newRetryingDetailsClient(t, func(n int, w http.ResponseWriter) {
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)

			return
		}
		w.WriteHeader(http.StatusOK)
	})

	require.NoError(t, client.PutInvocationDetails(context.Background(), "inv-1", map[string]string{"k": "v"}))

	got := attempts()
	require.Len(t, got, 2)
	assert.Equal(t, got[0].body, got[1].body)
	for _, h := range []string{"Authorization", "Content-Type", "Content-Encoding", "Version"} {
		assert.Equal(t, got[0].headers.Get(h), got[1].headers.Get(h), h)
	}
}

func TestClient_PutInvocationDetails_GivesUpAfterFourAttempts(t *testing.T) {
	client, attempts := newRetryingDetailsClient(t, func(_ int, w http.ResponseWriter) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("boom"))
	})

	err := client.PutInvocationDetails(context.Background(), "inv-1", struct{}{})

	require.EqualError(t, err, "HTTP 500: boom")
	assert.Len(t, attempts(), 4)
}

func TestClient_PutInvocationDetails_DeadlineCutsTheBackoff(t *testing.T) {
	client, attempts := newRetryingDetailsClient(t, func(_ int, w http.ResponseWriter) {
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusServiceUnavailable)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := client.PutInvocationDetails(ctx, "inv-1", struct{}{})

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 5*time.Second)
	assert.Len(t, attempts(), 1)
}
