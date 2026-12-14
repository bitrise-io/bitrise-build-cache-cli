//go:build unit

package ccache

import (
	"io"
	"os"
	"path/filepath"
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
			summaryPath := filepath.Join(t.TempDir(), "summary.md")
			t.Setenv("GITHUB_STEP_SUMMARY", summaryPath)

			helper := &StorageHelper{
				config: ccacheconfig.Config{AuthConfig: authpkg.Credential{WorkspaceID: tt.workspaceID}},
				params: StorageHelperParams{Envs: tt.envs},
				logger: log.NewLogger(),
			}

			stdout := captureStdout(t, func() {
				helper.writeJobSummary(10, 5, "inv-1", ccacheanalytics.CcacheStats{})
			})

			summary, err := os.ReadFile(summaryPath)
			require.NoError(t, err)

			if tt.wantURL == "" {
				assert.NotContains(t, string(summary), "View invocation")
				assert.NotContains(t, stdout, "View on Bitrise")
				assert.NotContains(t, stdout, "/build-cache/")

				return
			}

			assert.Contains(t, string(summary), "[View invocation]("+tt.wantURL+")")
			assert.Contains(t, stdout, "::notice title=ccache::")
			assert.Contains(t, stdout, "View on Bitrise: "+tt.wantURL)
		})
	}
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
