//go:build unit

package auth

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	keyring "github.com/zalando/go-keyring"

	authpkg "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth/store"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/bitriseapi"
)

func workspacelessLogin(t *testing.T) {
	t.Helper()
	keyring.MockInit()
	t.Setenv("HOME", t.TempDir())
	t.Setenv(authpkg.EnvAuthToken, "")
	t.Setenv(authpkg.EnvWorkspaceID, "")
	t.Setenv(authpkg.EnvJWT, "")

	require.NoError(t, store.NewFile().Save(authpkg.TokenSet{AuthToken: "pat", RefreshToken: "refresh"}))
}

func organizationsAPI(t *testing.T, workspaces ...bitriseapi.Workspace) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/organizations", r.URL.Path)
		assert.NotEmpty(t, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": workspaces}))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("BITRISE_API_BASE_URL", srv.URL)
}

func runWorkspaceCmd(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newAuthWorkspaceCmd()

	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)

	err := cmd.Execute()

	return stdout.String(), err
}

// The two halves of the agent flow, with no second sign-in between them.
func TestWorkspaceCmd_listThenSet(t *testing.T) {
	workspacelessLogin(t)
	organizationsAPI(t,
		bitriseapi.Workspace{Slug: "ws-one", Name: "One"},
		bitriseapi.Workspace{Slug: "ws-two", Name: "Two"},
	)

	out, err := runWorkspaceCmd(t, "--list")
	require.NoError(t, err)
	assert.Contains(t, out, "ws-one\tOne")
	assert.Contains(t, out, "ws-two\tTwo")

	_, err = runWorkspaceCmd(t, "--set", "ws-two")
	require.NoError(t, err)

	got, err := store.NewFile().Load()
	require.NoError(t, err)
	assert.Equal(t, "ws-two", got.WorkspaceID)
	assert.Equal(t, "refresh", got.RefreshToken, "the login must stay refreshable")

	out, err = runWorkspaceCmd(t, "--json")
	require.NoError(t, err)
	assert.Contains(t, out, `"workspace_id": "ws-two"`)
}

// Re-pinning is the same command as the first pin: no sign-in, login intact.
func TestWorkspaceCmd_setOverridesAnEarlierChoice(t *testing.T) {
	workspacelessLogin(t)
	organizationsAPI(t,
		bitriseapi.Workspace{Slug: "ws-one", Name: "One"},
		bitriseapi.Workspace{Slug: "ws-two", Name: "Two"},
	)

	_, err := runWorkspaceCmd(t, "--set", "ws-two")
	require.NoError(t, err)
	_, err = runWorkspaceCmd(t, "--set", "ws-one")
	require.NoError(t, err)

	got, err := store.NewFile().Load()
	require.NoError(t, err)
	assert.Equal(t, "ws-one", got.WorkspaceID)
	assert.Equal(t, "refresh", got.RefreshToken)
	assert.Equal(t, "pat", got.AuthToken)

	out, err := runWorkspaceCmd(t)
	require.NoError(t, err)
	assert.Equal(t, "ws-one\n", out)
}

// A CI JWT carries its own workspace and outranks the store, so `--set` stores
// the choice but must not appear to change what a build would use.
func TestWorkspaceCmd_setUnderAJWTIsStoredButShadowed(t *testing.T) {
	workspacelessLogin(t)
	organizationsAPI(t, bitriseapi.Workspace{Slug: "ws-one", Name: "One"})
	t.Setenv(authpkg.EnvJWT, serviceJWT(t, "ws-from-jwt"))

	_, err := runWorkspaceCmd(t, "--set", "ws-one")
	require.NoError(t, err)

	got, err := store.NewFile().Load()
	require.NoError(t, err)
	assert.Equal(t, "ws-one", got.WorkspaceID, "the choice is stored for when the JWT is gone")

	out, err := runWorkspaceCmd(t)
	require.NoError(t, err)
	assert.Equal(t, "ws-from-jwt\n", out, "the JWT still wins while it is set")

	assert.Equal(t, authpkg.EnvJWT, shadowingWorkspaceEnv(map[string]string{authpkg.EnvJWT: "jwt"}))
}

func serviceJWT(t *testing.T, workspaceID string) string {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"authorization": map[string]any{
			"permissions": []map[string]any{
				{"rsname": "default", "claims": map[string]any{"org_id": []string{workspaceID}}},
			},
		},
	})
	require.NoError(t, err)

	return "hdr." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

// The VM token is not a login: there is no workspace to print until it is exchanged.
func TestWorkspaceCmd_onAVMTokenOnlyMachineSaysSo(t *testing.T) {
	keyring.MockInit()
	t.Setenv("HOME", t.TempDir())
	t.Setenv(authpkg.EnvAuthToken, "")
	t.Setenv(authpkg.EnvWorkspaceID, "")
	t.Setenv(authpkg.EnvJWT, "")

	_, err := runWorkspaceCmd(t)
	require.Error(t, err)
	require.NotErrorIs(t, err, errVMTokenOnly)

	t.Setenv(authpkg.EnvVMToken, "vm-token")
	t.Setenv(authpkg.EnvVMTokenURL, "https://instance-manager.services.bitrise.io/vm/tokens")

	_, err = runWorkspaceCmd(t)
	require.ErrorIs(t, err, errVMTokenOnly)
}
