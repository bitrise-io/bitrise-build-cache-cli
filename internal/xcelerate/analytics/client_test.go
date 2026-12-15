//go:build unit

package analytics_test

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/common"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/analytics"
)

func TestClient_RedirectIsReportedNotFollowed(t *testing.T) {
	sends := map[string]func(*analytics.Client) error{
		"PutInvocation": func(c *analytics.Client) error {
			inv := analytics.NewInvocation(analytics.InvocationRunStats{InvocationID: "x"}, auth.Credential{}, common.CacheConfigMetadata{})

			return c.PutInvocation(*inv)
		},
		"PutCacheOperation": func(c *analytics.Client) error {
			return c.PutCacheOperation(analytics.NewCacheOperation(time.Now(), "download", &common.CacheConfigMetadata{}))
		},
	}

	for name, send := range sends {
		for _, status := range []int{http.StatusOK, http.StatusFound, http.StatusTemporaryRedirect} {
			t.Run(name+"/"+http.StatusText(status), func(t *testing.T) {
				var (
					mu       sync.Mutex
					requests []string
				)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					requests = append(requests, r.Method+" "+r.URL.Path)
					mu.Unlock()

					if r.URL.Path == "/login" || status == http.StatusOK {
						w.WriteHeader(http.StatusOK)

						return
					}
					http.Redirect(w, r, "/login", status)
				}))
				t.Cleanup(srv.Close)

				c, err := analytics.NewClient(srv.URL, func() string { return "token" }, log.NewLogger())
				require.NoError(t, err)

				err = send(c)

				if status == http.StatusOK {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, "HTTP "+strconv.Itoa(status))
				}
				mu.Lock()
				defer mu.Unlock()
				require.Len(t, requests, 1, "the redirect target must not be requested: %v", requests)
				assert.Contains(t, requests[0], http.MethodPut+" /")
			})
		}
	}
}
