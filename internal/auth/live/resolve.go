// Package live resolves the credential the CLI should use right now. It is the
// only place precedence and refresh exist; every consumer goes through it.
// See docs/auth.md.
package live

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/bitrise-io/go-utils/v2/log"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth/buildhub"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth/githuboidc"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth/oauth"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth/store"
)

type Prefer int

const (
	// PreferEnv is the default: an injected credential beats a stored one, so CI
	// and scripted runs use what they were handed.
	PreferEnv Prefer = iota
	// PreferStored puts the keychain and config file ahead of the env vars, so a
	// stale token exported by a shell rc file can't shadow a real login on the
	// machine in front of the user. The wizard and the doctor's auth check use it;
	// the doctor's backend probe deliberately does not, because it exists to test
	// the credential a build would actually send.
	PreferStored
)

// OnRefreshFailure is what a caller wants when a store-managed credential cannot
// be refreshed.
type OnRefreshFailure int

const (
	// ServeStale is the default: hand back the stored credential, unless it has expired
	// and a VM token can stand in.
	ServeStale OnRefreshFailure = iota
	// FailFast reports the failure instead. For interactive callers, where a dead
	// refresh token means "ask the user to sign in again" rather than "let the
	// backend reject it".
	FailFast
)

// Resolver answers "which credential should this process use". Nil fields take
// production defaults; Refresh, Backends and AnalyticsBlock are the test seams.
type Resolver struct {
	Logger log.Logger
	Prefer Prefer
	// OnRefreshFailure defaults to ServeStale.
	OnRefreshFailure OnRefreshFailure

	// Refresh renews a store-managed credential. Nil means the real OAuth flow.
	Refresh func(ctx context.Context, ts auth.TokenSet, backing store.Store) (auth.TokenSet, error)
	// Backends overrides the stores consulted, in order. Nil means keychain, file.
	Backends []store.Store
	// AnalyticsBlock reads the analytics config's authConfig block, where pin.go
	// persists the CI JWT for the next offline resolve to pick up. Nil means the
	// real reader.
	AnalyticsBlock func() (auth.Credential, auth.Origin, bool)
	// Broker exchanges a VM token for a Build Cache token. Nil means the real
	// client, built from the environment.
	Broker func(ctx context.Context, envs map[string]string) (auth.Credential, error)
	// OIDC exchanges a GitHub Actions OIDC token under a Bitrise trust policy. Nil
	// means the real client, built from the environment.
	OIDC func(ctx context.Context, envs map[string]string) (auth.Credential, error)
}

// Resolve returns the credential to use, refreshing it first when it lives in a
// store this CLI manages.
func (r *Resolver) Resolve(ctx context.Context, envs map[string]string) (auth.Credential, auth.Origin, error) {
	return r.resolveAndRefresh(ctx, envs, auth.TokenSet.Populated)
}

func (r *Resolver) resolveAndRefresh(ctx context.Context, envs map[string]string, usable func(auth.TokenSet) bool) (auth.Credential, auth.Origin, error) {
	cred, origin, backing, err := r.resolveWith(envs, usable, r.oidcStep(ctx), r.brokerStep(ctx))
	if err != nil || !origin.StoreManaged() {
		return cred, origin, err
	}

	ts, refreshErr := r.refresh(ctx, backing)
	if refreshErr != nil {
		if r.OnRefreshFailure == FailFast {
			return cred, origin, refreshErr
		}
		if brokered, brokeredOrigin, ok := r.brokerOverExpired(ctx, envs, cred); ok {
			return brokered, brokeredOrigin, nil
		}
		r.debugf("serving the stored credential, refresh failed: %s", refreshErr)

		return cred, origin, nil
	}

	return ts.Credential(), ts.Origin(origin.Backend), nil
}

const expiredLoginWarning = "the stored login has expired and could not be refreshed — using the VM token instead; run 'auth login' to sign in again"

// brokerOverExpired gives the VM token a turn when the stored login is past its expiry
// and could not be renewed: that credential is dead, not merely stale.
func (r *Resolver) brokerOverExpired(ctx context.Context, envs map[string]string, stored auth.Credential) (auth.Credential, auth.Origin, bool) {
	if !stored.Expired() || hasAuthEnvVars(envs) || buildhub.TokenEnv(envs) == "" {
		return auth.Credential{}, auth.Origin{}, false
	}

	cred, origin, err := r.brokerStep(ctx)(envs)
	if err != nil || cred.Token == "" {
		return auth.Credential{}, auth.Origin{}, false
	}
	r.warnOnce(expiredLoginWarning)

	return cred, origin, true
}

// ResolveNoRefresh is Resolve without the network or any write. `status` documents
// that it never refreshes, and the doctor must report what is on the machine rather
// than what a refresh would produce.
func (r *Resolver) ResolveNoRefresh(envs map[string]string) (auth.Credential, auth.Origin, error) {
	cred, origin, _, err := r.resolve(envs)

	return cred, origin, err
}

// ResolveTokenOnly is Resolve for the one caller that needs a token before a
// workspace exists: the `auth workspace` listing. The Credential it returns may
// carry an empty WorkspaceID, so nothing that talks to the cache may use it.
func (r *Resolver) ResolveTokenOnly(ctx context.Context, envs map[string]string) (auth.Credential, auth.Origin, error) {
	return r.resolveAndRefresh(ctx, envs, hasToken)
}

// For a long-lived process that resolves per RPC.
func (r *Resolver) Bind(envs map[string]string) *Bound {
	return &Bound{resolver: r, envs: envs}
}

type Bound struct {
	resolver *Resolver
	envs     map[string]string
}

func (b *Bound) Resolve(ctx context.Context) (auth.Credential, auth.Origin, error) {
	return b.resolver.Resolve(ctx, b.envs)
}

// Get is the per-RPC credential accessor. It satisfies kv.AuthSource structurally,
// so live does not have to import the kv client. A resolution failure yields a zero
// credential: the RPC then fails on the server with a clear auth error, which is a
// better diagnostic than a nil-pointer panic inside the transport.
func (b *Bound) Get(ctx context.Context) auth.Credential {
	cred, _, err := b.resolver.Resolve(ctx, b.envs)
	if err != nil {
		b.resolver.debugf("no credential for this RPC: %s", err)
	}

	return cred
}

// resolve is the offline path: no network, no writes. It passes no exchange step,
// so neither a GitHub Actions OIDC token nor a VM token is exchanged here —
// `status` and the doctor must report what is already on the machine.
func (r *Resolver) resolve(envs map[string]string) (auth.Credential, auth.Origin, store.Store, error) {
	return r.resolveWith(envs, auth.TokenSet.Populated, nil, nil)
}

type exchangeStep func(map[string]string) (auth.Credential, auth.Origin, error)

// resolveWith applies the precedence order and returns the backing store when the
// credential came from one, so the caller can refresh in place. usable decides
// which stored records count.
func (r *Resolver) resolveWith(
	envs map[string]string,
	usable func(auth.TokenSet) bool,
	oidc, broker exchangeStep,
) (auth.Credential, auth.Origin, store.Store, error) {
	if r.Prefer == PreferStored {
		if cred, origin, backing, ok := r.fromStores(usable); ok {
			return validateStored(cred, origin, backing)
		}
	}

	if hasAuthEnvVars(envs) {
		cred, origin, err := fromEnv(envs)

		return cred, origin, nil, err
	}

	// Ahead of the stores, because the user configured a trust policy for this job.
	// Kept for the end: if nothing else resolves, why the exchange the user asked
	// for failed is the actionable error, not that no token is set.
	var exchangeErr error
	if oidc != nil {
		cred, origin, err := oidc(envs)
		if err == nil && cred.Token != "" {
			return cred, origin, nil, nil
		}
		exchangeErr = err
	}

	if r.Prefer != PreferStored {
		if cred, origin, backing, ok := r.fromStores(usable); ok {
			r.warnFellBack(exchangeErr)

			return validateStored(cred, origin, backing)
		}
	}

	// After the stores: the VM token is a convenience the machine offers regardless,
	// so a login or `auth set` token on it is the user's choice and wins.
	var brokerErr error
	if broker != nil {
		cred, origin, err := broker(envs)
		if err == nil && cred.Token != "" {
			r.warnFellBack(exchangeErr)

			return cred, origin, nil, nil
		}
		brokerErr = err
	}

	if cred, origin, ok := r.analyticsFile(); ok {
		if _, err := auth.SanitizeToken(cred.Token); err != nil {
			return auth.Credential{}, auth.Origin{}, nil, err //nolint:wrapcheck // sentinel; callers errors.Is on it
		}
		r.warnFellBack(exchangeErr)

		return cred, origin, nil, nil
	}

	// A login that stopped before the workspace step is not "no credentials" —
	// saying so would send the user off to create a token they already have.
	if r.hasTokenWithoutWorkspace() {
		return auth.Credential{}, auth.Origin{}, nil, auth.ErrWorkspaceNotSelected
	}

	if exchangeErr != nil {
		return auth.Credential{}, auth.Origin{}, nil, exchangeErr
	}

	// Nothing stored: report the env vars as missing, which is the actionable error.
	cred, origin, err := fromEnv(envs)
	if err != nil && brokerErr != nil {
		err = fmt.Errorf("%w (the VM token exchange failed: %w)", err, brokerErr)
	}

	return cred, origin, nil, err
}

// validateStored surfaces a persisted token that would be rejected by gRPC as
// non-printable, so the caller sees the fix instead of an opaque "auth broken".
func validateStored(cred auth.Credential, origin auth.Origin, backing store.Store) (auth.Credential, auth.Origin, store.Store, error) {
	if _, err := auth.SanitizeToken(cred.Token); err != nil {
		return auth.Credential{}, auth.Origin{}, nil, err //nolint:wrapcheck // sentinel; callers errors.Is on it
	}

	return cred, origin, backing, nil
}

func (r *Resolver) oidcStep(ctx context.Context) exchangeStep {
	return func(envs map[string]string) (auth.Credential, auth.Origin, error) {
		cred, err := r.oidcExchanged(ctx, envs)

		return cred, auth.Origin{Backend: auth.BackendEnv, Provenance: auth.ProvenanceOIDC}, err
	}
}

// brokerStep logs a failure at debug level only: a VM token nobody asked for is no
// reason to warn while another credential resolves.
func (r *Resolver) brokerStep(ctx context.Context) exchangeStep {
	return func(envs map[string]string) (auth.Credential, auth.Origin, error) {
		cred, err := r.brokerCredential(ctx, envs)
		if err != nil {
			r.debugf("could not broker a VM token: %s", err)

			return auth.Credential{}, auth.Origin{}, err
		}

		return cred, auth.Origin{Backend: auth.BackendJWT, Provenance: auth.ProvenanceBrokered}, nil
	}
}

func (r *Resolver) oidcExchanged(ctx context.Context, envs map[string]string) (auth.Credential, error) {
	if !auth.OIDCPolicyConfigured(envs) {
		return auth.Credential{}, nil
	}

	return r.oidcCredential(ctx, envs)
}

func (r *Resolver) oidcCredential(ctx context.Context, envs map[string]string) (auth.Credential, error) {
	workspaceID := strings.TrimSpace(envs[auth.EnvWorkspaceID])
	// Checked before exchanging: every exchange mints a token server-side, and one
	// without a workspace could not be used.
	if workspaceID == "" {
		return auth.Credential{}, auth.ErrOIDCWorkspaceIDMissing
	}

	if r.OIDC != nil {
		return r.OIDC(ctx, envs)
	}

	client, ok := githuboidc.Shared(envs)
	if !ok {
		return auth.Credential{}, auth.ErrNoGitHubOIDCToken
	}

	token, expiresAt, err := client.Token(ctx)
	if err != nil {
		return auth.Credential{}, err //nolint:wrapcheck // githuboidc wraps its own failures
	}

	return auth.Credential{Token: token, WorkspaceID: workspaceID, Expiry: expiresAt}, nil
}

func (r *Resolver) brokerCredential(ctx context.Context, envs map[string]string) (auth.Credential, error) {
	if r.Broker != nil {
		return r.Broker(ctx, envs)
	}

	client, ok := buildhub.Shared(envs)
	if !ok {
		return auth.Credential{}, nil
	}

	token, expiresAt, err := client.Token(ctx)
	if err != nil {
		return auth.Credential{}, err //nolint:wrapcheck // buildhub wraps its own failures
	}

	// The brokered token embeds the workspace, same as the CI JWT.
	workspaceID, err := auth.ParseJWTWorkspaceID(token)
	if err != nil {
		return auth.Credential{}, err //nolint:wrapcheck // already contextual
	}

	return auth.Credential{Token: token, WorkspaceID: workspaceID, Expiry: expiresAt}, nil
}

var errNothingBrokered = errors.New("the VM token exchange returned no token")

// Brokered performs the VM token exchange alone, for a caller reporting on the exchange
// itself rather than on what Resolve falls through to when it fails.
func (r *Resolver) Brokered(ctx context.Context, envs map[string]string) (auth.Credential, auth.Origin, error) {
	cred, origin, err := r.brokerStep(ctx)(envs)
	if err == nil && cred.Token == "" {
		err = errNothingBrokered
	}
	if err != nil {
		return auth.Credential{}, auth.Origin{}, err
	}

	return cred, origin, nil
}

// BrokeringEnv names where the VM token Resolve would exchange comes from, or "": only when
// no env credential, no runnable OIDC exchange and no stored credential precedes it.
// Offline callers use it to name the credential builds will send, which
// ResolveNoRefresh never brokers.
func (r *Resolver) BrokeringEnv(envs map[string]string) string {
	env := buildhub.TokenEnv(envs)
	if env == "" || hasAuthEnvVars(envs) || oidcCanExchange(envs) {
		return ""
	}
	if _, _, _, ok := r.fromStores(auth.TokenSet.Populated); ok {
		return ""
	}

	return env
}

// oidcCanExchange mirrors what oidcCredential needs before it tries the exchange;
// without it Resolve falls through to the stores and then the VM token.
func oidcCanExchange(envs map[string]string) bool {
	return auth.OnGitHubActionsOIDC(envs) && strings.TrimSpace(envs[auth.EnvWorkspaceID]) != ""
}

func (r *Resolver) hasTokenWithoutWorkspace() bool {
	for _, s := range r.backends() {
		if ts, err := s.Load(); err == nil && ts.AuthToken != "" && ts.WorkspaceID == "" {
			return true
		}
	}

	return false
}

func hasToken(ts auth.TokenSet) bool { return ts.AuthToken != "" }

// fromStores prefers an OAuth-managed record wherever it lives: a manual token in
// an earlier backend would otherwise hide a login in a later one, so the login
// would never be refreshed. Falls back to the first usable record.
func (r *Resolver) fromStores(usable func(auth.TokenSet) bool) (auth.Credential, auth.Origin, store.Store, bool) {
	var (
		firstTS    auth.TokenSet
		firstStore store.Store
	)

	for _, s := range r.backends() {
		ts, err := s.Load()
		if err != nil || !usable(ts) {
			continue
		}
		if ts.IsOAuthManaged() {
			return ts.Credential(), ts.Origin(s.Backend()), s, true
		}
		if firstStore == nil {
			firstTS, firstStore = ts, s
		}
	}

	if firstStore == nil {
		return auth.Credential{}, auth.Origin{}, nil, false
	}

	return firstTS.Credential(), firstTS.Origin(firstStore.Backend()), firstStore, true
}

// analyticsFile is the cross-process read for a CI JWT that pin.go wrote into
// the analytics config, so an offline ResolveNoRefresh in a later step still
// sees the brokered credential. The block keeps no expiry and outlives the token,
// so a JWT past its exp claim counts as absent.
func (r *Resolver) analyticsFile() (auth.Credential, auth.Origin, bool) {
	read := readAnalyticsCredential
	if r.AnalyticsBlock != nil {
		read = r.AnalyticsBlock
	}

	cred, origin, ok := read()
	if !ok {
		return cred, origin, false
	}
	if exp, hasExp := auth.JWTExpiry(cred.Token); hasExp {
		if !time.Now().Before(exp) {
			r.debugf("ignoring the expired token in the analytics config")

			return auth.Credential{}, auth.Origin{}, false
		}
		cred.Expiry = exp
	}

	return cred, origin, true
}

func (r *Resolver) backends() []store.Store {
	if r.Backends != nil {
		return r.Backends
	}

	return []store.Store{store.NewKeychain(), store.NewFile()}
}

func (r *Resolver) refresh(ctx context.Context, backing store.Store) (auth.TokenSet, error) {
	ts, err := backing.Load()
	if err != nil {
		return auth.TokenSet{}, err //nolint:wrapcheck // store errors are already contextual
	}

	// A manual `auth set` token has no refresh token. Attempting the flow would
	// only produce ErrNotLoggedIn, which under FailFast would look like a dead
	// login rather than a perfectly good static credential.
	if !ts.IsOAuthManaged() {
		return ts, nil
	}

	if r.Refresh != nil {
		return r.Refresh(ctx, ts, backing)
	}

	cfg := oauth.NewConfigFromEnv(nil)
	cfg.Logger = r.Logger

	return cfg.EnsureFreshFrom(ctx, ts, backing) //nolint:wrapcheck // oauth wraps its own failures
}

func (r *Resolver) debugf(format string, args ...any) {
	if r.Logger != nil {
		r.Logger.Debugf(format, args...)
	}
}

// Per process and per message: per-RPC resolves would otherwise repeat the same
// warning for every request.
var warned sync.Map //nolint:gochecknoglobals

// warnFellBack reports a failed OIDC exchange that another credential stood in for.
// Unlike a failed VM token exchange it isn't debug-level: the user asked for OIDC.
func (r *Resolver) warnFellBack(exchangeErr error) {
	if exchangeErr != nil {
		r.warnOnce(exchangeErr.Error() + " — using another credential instead")
	}
}

func (r *Resolver) warnOnce(msg string) {
	if r.Logger == nil {
		return
	}
	if _, seen := warned.LoadOrStore(msg, struct{}{}); !seen {
		r.Logger.Warnf("%s", msg)
	}
}

func hasAuthEnvVars(envs map[string]string) bool {
	if envs[auth.EnvJWT] != "" {
		return true
	}

	return envs[auth.EnvAuthToken] != "" && envs[auth.EnvWorkspaceID] != ""
}

func fromEnv(envs map[string]string) (auth.Credential, auth.Origin, error) {
	token, err := auth.SanitizeToken(envs[auth.EnvAuthToken])
	if err != nil {
		return auth.Credential{}, auth.Origin{}, err //nolint:wrapcheck // sentinel; callers errors.Is on it
	}
	workspaceID := strings.TrimSpace(envs[auth.EnvWorkspaceID])

	if token != "" && workspaceID != "" {
		return auth.Credential{Token: token, WorkspaceID: workspaceID},
			auth.Origin{Backend: auth.BackendEnv, Provenance: auth.ProvenanceInjected},
			nil
	}

	// The JWT is always present on Bitrise CI and embeds the workspace.
	jwt, err := auth.SanitizeToken(envs[auth.EnvJWT])
	if err != nil {
		return auth.Credential{}, auth.Origin{}, err //nolint:wrapcheck // sentinel; callers errors.Is on it
	}
	if jwt != "" {
		workspaceID, err := auth.ParseJWTWorkspaceID(jwt)
		if err != nil {
			return auth.Credential{}, auth.Origin{}, err //nolint:wrapcheck // already contextual
		}

		return auth.Credential{Token: jwt, WorkspaceID: workspaceID},
			auth.Origin{Backend: auth.BackendJWT, Provenance: auth.ProvenanceInjected},
			nil
	}

	if token == "" {
		return auth.Credential{}, auth.Origin{}, auth.ErrTokenNotProvided
	}

	return auth.Credential{}, auth.Origin{}, auth.ErrWorkspaceIDNotProvided
}

// ResolveAllowingNone is Resolve where, when allowNone is set, "nothing is
// configured" is an answer rather than a failure: ok is false and err is nil.
// Everything else stays an error: a credential that is present but malformed,
// and, when allowNone is false, a missing one.
func (r *Resolver) ResolveAllowingNone(
	ctx context.Context,
	envs map[string]string,
	allowNone bool,
) (auth.Credential, auth.Origin, bool, error) {
	cred, origin, err := r.Resolve(ctx, envs)
	switch {
	case err == nil:
		return cred, origin, true, nil
	case allowNone && auth.IsNotConfigured(err):
		return auth.Credential{}, auth.Origin{}, false, nil
	default:
		return auth.Credential{}, auth.Origin{}, false, err
	}
}

// A nil logger is silent.
func Default(logger log.Logger) *Resolver {
	return &Resolver{Logger: logger}
}
