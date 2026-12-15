//go:build unit

package ccache

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	authpkg "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth"
	ccacheanalytics "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/ccache/analytics"
	ccacheconfig "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/ccache"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/consts"
)

func TestStorageHelper_writeJobSummary_invocationLink(t *testing.T) {
	tests := []struct {
		name        string
		workspaceID string
		envs        map[string]string
		wantURL     string
	}{
		{
			name:        "workspace-scoped ccache link",
			workspaceID: "ws-slug",
			wantURL:     "https://app.bitrise.io/build-cache/ws-slug/invocations/ccache/inv-1",
		},
		{
			name:        "website base URL from env",
			workspaceID: "ws-slug",
			envs:        map[string]string{consts.EnvWebsiteBaseURL: "https://app-staging.bitrise.io"},
			wantURL:     "https://app-staging.bitrise.io/build-cache/ws-slug/invocations/ccache/inv-1",
		},
		{
			name: "no link without a workspace",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			helper := &StorageHelper{
				config: ccacheconfig.Config{AuthConfig: authpkg.Credential{WorkspaceID: tt.workspaceID}},
				params: StorageHelperParams{Envs: tt.envs},
				logger: log.NewLogger(),
			}

			summary, stdout := captureJobSummary(t, func() {
				helper.writeJobSummary(10, 5, "inv-1", true, ccacheanalytics.CcacheStats{})
			})

			assertInvocationLink(t, summary, stdout, tt.wantURL)
		})
	}
}

func TestStorageHelper_reportAndSummarize_invocationLink(t *testing.T) {
	sentTo := authpkg.Credential{Token: "tok", WorkspaceID: "ws-live"}
	offline := errors.New("offline")

	tests := []struct {
		name         string
		resolved     authpkg.Credential
		resolveErr   error
		putStatus    int
		invocationID string
		wantPut      bool
		wantURL      string
	}{
		{
			name:         "links the workspace the invocation was sent to",
			resolved:     sentTo,
			putStatus:    http.StatusOK,
			invocationID: "inv-1",
			wantPut:      true,
			wantURL:      "https://app.bitrise.io/build-cache/ws-live/invocations/ccache/inv-1",
		},
		{
			name:         "no link when no credential can send it",
			resolveErr:   offline,
			invocationID: "inv-1",
		},
		{
			name:         "no link when the upload fails",
			resolved:     sentTo,
			putStatus:    http.StatusForbidden,
			invocationID: "inv-1",
			wantPut:      true,
		},
		{
			name:     "no link without an invocation ID",
			resolved: sentTo,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())

			var putPath atomic.Value
			putPath.Store("")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut {
					putPath.Store(r.URL.Path)
				}
				w.WriteHeader(tt.putStatus)
			}))
			t.Cleanup(srv.Close)

			helper := &StorageHelper{
				logger:       log.NewLogger(),
				analyticsURL: srv.URL,
				resolveCredential: func(context.Context) (authpkg.Credential, authpkg.Origin, error) {
					return tt.resolved, authpkg.Origin{}, tt.resolveErr
				},
			}

			summary, stdout := captureJobSummary(t, func() {
				helper.reportAndSummarize(context.Background(), tt.invocationID, "", ccacheanalytics.CcacheStats{}, 10, 5, nil)
			})

			if tt.wantPut {
				assert.Equal(t, "/v1/invocations/"+tt.invocationID, putPath.Load())
			} else {
				assert.Empty(t, putPath.Load())
			}
			assertInvocationLink(t, summary, stdout, tt.wantURL)
		})
	}
}

func assertInvocationLink(t *testing.T, summary, stdout, wantURL string) {
	t.Helper()

	assert.Contains(t, summary, "**ccache**")
	assert.Contains(t, stdout, "::notice title=ccache::")

	if wantURL == "" {
		assert.NotContains(t, summary, "View invocation")
		assert.NotContains(t, stdout, "View on Bitrise")
		assert.NotContains(t, stdout, "/build-cache/")

		return
	}

	assert.Contains(t, summary, "[View invocation]("+wantURL+")")
	assert.Contains(t, stdout, "View on Bitrise: "+wantURL)
}

func captureJobSummary(t *testing.T, fn func()) (summary, stdout string) {
	t.Helper()

	summaryPath := filepath.Join(t.TempDir(), "summary.md")
	t.Setenv("GITHUB_STEP_SUMMARY", summaryPath)

	stdout = captureStdout(t, fn)

	content, err := os.ReadFile(summaryPath)
	require.NoError(t, err)

	return string(content), stdout
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()

	r, w, err := os.Pipe()
	require.NoError(t, err)

	orig := os.Stdout
	os.Stdout = w
	t.Cleanup(func() { os.Stdout = orig })

	fn()

	require.NoError(t, w.Close())
	os.Stdout = orig

	out, err := io.ReadAll(r)
	require.NoError(t, err)

	return string(out)
}
