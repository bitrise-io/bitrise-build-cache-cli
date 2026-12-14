package dependencies

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"

	"github.com/bitrise-io/go-utils/v2/log"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/clibin"
)

// preferredInstallDir is tried first; clibin.UserLocalBinDir is the fallback when it is not writable.
const preferredInstallDir = "/usr/local/bin"

// Tool describes an external binary that needs to be available on PATH.
type Tool struct {
	Name    string
	Version string
	Install func(ctx context.Context, dir string, logger log.Logger) error
}

// IsInstalled returns true if the tool binary is found on PATH.
func (t Tool) IsInstalled() bool {
	_, err := exec.LookPath(t.Name)

	return err == nil
}

// EnsureAll installs every tool missing from PATH into one writable install dir and returns
// that dir, or "" when every tool was already installed.
func EnsureAll(ctx context.Context, tools []Tool, logger log.Logger) (string, error) {
	return ensureAll(ctx, tools, logger, func() (string, error) {
		return chooseInstallDir(preferredInstallDir, clibin.UserLocalBinDir, logger)
	})
}

func ensureAll(ctx context.Context, tools []Tool, logger log.Logger, chooseDir func() (string, error)) (string, error) {
	var dir string

	for _, t := range tools {
		if t.IsInstalled() {
			logger.Infof("✓ %s already installed", t.Name)

			continue
		}

		if dir == "" {
			chosen, err := chooseDir()
			if err != nil {
				return "", err
			}
			dir = chosen
		}

		logger.Infof("Installing %s v%s into %s...", t.Name, t.Version, dir)
		if err := t.Install(ctx, dir, logger); err != nil {
			return "", fmt.Errorf("install %s: %w", t.Name, err)
		}
		logger.Infof("✓ %s v%s installed", t.Name, t.Version)
	}

	return dir, nil
}

func chooseInstallDir(preferred string, fallback func() (string, error), logger log.Logger) (string, error) {
	preferredErr := probeWritable(preferred)
	if preferredErr == nil {
		return preferred, nil
	}

	fallbackDir, err := fallback()
	if err != nil {
		return "", fmt.Errorf("%s is not writable (%w) and the fallback install dir is unknown: %w", preferred, preferredErr, err)
	}

	fallbackErr := os.MkdirAll(fallbackDir, 0o755)
	if fallbackErr == nil {
		fallbackErr = probeWritable(fallbackDir)
	}
	if fallbackErr != nil {
		return "", fmt.Errorf("no writable install dir: %w", errors.Join(
			fmt.Errorf("%s: %w", preferred, preferredErr),
			fmt.Errorf("%s: %w", fallbackDir, fallbackErr),
		))
	}

	logger.Infof("%s is not writable (%v), installing into %s", preferred, preferredErr, fallbackDir)

	return fallbackDir, nil
}

func probeWritable(dir string) error {
	f, err := os.CreateTemp(dir, ".write-probe-*")
	if err != nil {
		return err //nolint:wrapcheck
	}
	_ = f.Close()

	return os.Remove(f.Name()) //nolint:wrapcheck
}
