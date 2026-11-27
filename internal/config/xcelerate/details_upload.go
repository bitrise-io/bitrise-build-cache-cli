package xcelerate

import (
	"strconv"

	"github.com/bitrise-io/go-utils/v2/log"
)

// EnvDetailsUpload, when set to a boolean, overrides Config.DetailsUploadEnabled in either direction.
const EnvDetailsUpload = "BITRISE_BUILD_CACHE_XCODE_DETAILS_UPLOAD"

func ResolveDetailsUpload(config Config, envs map[string]string, logger log.Logger) bool {
	raw := envs[EnvDetailsUpload]
	if raw == "" {
		return config.DetailsUploadEnabled
	}

	enabled, err := strconv.ParseBool(raw)
	if err != nil {
		logger.Warnf("Ignoring invalid %s=%q: %s", EnvDetailsUpload, raw, err)

		return config.DetailsUploadEnabled
	}

	return enabled
}
