package live

import (
	"context"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth/buildhub"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth/store"
)

// Writes an env- or JWT-sourced credential to disk so the processes activation
// starts — the xcelerate proxy, the ccache storage helper, the Gradle init script —
// can find it in a shell that never saw those env vars. A write failure is logged,
// not returned: the credential resolved fine and the activation should proceed.
func (r *Resolver) ResolvePinned(ctx context.Context, envs map[string]string, isCI bool) (auth.Credential, auth.Origin, error) {
	cred, origin, err := r.Resolve(ctx, envs)
	if err != nil || origin.StoreManaged() {
		return cred, origin, err
	}

	// A JWT or an OIDC-exchanged token is short-lived, so it goes only to the authConfig
	// block the analytics readers expect: the credentials block would serve it, expired,
	// to a later job. A brokered token is pinned off CI too, for the readers that never
	// broker; the block outlives it, so the read-back skips it once expired.
	if origin.ShortLived() {
		if legacyErr := writeAnalyticsCredential(cred, origin); legacyErr != nil {
			r.debugf("could not mirror the credential to the analytics config: %s", legacyErr)
		}

		return cred, origin, nil
	}

	if StandsInForVMToken(origin, envs) {
		return cred, origin, nil
	}

	// Merged per backend: if the keychain is unreadable and the write falls back to
	// the config file, the record must be merged against the file's own contents,
	// not against the empty one the failed keychain read produced.
	merge := func(s store.Store) auth.TokenSet {
		existing, loadErr := s.Load()
		if loadErr != nil {
			existing = auth.TokenSet{}
		}
		existing.AuthToken, existing.WorkspaceID = cred.Token, cred.WorkspaceID

		return existing
	}

	result, saveErr := store.SaveWithFallback(r.pinTarget(isCI), merge, true)
	if saveErr != nil {
		r.debugf("could not persist the resolved credential: %s", saveErr)

		return cred, origin, nil
	}
	result.WarnFallback(r.Logger)

	return cred, origin, nil
}

// StandsInForVMToken reports the legacy block's token resolved beside a VM token. It must
// not be stored or exported: there it would outrank the VM token it only stood in for.
func StandsInForVMToken(origin auth.Origin, envs map[string]string) bool {
	return origin.Provenance == auth.ProvenanceStatic && buildhub.TokenEnv(envs) != ""
}

func (r *Resolver) pinTarget(isCI bool) store.Store {
	if len(r.Backends) > 0 {
		return r.Backends[0]
	}

	return store.SelectAuto(isCI)
}
