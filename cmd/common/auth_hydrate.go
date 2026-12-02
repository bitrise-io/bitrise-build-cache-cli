package common

import (
	"context"
	"os"

	"github.com/bitrise-io/go-utils/v2/log"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth/live"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/utils"
)

// Skip where Resolve would not reach a stored login, or would get past it to an
// exchange: minting a credential here would cost one on every command, including
// ones that never authenticate. An expired login that cannot be refreshed still
// falls through to the VM token.
func hydrateStoredAuth(ctx context.Context) {
	envs := utils.AllEnvs()
	if envs[auth.EnvJWT] != "" || auth.OnGitHubActionsOIDC(envs) {
		return
	}
	// Stderr: this runs ahead of commands whose stdout is read by a machine, like auth token.
	logger := log.NewLogger(log.WithDebugLog(IsDebugLogMode), log.WithOutput(os.Stderr))
	hydrateWith(ctx, envs, live.Default(logger), logger)
}

func hydrateWith(ctx context.Context, envs map[string]string, resolver *live.Resolver, logger log.Logger) {
	if resolver.BrokeringEnv(envs) != "" {
		return
	}
	// Resolve refreshes a store-managed credential as a side effect; a non-stored
	// one is a no-op, which is exactly the skip this used to hand-roll.
	if _, _, err := resolver.Resolve(ctx, envs); err != nil {
		logger.Debugf("OAuth login not applied: %s", err)
	}
}
