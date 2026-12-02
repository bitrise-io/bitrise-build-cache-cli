//go:build unit

package doctor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	keyring "github.com/zalando/go-keyring"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	authpkg "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth/keychain"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth/store"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/build_cache/kv"
	multiplatformconfig "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/multiplatform"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/toolconfig"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/utils"
)

// ──────────────────────────── fakes ────────────────────────────

type fakeKeyring struct {
	store      map[string]string
	setErr     error
	getErr     error
	deleteErr  error
	getReturns string
}

func (f *fakeKeyring) key(s, a string) string { return s + "|" + a }

func (f *fakeKeyring) Set(s, a, secret string) error {
	if f.setErr != nil {
		return f.setErr
	}
	f.store[f.key(s, a)] = secret

	return nil
}

func (f *fakeKeyring) Get(s, a string) (string, error) {
	if f.getErr != nil {
		return "", f.getErr
	}
	if f.getReturns != "" {
		return f.getReturns, nil
	}
	v, ok := f.store[f.key(s, a)]
	if !ok {
		return "", errors.New("not found")
	}

	return v, nil
}

func (f *fakeKeyring) Delete(s, a string) error {
	if f.deleteErr != nil {
		return f.deleteErr
	}
	delete(f.store, f.key(s, a))

	return nil
}

func newFakeKeyring() *fakeKeyring { return &fakeKeyring{store: map[string]string{}} }

type fakeAuthStore struct {
	creds authpkg.TokenSet
	err   error
}

func (f fakeAuthStore) Backend() authpkg.Backend        { return authpkg.BackendKeychain }
func (f fakeAuthStore) Load() (authpkg.TokenSet, error) { return f.creds, f.err }
func (f fakeAuthStore) Save(authpkg.TokenSet) error     { return nil }
func (f fakeAuthStore) Clear() error                    { return nil }

// ──────────────────────────── Overall + version ────────────────────────────

func TestReport_Overall(t *testing.T) {
	tests := []struct {
		name  string
		items []ReportItem
		want  State
	}{
		{"empty", nil, StateOK},
		{"all ok", []ReportItem{{Result: Result{State: StateOK}}}, StateOK},
		{"warn", []ReportItem{{Result: Result{State: StateOK}}, {Result: Result{State: StateWarn}}}, StateWarn},
		{"error wins", []ReportItem{{Result: Result{State: StateWarn}}, {Result: Result{State: StateError}}}, StateError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, computeOverall(tt.items))
		})
	}
}

func TestIsLocalBuild(t *testing.T) {
	tests := []struct {
		v    string
		want bool
	}{
		{"devel", true},
		{"", false},
		{"v2.8.3", false},
		{"v2.8.4-0.20260603111341-4d0e865a220a+dirty", true},
		{"v2.8.4+local", true},
		{"v2.9.0-rc1", false},
	}
	for _, tt := range tests {
		t.Run(tt.v, func(t *testing.T) {
			assert.Equal(t, tt.want, isLocalBuild(tt.v))
		})
	}
}

// ──────────────────────────── auth ────────────────────────────

func newMinimalDoctor(t *testing.T) *Doctor {
	t.Helper()

	return &Doctor{
		Envs:               map[string]string{},
		AuthBackends:       []store.Store{fakeAuthStore{creds: authpkg.TokenSet{AuthToken: "t", WorkspaceID: "w"}}},
		Keyring:            newFakeKeyring(),
		CLIVersion:         "devel",
		HTTPClient:         &http.Client{},
		LatestReleaseTag:   func(context.Context, *http.Client) (string, error) { return "", nil },
		LookPath:           func(string) (string, error) { return "/usr/local/bin/ccache", nil },
		StateDirCandidates: []string{},
		ActivatedTools:     func() map[toolconfig.Tool]bool { return map[toolconfig.Tool]bool{} },
		BackendProbe: func(context.Context, authpkg.Credential, map[string]string) (time.Duration, error) {
			return time.Millisecond, nil
		},
	}
}

func TestAuthCheck_keychainWins(t *testing.T) {
	r := newMinimalDoctor(t)
	r.AuthBackends = []store.Store{fakeAuthStore{creds: authpkg.TokenSet{AuthToken: "tok", WorkspaceID: "ws-kc"}}}

	res := r.authCheck().Diagnose(context.Background())
	assert.Equal(t, StateOK, res.State)
	assert.Contains(t, res.Detail, "OS keychain")
	assert.Contains(t, res.Detail, "ws-kc")
}

func TestAuthCheck_envFallback(t *testing.T) {
	r := newMinimalDoctor(t)
	r.AuthBackends = []store.Store{fakeAuthStore{err: keychain.ErrNotFound}}
	r.Envs = map[string]string{
		"BITRISE_BUILD_CACHE_AUTH_TOKEN":   "env-tok",
		"BITRISE_BUILD_CACHE_WORKSPACE_ID": "ws-env",
	}

	res := r.authCheck().Diagnose(context.Background())
	assert.Equal(t, StateOK, res.State)
	assert.Contains(t, res.Detail, "environment variables")
	assert.Contains(t, res.Detail, "ws-env")
}

func TestAuthCheck_missingIsError(t *testing.T) {
	r := newMinimalDoctor(t)
	r.AuthBackends = []store.Store{fakeAuthStore{err: keychain.ErrNotFound}}

	res := r.authCheck().Diagnose(context.Background())
	assert.Equal(t, StateError, res.State)
	assert.True(t, res.Fixable, "missing creds → Fix re-launches the activate wizard")
}

func TestAuthCheck_fixerIsAuthPromptFixer(t *testing.T) {
	r := newMinimalDoctor(t)
	r.AuthBackends = []store.Store{fakeAuthStore{err: keychain.ErrNotFound}}

	res := r.authCheck().Diagnose(context.Background())
	require.IsType(t, AuthPromptFixer{}, res.Fixer)
}

func TestAuthCheck_workspacelessLoginFailsWithThePickerFixer(t *testing.T) {
	r := newMinimalDoctor(t)
	r.AuthBackends = []store.Store{fakeAuthStore{creds: authpkg.TokenSet{AuthToken: "pat", RefreshToken: "refresh"}}}

	res := r.authCheck().Diagnose(context.Background())
	assert.Equal(t, StateError, res.State)
	assert.Contains(t, res.Detail, "no workspace")
	assert.True(t, res.Fixable)
	require.IsType(t, WorkspacePickFixer{}, res.Fixer)
}

// ──────────────────────────── keychain smoke ────────────────────────────

func TestKeychainSmokeCheck_happy(t *testing.T) {
	r := &Doctor{Keyring: newFakeKeyring()}
	res := r.keychainSmokeCheck().Diagnose(context.Background())
	assert.Equal(t, StateOK, res.State)
}

func TestKeychainSmokeCheck_setFails(t *testing.T) {
	r := &Doctor{Keyring: &fakeKeyring{store: map[string]string{}, setErr: errors.New("dbus down")}}
	res := r.keychainSmokeCheck().Diagnose(context.Background())
	assert.Equal(t, StateError, res.State)
}

func TestKeychainSmokeCheck_getMismatch(t *testing.T) {
	r := &Doctor{Keyring: &fakeKeyring{store: map[string]string{}, getReturns: "wrong"}}
	res := r.keychainSmokeCheck().Diagnose(context.Background())
	assert.Equal(t, StateError, res.State)
	assert.Contains(t, res.Detail, "mismatched")
}

func TestKeychainSmokeCheck_deleteFailIsWarn(t *testing.T) {
	r := &Doctor{Keyring: &fakeKeyring{store: map[string]string{}, deleteErr: errors.New("denied")}}
	res := r.keychainSmokeCheck().Diagnose(context.Background())
	assert.Equal(t, StateWarn, res.State)
}

// ──────────────────────────── xcelerate proxy ────────────────────────────

// A missing socket pre-first-build is normal: the proxy spawns on first use.
func TestXcelerateProxyCheck_notRunningIsIdle(t *testing.T) {
	r := &Doctor{
		Envs:               map[string]string{"BITRISE_XCELERATE_PROXY_SOCKET_PATH": filepath.Join(t.TempDir(), "missing.sock")},
		ActivatedTools:     func() map[toolconfig.Tool]bool { return map[toolconfig.Tool]bool{toolconfig.Xcelerate: true} },
		LazyXcelerateProxy: true,
	}

	res := r.xcelerateProxyCheck().Diagnose(context.Background())
	assert.Equal(t, StateOK, res.State)
	assert.Contains(t, res.Detail, "idle; starts on first build")
	assert.False(t, res.Fixable)
}

// Default (wrapper-gate) sees a missing socket as a startup failure, since the
// wrapper has already started the proxy by the time the check runs.
func TestXcelerateProxyCheck_notRunningWarnsByDefault(t *testing.T) {
	r := &Doctor{
		Envs:           map[string]string{"BITRISE_XCELERATE_PROXY_SOCKET_PATH": filepath.Join(t.TempDir(), "missing.sock")},
		ActivatedTools: func() map[toolconfig.Tool]bool { return map[toolconfig.Tool]bool{toolconfig.Xcelerate: true} },
	}

	res := r.xcelerateProxyCheck().Diagnose(context.Background())
	assert.Equal(t, StateWarn, res.State)
	assert.True(t, res.Fixable)
	assert.NotNil(t, res.Fixer)
}

func TestXcelerateProxyCheck_skippedWhenNotActivated(t *testing.T) {
	r := &Doctor{
		Envs:           map[string]string{"BITRISE_XCELERATE_PROXY_SOCKET_PATH": filepath.Join(t.TempDir(), "missing.sock")},
		ActivatedTools: func() map[toolconfig.Tool]bool { return nil },
	}

	res := r.xcelerateProxyCheck().Diagnose(context.Background())
	assert.Equal(t, StateOK, res.State)
	assert.Contains(t, res.Detail, "skipped")
}

// ──────────────────────────── xcelerate wrapper path ────────────────────────────

func TestXcelerateWrapperPathCheck_skippedWhenNotActivated(t *testing.T) {
	r := &Doctor{ActivatedTools: func() map[toolconfig.Tool]bool { return nil }}

	res := r.xcelerateWrapperPathCheck().Diagnose(context.Background())
	assert.Equal(t, StateOK, res.State)
	assert.Contains(t, res.Detail, "skipped")
}

func TestXcelerateWrapperPathCheck_wrapperOnPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	binDir := filepath.Join(home, ".bitrise-xcelerate", "bin")
	require.NoError(t, os.MkdirAll(binDir, 0o755))

	lookPath := func(name string) (string, error) {
		return filepath.Join(binDir, name), nil
	}

	r := &Doctor{
		ActivatedTools: func() map[toolconfig.Tool]bool { return map[toolconfig.Tool]bool{toolconfig.Xcelerate: true} },
		LookPath:       lookPath,
	}

	res := r.xcelerateWrapperPathCheck().Diagnose(context.Background())
	assert.Equal(t, StateOK, res.State)
	assert.Contains(t, res.Detail, "xcodebuild")
	assert.Contains(t, res.Detail, "xcrun")
}

func TestXcelerateWrapperPathCheck_mismatchIsWarn(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	r := &Doctor{
		ActivatedTools: func() map[toolconfig.Tool]bool { return map[toolconfig.Tool]bool{toolconfig.Xcelerate: true} },
		LookPath:       func(string) (string, error) { return "/usr/bin/xcodebuild", nil },
	}

	res := r.xcelerateWrapperPathCheck().Diagnose(context.Background())
	assert.Equal(t, StateWarn, res.State)
	assert.Contains(t, res.Detail, "xcodebuild resolves to /usr/bin/xcodebuild")
	assert.Contains(t, res.Detail, "source ~/.zshrc")
}

func TestXcelerateWrapperPathCheck_notOnPathIsWarn(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	r := &Doctor{
		ActivatedTools: func() map[toolconfig.Tool]bool { return map[toolconfig.Tool]bool{toolconfig.Xcelerate: true} },
		LookPath:       func(string) (string, error) { return "", errors.New("not found") },
	}

	res := r.xcelerateWrapperPathCheck().Diagnose(context.Background())
	assert.Equal(t, StateWarn, res.State)
	assert.Contains(t, res.Detail, "xcodebuild not on PATH")
}

func TestXcelerateWrapperPathCheck_symlinkedWrapperIsOK(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	binDir := filepath.Join(home, ".bitrise-xcelerate", "bin")
	require.NoError(t, os.MkdirAll(binDir, 0o755))

	realDir := filepath.Join(home, "real-bin")
	require.NoError(t, os.MkdirAll(realDir, 0o755))
	for _, name := range []string{"xcodebuild", "xcrun"} {
		realPath := filepath.Join(realDir, name)
		require.NoError(t, os.WriteFile(realPath, nil, 0o755))
		require.NoError(t, os.Symlink(realPath, filepath.Join(binDir, name)))
	}

	r := &Doctor{
		ActivatedTools: func() map[toolconfig.Tool]bool { return map[toolconfig.Tool]bool{toolconfig.Xcelerate: true} },
		LookPath: func(name string) (string, error) {
			return filepath.Join(realDir, name), nil
		},
	}

	res := r.xcelerateWrapperPathCheck().Diagnose(context.Background())
	assert.Equal(t, StateOK, res.State)
}

// ──────────────────────────── ccache ────────────────────────────

func TestCcacheHelperCheck_noSocketIsWarn(t *testing.T) {
	r := &Doctor{Envs: map[string]string{"BITRISE_CCACHE_IPC_SOCKET_PATH": filepath.Join(t.TempDir(), "missing.sock")}}
	res := r.ccacheHelperCheck().Diagnose(context.Background())
	assert.Equal(t, StateWarn, res.State)
}

func TestCcacheBinaryCheck_present(t *testing.T) {
	r := &Doctor{LookPath: func(string) (string, error) { return "/usr/local/bin/ccache", nil }}
	res := r.ccacheBinaryCheck().Diagnose(context.Background())
	assert.Equal(t, StateOK, res.State)
}

func TestCcacheBinaryCheck_missingIsWarn(t *testing.T) {
	r := &Doctor{LookPath: func(string) (string, error) { return "", errors.New("not found") }}
	res := r.ccacheBinaryCheck().Diagnose(context.Background())
	assert.Equal(t, StateWarn, res.State)
}

func TestCcacheBinaryCheck_skippedWhenCcacheNotActivated(t *testing.T) {
	r := &Doctor{
		ActivatedTools: func() map[toolconfig.Tool]bool { return map[toolconfig.Tool]bool{toolconfig.Xcelerate: true} },
		LookPath:       func(string) (string, error) { return "", errors.New("not found") },
	}
	res := r.ccacheBinaryCheck().Diagnose(context.Background())
	assert.Equal(t, StateOK, res.State)
	assert.Equal(t, "skipped (c++ not activated)", res.Detail)
}

// ──────────────────────────── log-dirs ────────────────────────────

func TestLogDirsCheck_missingIsFixable(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)

	r := &Doctor{StateDirCandidates: []string{filepath.Join(tmp, "a"), filepath.Join(tmp, "b")}}
	res := r.logDirsCheck().Diagnose(context.Background())
	assert.Equal(t, StateWarn, res.State)
	assert.True(t, res.Fixable)
}

func TestLogDirsCheck_FixCreatesMissing(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)

	r := &Doctor{StateDirCandidates: []string{filepath.Join(tmp, "new-a")}}
	res := r.logDirsCheck().Diagnose(context.Background())
	require.NotNil(t, res.Fixer)
	_, err := res.Fixer.Fix()
	require.NoError(t, err)
	_, statErr := os.Stat(filepath.Join(tmp, "new-a"))
	assert.NoError(t, statErr)
}

// ──────────────────────────── version ────────────────────────────

func TestCLIVersionCheck_localBuildSkipsNetwork(t *testing.T) {
	r := &Doctor{
		CLIVersion: "v2.8.4-0.xxx+dirty",
		HTTPClient: &http.Client{},
		LatestReleaseTag: func(context.Context, *http.Client) (string, error) {
			t.Fatal("LatestReleaseTag should not be called for local builds")

			return "", nil
		},
	}

	res := r.cliVersionCheck().Diagnose(context.Background())
	assert.Equal(t, StateWarn, res.State, "local builds should warn — customers shouldn't run self-built CLIs")
	assert.Contains(t, res.Detail, "local build")
}

func TestCLIVersionCheck_behindWarns(t *testing.T) {
	r := &Doctor{
		CLIVersion:       "v2.8.0",
		HTTPClient:       &http.Client{},
		LatestReleaseTag: func(context.Context, *http.Client) (string, error) { return "v2.8.3", nil },
	}

	res := r.cliVersionCheck().Diagnose(context.Background())
	assert.Equal(t, StateWarn, res.State)
}

func TestCLIVersionCheck_networkErrorWarns(t *testing.T) {
	r := &Doctor{
		CLIVersion:       "v2.8.3",
		HTTPClient:       &http.Client{},
		LatestReleaseTag: func(context.Context, *http.Client) (string, error) { return "", errors.New("offline") },
	}

	res := r.cliVersionCheck().Diagnose(context.Background())
	assert.Equal(t, StateWarn, res.State)
}

// ──────────────────────────── Run + Options ────────────────────────────

func TestRun_appliesFixesWhenAsked(t *testing.T) {
	tmp := t.TempDir()
	missing := filepath.Join(tmp, "logs")

	r := newMinimalDoctor(t)
	r.StateDirCandidates = []string{missing}

	report := r.Run(context.Background(), Options{ApplyFixes: true, SkipUpdateCheck: true})

	var found bool
	for _, it := range report.Items {
		if it.Name == "log-dirs" && it.FixResult != nil {
			found = true
		}
	}
	assert.True(t, found, "log-dirs fix should have been applied")
	_, err := os.Stat(missing)
	assert.NoError(t, err)
}

func TestRun_skipsFixesWhenNotAsked(t *testing.T) {
	tmp := t.TempDir()
	missing := filepath.Join(tmp, "logs")

	r := newMinimalDoctor(t)
	r.StateDirCandidates = []string{missing}

	report := r.Run(context.Background(), Options{ApplyFixes: false, SkipUpdateCheck: true})

	for _, it := range report.Items {
		assert.Nil(t, it.FixResult)
	}
	_, err := os.Stat(missing)
	assert.True(t, os.IsNotExist(err))
}

func TestRun_skipUpdateCheckOmitsVersionItem(t *testing.T) {
	r := newMinimalDoctor(t)

	report := r.Run(context.Background(), Options{SkipUpdateCheck: true})

	for _, it := range report.Items {
		assert.NotEqual(t, "cli-version", it.Name, "cli-version should be omitted when SkipUpdateCheck=true")
	}
}

func TestRun_includesVersionByDefault(t *testing.T) {
	r := newMinimalDoctor(t)

	report := r.Run(context.Background(), Options{})

	var found bool
	for _, it := range report.Items {
		if it.Name == "cli-version" {
			found = true
		}
	}
	assert.True(t, found, "cli-version check should run by default")
}

// ──────────────────────────── auth-backend ────────────────────────────

func TestAuthBackendCheck_skippedWhenNoCreds(t *testing.T) {
	// Empty backends keep the check off the dev machine's real keychain.
	r := &Doctor{Envs: map[string]string{}, AuthBackends: []store.Store{fakeAuthStore{err: keychain.ErrNotFound}}}
	res := r.authBackendCheck().Diagnose(context.Background())
	assert.Equal(t, StateOK, res.State)
	assert.Contains(t, res.Detail, "skipped")
	assert.Contains(t, res.Detail, "source=none", "skip detail must surface the source for parity with non-skip output")
	assert.Contains(t, res.Detail, "BITRISE_BUILD_CACHE_AUTH_TOKEN", "skip detail must surface the underlying resolver error")
}

func TestAuthBackendCheck_okOnSuccessfulProbe(t *testing.T) {
	envs := map[string]string{
		authpkg.EnvAuthToken:   "tok",
		authpkg.EnvWorkspaceID: "ws-1",
	}

	r := &Doctor{
		Envs: envs,
		BackendProbe: func(_ context.Context, _ authpkg.Credential, _ map[string]string) (time.Duration, error) {
			return 47 * time.Millisecond, nil
		},
	}

	res := r.authBackendCheck().Diagnose(context.Background())
	assert.Equal(t, StateOK, res.State)
	assert.Contains(t, res.Detail, "latency 47ms")
	assert.Contains(t, res.Detail, "ws-1")
}

func TestAuthBackendCheck_unauthenticatedIsError(t *testing.T) {
	envs := map[string]string{
		authpkg.EnvAuthToken:   "tok",
		authpkg.EnvWorkspaceID: "ws-1",
	}

	r := &Doctor{
		Envs: envs,
		BackendProbe: func(_ context.Context, _ authpkg.Credential, _ map[string]string) (time.Duration, error) {
			return 30 * time.Millisecond, status.Error(codes.Unauthenticated, "bad token")
		},
	}

	res := r.authBackendCheck().Diagnose(context.Background())
	assert.Equal(t, StateError, res.State)
	assert.Contains(t, res.Detail, "auth-failed")
}

func TestAuthBackendCheck_permissionDeniedIsWorkspaceMisconfig(t *testing.T) {
	envs := map[string]string{
		authpkg.EnvAuthToken:   "tok",
		authpkg.EnvWorkspaceID: "ws-1",
	}

	r := &Doctor{
		Envs: envs,
		BackendProbe: func(_ context.Context, _ authpkg.Credential, _ map[string]string) (time.Duration, error) {
			return 30 * time.Millisecond, status.Error(codes.PermissionDenied, "no access")
		},
	}

	res := r.authBackendCheck().Diagnose(context.Background())
	assert.Equal(t, StateError, res.State)
	assert.Contains(t, res.Detail, "workspace-misconfig")
}

func TestAuthBackendCheck_unavailableIsWarn(t *testing.T) {
	envs := map[string]string{
		authpkg.EnvAuthToken:   "tok",
		authpkg.EnvWorkspaceID: "ws-1",
	}

	r := &Doctor{
		Envs: envs,
		BackendProbe: func(_ context.Context, _ authpkg.Credential, _ map[string]string) (time.Duration, error) {
			return 5 * time.Second, status.Error(codes.Unavailable, "connection refused")
		},
	}

	res := r.authBackendCheck().Diagnose(context.Background())
	assert.Equal(t, StateWarn, res.State)
	assert.Contains(t, res.Detail, "network")
}

func TestRun_skipBackendProbeOmitsItem(t *testing.T) {
	r := newMinimalDoctor(t)

	report := r.Run(context.Background(), Options{SkipUpdateCheck: true, SkipBackendProbe: true})

	for _, it := range report.Items {
		assert.NotEqual(t, "auth-backend", it.Name, "auth-backend should be omitted when SkipBackendProbe=true")
	}
}

func TestBackendErrorState_kvSentinelUnauthenticated(t *testing.T) {
	assert.Equal(t, StateError, backendErrorState(kv.ErrCacheUnauthenticated))
}

func TestBackendErrorDetail_kvSentinelUnauthenticated(t *testing.T) {
	cfg := authpkg.Credential{WorkspaceID: "ws-1"}
	got := backendErrorDetail(kv.ErrCacheUnauthenticated, cfg, authpkg.Origin{Backend: authpkg.BackendKeychain}.ShortLabel(), 30*time.Millisecond)
	assert.Contains(t, got, "auth-failed")
	assert.Contains(t, got, "source=keychain")
	assert.Contains(t, got, "ws-1")
}

func TestBackendErrorState_nonPrintableTokenIsError(t *testing.T) {
	assert.Equal(t, StateError, backendErrorState(authpkg.ErrTokenNonPrintable))
}

// A resolver error of ErrTokenNonPrintable must surface as a fixable
// StateError, not fall through into the "no credentials" skipped path.
func TestAuthBackendCheck_nonPrintableTokenAtResolveTime(t *testing.T) {
	envs := map[string]string{
		authpkg.EnvAuthToken:   "tok\x01en",
		authpkg.EnvWorkspaceID: "ws-1",
	}

	r := &Doctor{Envs: envs, AuthBackends: []store.Store{fakeAuthStore{err: keychain.ErrNotFound}}}

	res := r.authBackendCheck().Diagnose(context.Background())
	assert.Equal(t, StateError, res.State)
	assert.Contains(t, res.Detail, "token-malformed")
	assert.Contains(t, res.Detail, authpkg.EnvAuthToken)
}

func TestAuthBackendCheck_authFailureIsFixable(t *testing.T) {
	envs := map[string]string{authpkg.EnvAuthToken: "tok", authpkg.EnvWorkspaceID: "ws-1"}

	cases := []struct {
		name string
		err  error
	}{
		{"kv sentinel Unauthenticated", kv.ErrCacheUnauthenticated},
		{"status Unauthenticated", status.Error(codes.Unauthenticated, "bad token")},
		{"status PermissionDenied", status.Error(codes.PermissionDenied, "no access")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &Doctor{
				Envs: envs,
				BackendProbe: func(_ context.Context, _ authpkg.Credential, _ map[string]string) (time.Duration, error) {
					return 10 * time.Millisecond, tc.err
				},
			}

			res := r.authBackendCheck().Diagnose(context.Background())
			assert.True(t, res.Fixable, "auth-class failures must be marked Fixable so doctor --fix can offer the wizard")
		})
	}
}

func TestAuthBackendCheck_transientErrorNotFixable(t *testing.T) {
	envs := map[string]string{authpkg.EnvAuthToken: "tok", authpkg.EnvWorkspaceID: "ws-1"}

	r := &Doctor{
		Envs: envs,
		BackendProbe: func(_ context.Context, _ authpkg.Credential, _ map[string]string) (time.Duration, error) {
			return 5 * time.Second, status.Error(codes.Unavailable, "connection refused")
		},
	}

	res := r.authBackendCheck().Diagnose(context.Background())
	assert.False(t, res.Fixable, "transport blips must not trigger a wizard re-launch")
}

func TestAuthPromptFixer_invokesInjectedPrompt(t *testing.T) {
	called := false
	f := AuthPromptFixer{Prompt: func() (string, string, error) {
		called = true

		return "ws-x", "tok-x", nil
	}}

	detail, err := f.Fix()
	require.NoError(t, err)
	assert.True(t, called)
	assert.Contains(t, detail, "ws-x")
}

func TestAuthPromptFixer_propagatesPromptError(t *testing.T) {
	f := AuthPromptFixer{Prompt: func() (string, string, error) { return "", "", errors.New("user aborted") }}

	_, err := f.Fix()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "user aborted")
}

func TestProbeKey_lengthAndPrefix(t *testing.T) {
	k, err := probeKey()
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(k, "doctor-probe-"), "got %q", k)
	assert.Len(t, k, len("doctor-probe-")+2*backendProbeKeyBytes, "8 hex chars expected for 4 random bytes")
}

// ──────────────────────────── start-service + update fixes ────────────────────────────

// Pre-first-build there is no proxy, so there is nothing to fix.
func TestXcelerateProxyCheck_noSocketHasNoFixer(t *testing.T) {
	r := &Doctor{
		Envs:               map[string]string{"BITRISE_XCELERATE_PROXY_SOCKET_PATH": filepath.Join(t.TempDir(), "missing.sock")},
		ActivatedTools:     func() map[toolconfig.Tool]bool { return map[toolconfig.Tool]bool{toolconfig.Xcelerate: true} },
		LazyXcelerateProxy: true,
	}

	res := r.xcelerateProxyCheck().Diagnose(context.Background())
	assert.Equal(t, StateOK, res.State)
	assert.Nil(t, res.Fixer)
}

func TestCcacheHelperCheck_noSocketIsFixable(t *testing.T) {
	r := &Doctor{
		Envs:           map[string]string{"BITRISE_CCACHE_IPC_SOCKET_PATH": filepath.Join(t.TempDir(), "missing.sock")},
		ActivatedTools: func() map[toolconfig.Tool]bool { return map[toolconfig.Tool]bool{toolconfig.Ccache: true} },
	}
	res := r.ccacheHelperCheck().Diagnose(context.Background())
	assert.Equal(t, StateWarn, res.State)
	assert.True(t, res.Fixable)
}

func TestCcacheHelperCheck_fixerStartsHelperWhenNoSocket(t *testing.T) {
	r := &Doctor{
		Envs:           map[string]string{"BITRISE_CCACHE_IPC_SOCKET_PATH": filepath.Join(t.TempDir(), "missing.sock")},
		ActivatedTools: func() map[toolconfig.Tool]bool { return map[toolconfig.Tool]bool{toolconfig.Ccache: true} },
	}

	res := r.ccacheHelperCheck().Diagnose(context.Background())
	require.IsType(t, StartServiceFixer{}, res.Fixer)
}

func TestCcacheHelperCheck_stuckSocketFixerStartsHelper(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "doctor-ccache-stuck-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socketPath := filepath.Join(dir, "stale.sock")
	f, err := os.Create(socketPath)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	r := &Doctor{
		Envs:           map[string]string{"BITRISE_CCACHE_IPC_SOCKET_PATH": socketPath},
		ActivatedTools: func() map[toolconfig.Tool]bool { return map[toolconfig.Tool]bool{toolconfig.Ccache: true} },
	}

	res := r.ccacheHelperCheck().Diagnose(context.Background())
	assert.Equal(t, StateWarn, res.State)
	assert.Contains(t, res.Detail, "stuck")
	require.IsType(t, StartServiceFixer{}, res.Fixer)
}

func TestCLIVersionCheck_behindIsFixable(t *testing.T) {
	r := &Doctor{
		CLIVersion:       "v2.8.3",
		HTTPClient:       &http.Client{},
		LatestReleaseTag: func(context.Context, *http.Client) (string, error) { return "v2.9.0", nil },
	}

	res := r.cliVersionCheck().Diagnose(context.Background())
	assert.Equal(t, StateWarn, res.State)
	assert.True(t, res.Fixable)
}

func TestCLIVersionCheck_localBuildIsNotFixable(t *testing.T) {
	r := &Doctor{CLIVersion: "devel"}

	res := r.cliVersionCheck().Diagnose(context.Background())
	assert.Equal(t, StateWarn, res.State)
	assert.False(t, res.Fixable, "local builds should not auto-upgrade")
}

func TestCLIVersionCheck_fixerIsUpdateFixer(t *testing.T) {
	r := &Doctor{
		CLIVersion:       "v2.8.3",
		HTTPClient:       &http.Client{},
		LatestReleaseTag: func(context.Context, *http.Client) (string, error) { return "v2.9.0", nil },
	}

	res := r.cliVersionCheck().Diagnose(context.Background())
	require.IsType(t, UpdateFixer{}, res.Fixer)
}

func TestXcelerateProxyCheck_stuckSocketFixerStartsAProxy(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "doctor-xcelerate-stuck-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socketPath := filepath.Join(dir, "stale.sock")
	f, err := os.Create(socketPath)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	r := &Doctor{
		Envs:           map[string]string{"BITRISE_XCELERATE_PROXY_SOCKET_PATH": socketPath},
		ActivatedTools: func() map[toolconfig.Tool]bool { return map[toolconfig.Tool]bool{toolconfig.Xcelerate: true} },
	}

	res := r.xcelerateProxyCheck().Diagnose(context.Background())
	assert.Equal(t, StateWarn, res.State)
	assert.Contains(t, res.Detail, "stuck")
	require.IsType(t, StartServiceFixer{}, res.Fixer)
}

func TestUpdateFixer_invokesInjectedUpdate(t *testing.T) {
	called := false
	f := UpdateFixer{Update: func(context.Context) error {
		called = true

		return nil
	}}

	detail, err := f.Fix()
	require.NoError(t, err)
	assert.True(t, called)
	assert.Contains(t, detail, "update")
}

func TestUpdateFixer_propagatesError(t *testing.T) {
	f := UpdateFixer{Update: func(context.Context) error { return errors.New("brew lock") }}

	_, err := f.Fix()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "brew lock")
}

func TestLogDirsFixer_createsMissingDirs(t *testing.T) {
	tmp := t.TempDir()
	a := filepath.Join(tmp, "a")
	b := filepath.Join(tmp, "b")

	f := LogDirsFixer{Candidates: []string{a, b}}

	detail, err := f.Fix()
	require.NoError(t, err)
	assert.Contains(t, detail, a)
	assert.Contains(t, detail, b)

	for _, p := range []string{a, b} {
		info, statErr := os.Stat(p)
		require.NoError(t, statErr)
		assert.True(t, info.IsDir())
	}
}

func TestLogDirsFixer_skipsExisting(t *testing.T) {
	tmp := t.TempDir()
	existing := filepath.Join(tmp, "exists")
	missing := filepath.Join(tmp, "missing")
	require.NoError(t, os.MkdirAll(existing, 0o755))

	f := LogDirsFixer{Candidates: []string{existing, missing}}

	detail, err := f.Fix()
	require.NoError(t, err)
	assert.NotContains(t, detail, existing)
	assert.Contains(t, detail, missing)
}

func TestRemoveFileFixer_removesAndLabels(t *testing.T) {
	tmp := t.TempDir()
	target := filepath.Join(tmp, "stale.pid")
	require.NoError(t, os.WriteFile(target, []byte("99999"), 0o600))

	f := RemoveFileFixer{Path: target, Label: "stale pid file"}

	detail, err := f.Fix()
	require.NoError(t, err)
	assert.Contains(t, detail, "stale pid file")
	assert.Contains(t, detail, target)

	_, statErr := os.Stat(target)
	assert.True(t, os.IsNotExist(statErr))
}

func TestRemoveFileFixer_missingFileIsError(t *testing.T) {
	f := RemoveFileFixer{Path: filepath.Join(t.TempDir(), "nope"), Label: "missing"}

	_, err := f.Fix()
	require.Error(t, err)
}

// The proxy listens on the path activation recorded, which can come from
// --proxy-socket-path and never reaches the env chain. Checking the env-or-default
// path instead reports a healthy proxy as down on every build.
func TestXcelerateProxyCheck_usesThePathActivationRecorded(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	// Short dir: a unix socket path has a ~104 byte limit.
	sockDir, err := os.MkdirTemp("/tmp", "doctor-cfg-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	recorded := filepath.Join(sockDir, "recorded.sock")
	ln, err := net.Listen("unix", recorded)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	require.NoError(t, os.MkdirAll(filepath.Join(home, ".bitrise-xcelerate"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(home, ".bitrise-xcelerate", "config.json"),
		[]byte(`{"proxySocketPath":"`+recorded+`"}`), 0o600))

	r := &Doctor{
		// A different path, as a stale env var or plain default would give.
		Envs:           map[string]string{"BITRISE_XCELERATE_PROXY_SOCKET_PATH": filepath.Join(sockDir, "elsewhere.sock")},
		ActivatedTools: func() map[toolconfig.Tool]bool { return map[toolconfig.Tool]bool{toolconfig.Xcelerate: true} },
	}

	res := r.xcelerateProxyCheck().Diagnose(context.Background())

	assert.Equal(t, StateOK, res.State, "detail: %s", res.Detail)
}

func oidcDoctorEnvs() map[string]string {
	return map[string]string{
		authpkg.EnvOIDCPolicyID:           "policy-uuid",
		authpkg.EnvWorkspaceID:            "ws-oidc",
		authpkg.EnvGitHubOIDCRequestURL:   "https://example.com/idtoken",
		authpkg.EnvGitHubOIDCRequestToken: "request-token",
	}
}

// The check is offline and never exchanges, so before the first exchange there is
// nothing on the machine, and that is not "no credentials".
func TestAuthCheck_OIDCBeforeTheFirstExchangeIsNotMissing(t *testing.T) {
	r := newMinimalDoctor(t)
	r.AuthBackends = []store.Store{fakeAuthStore{err: keychain.ErrNotFound}}
	r.Envs = oidcDoctorEnvs()

	res := r.authCheck().Diagnose(context.Background())

	assert.Equal(t, StateOK, res.State)
	assert.Contains(t, res.Detail, "GitHub Actions OIDC")
	assert.Contains(t, res.Detail, "policy-uuid")
}

func TestAuthCheck_OIDCWithoutIDTokenPermissionIsAnError(t *testing.T) {
	r := newMinimalDoctor(t)
	r.AuthBackends = []store.Store{fakeAuthStore{err: keychain.ErrNotFound}}
	envs := oidcDoctorEnvs()
	delete(envs, authpkg.EnvGitHubOIDCRequestURL)
	delete(envs, authpkg.EnvGitHubOIDCRequestToken)
	r.Envs = envs

	res := r.authCheck().Diagnose(context.Background())

	assert.Equal(t, StateError, res.State)
	assert.Contains(t, res.Detail, "id-token: write")
}

// Another credential works, so builds do too, but not the way the user set up.
func TestAuthCheck_OIDCMisconfiguredBesideAWorkingCredentialWarns(t *testing.T) {
	r := newMinimalDoctor(t)
	r.AuthBackends = []store.Store{fakeAuthStore{creds: authpkg.TokenSet{AuthToken: "t", WorkspaceID: "w"}}}
	envs := oidcDoctorEnvs()
	delete(envs, authpkg.EnvWorkspaceID)
	r.Envs = envs

	res := r.authCheck().Diagnose(context.Background())

	assert.Equal(t, StateWarn, res.State)
	assert.Contains(t, res.Detail, authpkg.EnvWorkspaceID)
}

// Like OIDC, a VM token the check never exchanges is not "no credentials".
func TestAuthCheck_VMTokenBeforeTheFirstExchangeIsNotMissing(t *testing.T) {
	r := newMinimalDoctor(t)
	r.AuthBackends = []store.Store{fakeAuthStore{err: keychain.ErrNotFound}}
	r.Envs = map[string]string{
		authpkg.EnvVMToken:    "vm-token",
		authpkg.EnvVMTokenURL: "https://instance-manager.services.bitrise.io/vm/tokens",
	}

	res := r.authCheck().Diagnose(context.Background())

	assert.Equal(t, StateOK, res.State)
	assert.Contains(t, res.Detail, "VM token (brokered)")
}

// Builds still get a credential from the VM token, just not the way the user set up.
func TestAuthCheck_OIDCMisconfiguredBesideAVMTokenWarns(t *testing.T) {
	r := newMinimalDoctor(t)
	r.AuthBackends = []store.Store{fakeAuthStore{err: keychain.ErrNotFound}}
	envs := oidcDoctorEnvs()
	delete(envs, authpkg.EnvGitHubOIDCRequestURL)
	delete(envs, authpkg.EnvGitHubOIDCRequestToken)
	envs[authpkg.EnvVMToken] = "vm-token"
	envs[authpkg.EnvVMTokenURL] = "https://instance-manager.services.bitrise.io/vm/tokens"
	r.Envs = envs

	res := r.authCheck().Diagnose(context.Background())

	assert.Equal(t, StateWarn, res.State)
	assert.Contains(t, res.Detail, "id-token: write")
	assert.Contains(t, res.Detail, "builds exchange the VM token ("+authpkg.EnvVMToken+") instead")
}

func vmTokenEnvs() map[string]string {
	return map[string]string{
		authpkg.EnvVMToken:    "vm-token",
		authpkg.EnvVMTokenURL: "https://instance-manager.services.bitrise.io/vm/tokens",
	}
}

// Builds exchange the VM token ahead of a PAT left only in the authConfig block.
func TestAuthCheck_VMTokenBeatsABlockOnlyPAT(t *testing.T) {
	keyring.MockInit()
	t.Setenv("HOME", t.TempDir())
	require.NoError(t, multiplatformconfig.Update(
		utils.DefaultOsProxy{}, utils.DefaultEncoderFactory{}, utils.DefaultDecoderFactory{},
		func(cfg *multiplatformconfig.Config) {
			cfg.AuthConfig = multiplatformconfig.NewAnalyticsAuthConfig(
				authpkg.Credential{Token: "block-pat", WorkspaceID: "block-ws"},
				authpkg.Origin{Backend: authpkg.BackendFile, Provenance: authpkg.ProvenanceStatic},
			)
		},
	))
	r := newMinimalDoctor(t)
	r.AuthBackends = nil

	res := r.authCheck().Diagnose(context.Background())
	require.Equal(t, StateOK, res.State)
	require.Contains(t, res.Detail, "block-ws", "without a VM token the block's PAT is the credential")

	r.Envs = vmTokenEnvs()
	res = r.authCheck().Diagnose(context.Background())

	assert.Equal(t, StateOK, res.State)
	assert.Contains(t, res.Detail, "VM token (brokered)")
	assert.NotContains(t, res.Detail, "block-ws")
}

// A login with no workspace is skipped by builds, which exchange the VM token instead.
func TestAuthCheck_VMTokenBeatsAWorkspacelessLogin(t *testing.T) {
	r := newMinimalDoctor(t)
	r.AuthBackends = []store.Store{fakeAuthStore{creds: authpkg.TokenSet{AuthToken: "pat", RefreshToken: "refresh"}}}
	r.Envs = vmTokenEnvs()

	res := r.authCheck().Diagnose(context.Background())

	assert.Equal(t, StateOK, res.State)
	assert.Contains(t, res.Detail, "VM token (brokered)")
}

// Builds send the exchanged token, so that is what the probe must test.
func TestAuthBackendCheck_probesWithTheExchangedVMToken(t *testing.T) {
	r := newMinimalDoctor(t)
	r.AuthBackends = []store.Store{fakeAuthStore{err: keychain.ErrNotFound}}
	r.Envs = vmTokenEnvs()
	var exchanged time.Time
	var exchangeHasDeadline bool
	r.AuthBroker = func(ctx context.Context, _ map[string]string) (authpkg.Credential, error) {
		_, exchangeHasDeadline = ctx.Deadline()
		time.Sleep(time.Millisecond)
		exchanged = time.Now()

		return authpkg.Credential{Token: "brokered-jwt", WorkspaceID: "brokered-ws"}, nil
	}
	var probed authpkg.Credential
	var probeDeadline time.Time
	r.BackendProbe = func(ctx context.Context, cred authpkg.Credential, _ map[string]string) (time.Duration, error) {
		probed = cred
		probeDeadline, _ = ctx.Deadline()

		return time.Millisecond, nil
	}

	res := r.authBackendCheck().Diagnose(context.Background())

	assert.Equal(t, StateOK, res.State)
	assert.Equal(t, "brokered-jwt", probed.Token)
	assert.False(t, probeDeadline.Before(exchanged.Add(backendProbeTimeout)), "the exchange must not spend the probe's budget")
	assert.False(t, exchangeHasDeadline, "the exchange runs on the client's own timeout")
	assert.Contains(t, res.Detail, "workspace=brokered-ws")
	assert.NotContains(t, res.Detail, "brokered-jwt")
}

func TestAuthBackendCheck_failedVMTokenExchangeIsAnError(t *testing.T) {
	r := newMinimalDoctor(t)
	r.AuthBackends = []store.Store{fakeAuthStore{err: keychain.ErrNotFound}}
	r.Envs = vmTokenEnvs()
	r.Envs[authpkg.EnvVMToken] = "s3cret"
	r.AuthBroker = func(context.Context, map[string]string) (authpkg.Credential, error) {
		return authpkg.Credential{}, errors.New("broker a Build Cache token: status 401: revoked")
	}
	r.BackendProbe = func(context.Context, authpkg.Credential, map[string]string) (time.Duration, error) {
		t.Error("nothing to probe with")

		return 0, nil
	}

	res := r.authBackendCheck().Diagnose(context.Background())

	assert.Equal(t, StateError, res.State)
	assert.Contains(t, res.Detail, "vm-token-exchange-failed")
	assert.Contains(t, res.Detail, "status 401: revoked")
	assert.NotContains(t, res.Detail, "s3cret")
}

// Resolve falls through a failed exchange to the workspace error, which hides the cause.
func TestAuthBackendCheck_failedVMTokenExchangeBesideAWorkspacelessLogin(t *testing.T) {
	r := newMinimalDoctor(t)
	r.AuthBackends = []store.Store{fakeAuthStore{creds: authpkg.TokenSet{AuthToken: "pat", RefreshToken: "refresh"}}}
	r.Envs = vmTokenEnvs()
	r.AuthBroker = func(context.Context, map[string]string) (authpkg.Credential, error) {
		return authpkg.Credential{}, errors.New("broker a Build Cache token: status 401: revoked")
	}

	res := r.authBackendCheck().Diagnose(context.Background())

	assert.Equal(t, StateError, res.State)
	assert.Contains(t, res.Detail, "vm-token-exchange-failed: broker a Build Cache token: status 401: revoked")
	assert.NotContains(t, res.Detail, authpkg.ErrWorkspaceNotSelected.Error())
}

// Builds would fall through to the block's token; the check is about the exchange.
func TestAuthBackendCheck_failedVMTokenExchangeDoesNotProbeTheBlockToken(t *testing.T) {
	keyring.MockInit()
	t.Setenv("HOME", t.TempDir())
	require.NoError(t, multiplatformconfig.Update(
		utils.DefaultOsProxy{}, utils.DefaultEncoderFactory{}, utils.DefaultDecoderFactory{},
		func(cfg *multiplatformconfig.Config) {
			cfg.AuthConfig = multiplatformconfig.NewAnalyticsAuthConfig(
				authpkg.Credential{Token: "block-pat", WorkspaceID: "block-ws"},
				authpkg.Origin{Backend: authpkg.BackendFile, Provenance: authpkg.ProvenanceStatic},
			)
		},
	))
	r := newMinimalDoctor(t)
	r.AuthBackends = nil
	r.Envs = vmTokenEnvs()
	r.AuthBroker = func(context.Context, map[string]string) (authpkg.Credential, error) {
		return authpkg.Credential{}, errors.New("broker a Build Cache token: status 401: revoked")
	}
	r.BackendProbe = func(context.Context, authpkg.Credential, map[string]string) (time.Duration, error) {
		t.Error("the block's token is not what the check tests")

		return 0, nil
	}

	res := r.authBackendCheck().Diagnose(context.Background())

	assert.Equal(t, StateError, res.State)
	assert.Contains(t, res.Detail, "vm-token-exchange-failed")
	assert.Contains(t, res.Detail, "status 401: revoked")
}

func TestAuthBackendCheck_slowVMTokenExchangeIsAWarning(t *testing.T) {
	r := newMinimalDoctor(t)
	r.AuthBackends = []store.Store{fakeAuthStore{err: keychain.ErrNotFound}}
	r.Envs = vmTokenEnvs()
	r.AuthBroker = func(context.Context, map[string]string) (authpkg.Credential, error) {
		return authpkg.Credential{}, fmt.Errorf("broker a Build Cache token: %w", context.DeadlineExceeded)
	}

	res := r.authBackendCheck().Diagnose(context.Background())

	assert.Equal(t, StateWarn, res.State)
	assert.Contains(t, res.Detail, "vm-token-exchange-failed")
}

// A stored login wins over the VM token, so it is what the check names.
func TestAuthCheck_StoredLoginBeatsTheVMToken(t *testing.T) {
	r := newMinimalDoctor(t)
	r.AuthBackends = []store.Store{fakeAuthStore{creds: authpkg.TokenSet{AuthToken: "t", WorkspaceID: "w"}}}
	r.Envs = map[string]string{
		authpkg.EnvVMToken:    "vm-token",
		authpkg.EnvVMTokenURL: "https://instance-manager.services.bitrise.io/vm/tokens",
	}

	res := r.authCheck().Diagnose(context.Background())

	assert.Equal(t, StateOK, res.State)
	assert.NotContains(t, res.Detail, "VM token")
}

// The pending exchange must not hide a stored token the CLI cannot send.
func TestAuthCheck_VMTokenDoesNotMaskABrokenStoredToken(t *testing.T) {
	r := newMinimalDoctor(t)
	r.AuthBackends = []store.Store{fakeAuthStore{creds: authpkg.TokenSet{AuthToken: "bad\x01tok", WorkspaceID: "w"}}}
	r.Envs = map[string]string{
		authpkg.EnvVMToken:    "vm-token",
		authpkg.EnvVMTokenURL: "https://instance-manager.services.bitrise.io/vm/tokens",
	}

	res := r.authCheck().Diagnose(context.Background())

	assert.NotEqual(t, StateOK, res.State)
	assert.NotContains(t, res.Detail, "VM token")
}
