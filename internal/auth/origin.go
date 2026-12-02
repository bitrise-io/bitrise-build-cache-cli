package auth

// Backend is where a credential physically lives.
type Backend int

const (
	BackendNone Backend = iota
	BackendEnv
	BackendJWT
	BackendKeychain
	BackendFile
)

// Provenance is how the credential got there. It is independent of Backend: the
// config file holds both `auth login` credentials and the legacy analytics
// authConfig, and only provenance tells them apart.
type Provenance int

const (
	ProvenanceNone Provenance = iota
	// ProvenanceInjected is an env var or the CI JWT — supplied by the environment,
	// carrying no refresh token.
	ProvenanceInjected
	ProvenanceOAuthLogin
	ProvenanceManual
	// ProvenanceStatic is a token+workspace snapshot with no refresh machinery —
	// the analytics authConfig block, and the pre-v3 xcelerate config it shares a
	// shape with. Never refreshable, whatever backend it sits in.
	ProvenanceStatic
	// ProvenanceBrokered is a JWT this CLI exchanged a VM token for at the Bitrise
	// instance-manager rather than one the environment handed it. Same backend as
	// the CI JWT, different origin, so diagnostics can tell them apart.
	ProvenanceBrokered
	// ProvenanceOIDC is a short-lived Workspace API token exchanged for a GitHub
	// Actions OIDC token. Not a JWT, so it is sent workspace-prefixed like any WAT.
	ProvenanceOIDC
)

type Origin struct {
	Backend    Backend
	Provenance Provenance
}

// StoreManaged reports whether the credential lives in a backend this CLI writes,
// which is what makes it refreshable. Test this, never a specific backend: both the
// keychain and the config file can hold an OAuth login. A static credential is
// excluded — there is nothing to refresh it with.
func (o Origin) StoreManaged() bool {
	if o.Provenance == ProvenanceStatic || o.Provenance == ProvenanceOIDC {
		return false
	}

	return o.Backend == BackendKeychain || o.Backend == BackendFile
}

// ShortLived reports a credential that expires on its own and has nothing to renew
// it with, so it must never be written to a credential store.
func (o Origin) ShortLived() bool {
	return o.Backend == BackendJWT || o.Provenance == ProvenanceOIDC
}

func (o Origin) Resolved() bool {
	return o.Backend != BackendNone
}

const labelNone = "none"

func (o Origin) Label() string {
	switch o.Backend {
	case BackendEnv:
		if o.Provenance == ProvenanceOIDC {
			return "GitHub Actions OIDC (" + EnvOIDCPolicyID + ")"
		}

		return "environment variables"
	case BackendJWT:
		if o.Provenance == ProvenanceBrokered {
			return "VM token (brokered)"
		}

		return "CI JWT (" + EnvJWT + ")"
	case BackendKeychain:
		if o.Provenance == ProvenanceOAuthLogin {
			return "OAuth login (keychain)"
		}

		return "OS keychain"
	case BackendFile:
		switch o.Provenance {
		case ProvenanceOAuthLogin:
			return "OAuth login (config file)"
		case ProvenanceStatic:
			return "multiplatform config"
		case ProvenanceNone, ProvenanceInjected, ProvenanceManual, ProvenanceBrokered, ProvenanceOIDC:
		}

		return "config file (CI-safe)"
	case BackendNone:
		return labelNone
	}

	return labelNone
}

func (o Origin) ShortLabel() string {
	switch o.Backend {
	case BackendEnv:
		if o.Provenance == ProvenanceOIDC {
			return "oidc"
		}

		return "env"
	case BackendJWT:
		if o.Provenance == ProvenanceBrokered {
			return "brokered"
		}

		return "jwt"
	case BackendKeychain:
		return "keychain"
	case BackendFile:
		if o.Provenance == ProvenanceStatic {
			return "multiplatform-config"
		}

		return "config-file"
	case BackendNone:
		return labelNone
	}

	return "unknown"
}

// GradleToken renders the token the way the Gradle remote cache expects it. A JWT
// already embeds the workspace and is sent as-is; a PAT is prefixed. Needs both
// values, which is why it is a free function rather than a method.
func GradleToken(c Credential, o Origin) string {
	if o.Backend == BackendJWT || c.WorkspaceID == "" {
		return c.Token
	}

	return c.WorkspaceID + ":" + c.Token
}

func (b Backend) String() string {
	switch b {
	case BackendEnv:
		return "env"
	case BackendJWT:
		return "jwt"
	case BackendKeychain:
		return "keychain"
	case BackendFile:
		return "file"
	case BackendNone:
		return labelNone
	}

	return "unknown"
}
