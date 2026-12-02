//go:build unit

package interactive

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/cmd/common"
	authpkg "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth/live"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth/store"
)

func TestActivateCmd_HasInteractiveFlag(t *testing.T) {
	flag := common.ActivateCmd.Flags().Lookup("interactive")
	require.NotNil(t, flag, "--interactive flag should be registered on activate command")
	assert.Equal(t, "false", flag.DefValue)
}

func TestPersistCredentials_writesUsernameField(t *testing.T) {
	kc := &stubKeychain{}
	require.NoError(t, persistCredentials(kc, authpkg.TokenSet{}, "ws-1", "tok-1", "alice"))
	assert.Equal(t, "alice", kc.saved.Username)
	assert.Equal(t, "ws-1", kc.saved.WorkspaceID)
	assert.Equal(t, "tok-1", kc.saved.AuthToken)
}

type stubKeychain struct {
	creds authpkg.TokenSet
	saved authpkg.TokenSet
}

func (s *stubKeychain) Load() (authpkg.TokenSet, error) {
	return s.creds, nil
}

func (s *stubKeychain) Save(c authpkg.TokenSet) error {
	s.saved = c

	return nil
}

func (s *stubKeychain) Backend() authpkg.Backend { return authpkg.BackendKeychain }
func (s *stubKeychain) Clear() error             { return nil }

func TestPersistCredentials_preservesOAuthFieldsOnUpdate(t *testing.T) {
	existing := authpkg.TokenSet{
		AuthToken:    "old-tok",
		WorkspaceID:  "old-ws",
		RefreshToken: "refresh-abc",
		JWT:          "jwt-xyz",
	}
	kc := &stubKeychain{}

	require.NoError(t, persistCredentials(kc, existing, "old-ws", "old-tok", "alice"))
	assert.Equal(t, "alice", kc.saved.Username)
	assert.Equal(t, "refresh-abc", kc.saved.RefreshToken, "OAuth refresh token must survive username edit")
	assert.Equal(t, "jwt-xyz", kc.saved.JWT)
}

func TestUsernamePersistable(t *testing.T) {
	assert.True(t, usernamePersistable(authpkg.Origin{Backend: authpkg.BackendKeychain}))
	assert.True(t, usernamePersistable(authpkg.Origin{Backend: authpkg.BackendEnv}))
	assert.True(t, usernamePersistable(authpkg.Origin{}))
	assert.True(t, usernamePersistable(authpkg.Origin{Backend: authpkg.BackendFile, Provenance: authpkg.ProvenanceStatic}))
	assert.False(t, usernamePersistable(authpkg.Origin{Backend: authpkg.BackendJWT}))
	assert.False(t, usernamePersistable(authpkg.Origin{Backend: authpkg.BackendEnv, Provenance: authpkg.ProvenanceOIDC}))
}

func TestDebugFlag_ORsGlobal_ActivateInteractive(t *testing.T) {
	t.Cleanup(func() { common.IsDebugLogMode = false })

	common.IsDebugLogMode = true
	params := struct{ DebugLogging bool }{DebugLogging: false}

	params.DebugLogging = common.DebugEnabled(params.DebugLogging)

	assert.True(t, params.DebugLogging, "global -d must OR into interactive params.DebugLogging")
}

type memStore struct{ ts authpkg.TokenSet }

func (s *memStore) Load() (authpkg.TokenSet, error) { return s.ts, nil }
func (s *memStore) Save(c authpkg.TokenSet) error   { s.ts = c; return nil }
func (s *memStore) Backend() authpkg.Backend        { return authpkg.BackendKeychain }
func (s *memStore) Clear() error                    { return nil }

func TestExportWizardCredential(t *testing.T) {
	for name, tc := range map[string]struct {
		origin   authpkg.Origin
		exported bool
	}{
		"manual prompt":  {authpkg.Origin{}, true},
		"stored login":   {authpkg.Origin{Backend: authpkg.BackendKeychain, Provenance: authpkg.ProvenanceOAuthLogin}, true},
		"env token":      {authpkg.Origin{Backend: authpkg.BackendEnv, Provenance: authpkg.ProvenanceInjected}, true},
		"brokered token": {authpkg.Origin{Backend: authpkg.BackendJWT, Provenance: authpkg.ProvenanceBrokered}, false},
		"CI JWT":         {authpkg.Origin{Backend: authpkg.BackendJWT, Provenance: authpkg.ProvenanceInjected}, false},
		"OIDC token":     {authpkg.Origin{Backend: authpkg.BackendEnv, Provenance: authpkg.ProvenanceOIDC}, false},
	} {
		envs := map[string]string{}
		exportWizardCredential(envs, tc.origin, "ws", "tok")

		if tc.exported {
			assert.Equal(t, map[string]string{authpkg.EnvWorkspaceID: "ws", authpkg.EnvAuthToken: "tok"}, envs, name)
		} else {
			assert.Empty(t, envs, name)
		}
	}
}

// As an env token the brokered JWT would be pinned into the store, where it outranks
// the VM token and is served long after it expired.
func TestExportWizardCredential_BrokeredTokenNeverReachesTheStore(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	vmEnvs := map[string]string{
		authpkg.EnvVMToken:    "vm-token",
		authpkg.EnvVMTokenURL: "https://instance-manager.services.bitrise.io/vm/tokens",
	}
	target := &memStore{}
	brokered := 0
	resolver := &live.Resolver{
		Backends: []store.Store{target},
		Broker: func(context.Context, map[string]string) (authpkg.Credential, error) {
			brokered++

			return authpkg.Credential{Token: "brokered-jwt", WorkspaceID: "brokered-ws", Expiry: time.Now().Add(time.Hour)}, nil
		},
	}

	cred, origin, err := resolver.Resolve(t.Context(), vmEnvs)
	require.NoError(t, err)
	require.Equal(t, authpkg.ProvenanceBrokered, origin.Provenance)

	activationEnvs := maps.Clone(vmEnvs)
	exportWizardCredential(activationEnvs, origin, cred.WorkspaceID, cred.Token)
	_, _, err = resolver.ResolvePinned(t.Context(), activationEnvs, false)
	require.NoError(t, err)
	assert.Empty(t, target.ts.AuthToken, "the brokered token must not be stored")

	_, origin, err = resolver.Resolve(t.Context(), vmEnvs)
	require.NoError(t, err)
	assert.Equal(t, authpkg.ProvenanceBrokered, origin.Provenance)
	assert.Equal(t, 3, brokered)
}

func TestPersistWizardCredentials_ShortLivedIsNeverSaved(t *testing.T) {
	for name, origin := range map[string]authpkg.Origin{
		"OIDC token":     {Backend: authpkg.BackendEnv, Provenance: authpkg.ProvenanceOIDC},
		"brokered token": {Backend: authpkg.BackendJWT, Provenance: authpkg.ProvenanceBrokered},
	} {
		kc := &stubKeychain{}
		fake := &fakeSaveFn{}

		persistWizardCredentialsTo(silentLogger(), kc, fake.fn(),
			wizardAuth{Origin: origin},
			wizardCredentials{WorkspaceID: "ws-1", AuthToken: "tok-1", Username: "alice"})

		assert.Empty(t, fake.calls, name)
		assert.Empty(t, kc.saved.AuthToken, name)
	}
}

// Saved or exported, the block's PAT would outrank the VM token whose exchange only failed
// this once.
func TestWizard_BlockPATBesideAVMTokenIsNeitherSavedNorExported(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	static := authpkg.Origin{Backend: authpkg.BackendFile, Provenance: authpkg.ProvenanceStatic}
	blockPAT := func(envs map[string]string) wizardAuth {
		kc := &stubKeychain{}
		r := newResolver(kc, envs, "")
		r.Resolver.AnalyticsBlock = func() (authpkg.Credential, authpkg.Origin, bool) {
			return authpkg.Credential{Token: "block-pat", WorkspaceID: "block-ws"}, static, true
		}
		r.Resolver.Broker = func(context.Context, map[string]string) (authpkg.Credential, error) {
			return authpkg.Credential{}, errors.New("instance-manager unavailable")
		}

		return r.Resolve(t.Context())
	}
	vmEnvs := map[string]string{
		authpkg.EnvVMToken:    "vm-token",
		authpkg.EnvVMTokenURL: "https://instance-manager.services.bitrise.io/vm/tokens",
	}

	for name, tc := range map[string]struct {
		envs map[string]string
		kept bool
	}{
		"beside a VM token": {vmEnvs, false},
		"no VM token":       {map[string]string{}, true},
	} {
		auth := blockPAT(tc.envs)
		require.Equal(t, static, auth.Origin, name)
		require.Equal(t, "block-pat", auth.Config.Token, name)

		fake := &fakeSaveFn{}
		persistWizardCredentialsTo(silentLogger(), &stubKeychain{}, fake.fn(), auth,
			wizardCredentials{WorkspaceID: auth.Config.WorkspaceID, AuthToken: auth.Config.Token})
		activationEnvs := maps.Clone(tc.envs)
		exportWizardCredential(activationEnvs, auth.Origin, auth.Config.WorkspaceID, auth.Config.Token)

		assert.Equal(t, tc.kept, len(fake.calls) == 1, name)
		assert.Equal(t, tc.kept, activationEnvs[authpkg.EnvAuthToken] == "block-pat", name)
	}
}
