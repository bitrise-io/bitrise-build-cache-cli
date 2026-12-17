package xcelerate

import (
	"strconv"

	"github.com/bitrise-io/go-utils/v2/log"
)

// EnvDetailsUpload, when set to a boolean, overrides Config.DetailsUploadEnabled in either direction.
const EnvDetailsUpload = "BITRISE_BUILD_CACHE_XCODE_DETAILS_UPLOAD"

func ResolveDetailsUpload(config Config, envs map[string]string, logger log.Logger) bool {
	if enabled, ok := detailsUploadFromEnv(envs, logger); ok {
		return enabled
	}

	return config.DetailsUploadEnabled
}

func detailsUploadFromEnv(envs map[string]string, logger log.Logger) (bool, bool) {
	raw := envs[EnvDetailsUpload]
	if raw == "" {
		return false, false
	}

	enabled, err := strconv.ParseBool(raw)
	if err != nil {
		logger.Warnf("Ignoring invalid %s=%q: %s", EnvDetailsUpload, raw, err)

		return false, false
	}

	return enabled, true
}
