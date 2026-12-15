//go:build unit

package analytics_test

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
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
	sends := map[string]struct {
		pathPrefix string
		send       func(*analytics.Client) error
	}{
		"PutInvocation": {"/invocations/x", func(c *analytics.Client) error {
			inv := analytics.NewInvocation(analytics.InvocationRunStats{InvocationID: "x"}, auth.Credential{}, common.CacheConfigMetadata{})

			return c.PutInvocation(*inv)
		}},
		"PutCacheOperation": {"/operations/", func(c *analytics.Client) error {
			return c.PutCacheOperation(analytics.NewCacheOperation(time.Now(), "download", &common.CacheConfigMetadata{}))
		}},
	}

	for name, tc := range sends {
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

				err = tc.send(c)

				if status == http.StatusOK {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, "HTTP "+strconv.Itoa(status)+" (Location: /login)")
				}
				mu.Lock()
				defer mu.Unlock()
				require.Len(t, requests, 1, "the redirect target must not be requested: %v", requests)
				assert.True(t, strings.HasPrefix(requests[0], http.MethodPut+" "+tc.pathPrefix), requests[0])
			})
		}
	}
}
