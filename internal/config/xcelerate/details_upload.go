package xcelerate

import (
	"errors"
	"io"
	"io/fs"
	"strconv"

	"github.com/bitrise-io/go-utils/v2/log"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/utils"
)

// EnvDetailsUpload, when set to a boolean, overrides Config.DetailsUploadEnabled in either direction.
const EnvDetailsUpload = "BITRISE_BUILD_CACHE_XCODE_DETAILS_UPLOAD"

func ResolveDetailsUpload(config Config, envs map[string]string, logger log.Logger) bool {
	if enabled, ok := detailsUploadFromEnv(envs, logger); ok {
		return enabled
	}

	return config.DetailsUploadEnabled
}

// ResolveDetailsUploadFromFile reads only the switch from the config file, skipping ReadConfig's credential resolution.
func ResolveDetailsUploadFromFile(osProxy utils.OsProxy, decoderFactory utils.DecoderFactory, envs map[string]string, logger log.Logger) bool {
	if enabled, ok := detailsUploadFromEnv(envs, logger); ok {
		return enabled
	}

	configFilePath := PathFor(osProxy, xcelerateConfigFileName)

	f, err := osProxy.OpenFile(configFilePath, 0, 0)
	if err != nil {
		logDetailsUploadConfigErr(logger, err)

		return false
	}
	defer f.Close()

	var config struct {
		DetailsUploadEnabled bool `json:"detailsUploadEnabled"`
	}
	if err := decoderFactory.Decoder(f).Decode(&config); err != nil {
		logDetailsUploadConfigErr(logger, err)

		return false
	}

	return config.DetailsUploadEnabled
}

// logDetailsUploadConfigErr keeps a missing file, or one activate is rewriting, at Debug.
func logDetailsUploadConfigErr(logger log.Logger, err error) {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, io.EOF) {
		logger.Debugf("Invocation details upload off, config unreadable: %v", err)

		return
	}

	logger.Warnf("Invocation details upload off, config unreadable: %v", err)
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
