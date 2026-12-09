package xcelerate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/bitrise-io/go-utils/v2/log"

	configcommon "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/common"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/trampoline/download"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/utils"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcode_app"
)

// EnvSkipDsymutilShim, set at activate, skips the dsymutil toolchain.
const EnvSkipDsymutilShim = "BITRISE_BUILD_CACHE_SKIP_DSYMUTIL_SHIM"

// installXcodeToolchain installs the toolchain bundle and links it under
// ~/Library/Developer/Toolchains. Best-effort: failures just mean SPM targets
// miss the CAS wiring.
//
// developerDir and pluginPath are resolved by the caller so the toolchain
// install and the IDE xcconfig stay in lockstep on the plugin dylib path.
func installXcodeToolchain(
	ctx context.Context,
	logger log.Logger,
	osProxy utils.OsProxy,
	proxySocketPath, developerDir, pluginPath string,
	skipDsymutilShim bool,
	dsymutilSupportsCAS func(ctx context.Context, dsymutilPath string) bool,
) {
	home, err := osProxy.UserHomeDir()
	if err != nil {
		logger.Warnf("Could not resolve home dir for Xcode toolchain install: %s", err)

		return
	}

	p := paths.FromHome(home)
	if developerDir == "" {
		if skipDsymutilShim {
			removeDsymutilToolchain(logger, p)
		}

		return
	}

	installPath := p.XcodeToolchainBundleDir()
	linkPath := p.XcodeToolchainsLinkPath()
	defaultToolchainPath := filepath.Join(developerDir, "Toolchains", "XcodeDefault.xctoolchain")

	trampolinePath, err := download.EnsureForVersion(ctx, configcommon.GetCLIVersion(logger), p)
	if err != nil {
		// Graceful fallback: pure-symlink layout preserves SPM reach; autostart is off.
		logger.Warnf("Trampoline unavailable, installing pure-symlink toolchain: %s", err)
		trampolinePath = ""
	}

	installDsymutilToolchain(ctx, logger, p, defaultToolchainPath, trampolinePath, skipDsymutilShim, dsymutilSupportsCAS)

	if err := xcode_app.InstallToolchain(ctx, installPath, defaultToolchainPath, proxySocketPath, pluginPath, trampolinePath); err != nil {
		logger.Warnf("Could not install Xcode toolchain bundle: %s", err)

		return
	}

	if err := xcode_app.LinkToolchain(installPath, linkPath); err != nil {
		logger.Warnf("Could not link Xcode toolchain bundle at %s: %s", linkPath, err)

		return
	}

	logger.Infof("Installed Xcode toolchain bundle at %s (linked under %s)", installPath, linkPath)
}

func installDsymutilToolchain(
	ctx context.Context,
	logger log.Logger,
	p paths.Paths,
	defaultToolchainPath, trampolinePath string,
	skip bool,
	supportsCAS func(ctx context.Context, dsymutilPath string) bool,
) {
	installPath := p.XcodeDsymutilToolchainBundleDir()
	linkPath := p.XcodeDsymutilToolchainsLinkPath()
	dsymutilPath := filepath.Join(defaultToolchainPath, "usr", "bin", paths.DsymutilBinaryName)

	reason := ""
	switch {
	case skip:
		reason = EnvSkipDsymutilShim + " is set"
	case trampolinePath == "":
		reason = "trampoline unavailable"
	case !supportsCAS(ctx, dsymutilPath):
		reason = dsymutilPath + " lacks CAS support or its --help probe failed"
	}
	if reason != "" {
		logger.Infof("Skipped the dsymutil CAS toolchain: %s", reason)
		removeDsymutilToolchain(logger, p)

		return
	}

	if err := xcode_app.InstallDsymutilToolchain(ctx, installPath, defaultToolchainPath, trampolinePath); err != nil {
		logger.Warnf("Could not install the dsymutil CAS toolchain: %s", err)
		removeDsymutilToolchain(logger, p)

		return
	}

	if err := xcode_app.LinkToolchain(installPath, linkPath); err != nil {
		logger.Warnf("Could not link the dsymutil CAS toolchain at %s: %s", linkPath, err)

		return
	}

	logger.Infof("Installed the dsymutil CAS toolchain at %s (linked under %s)", installPath, linkPath)
}

func removeDsymutilToolchain(logger log.Logger, p paths.Paths) {
	installPath := p.XcodeDsymutilToolchainBundleDir()
	_, statErr := os.Lstat(installPath)

	if err := xcode_app.UninstallToolchain(installPath, p.XcodeDsymutilToolchainsLinkPath()); err != nil {
		logger.Warnf("Could not remove the dsymutil CAS toolchain: %s", err)

		return
	}
	if statErr == nil {
		logger.Infof("Removed the dsymutil CAS toolchain at %s", installPath)
	}
}

// uninstallXcodeToolchain removes the bundle and discovery symlink.
// Best-effort: deactivate must not block on a stale toolchain.
func uninstallXcodeToolchain(logger log.Logger, osProxy utils.OsProxy) {
	home, err := osProxy.UserHomeDir()
	if err != nil {
		logger.Debugf("Could not resolve home dir for Xcode toolchain uninstall: %s", err)

		return
	}

	p := paths.FromHome(home)
	installPath := p.XcodeToolchainBundleDir()
	linkPath := p.XcodeToolchainsLinkPath()

	removeDsymutilToolchain(logger, p)

	if err := xcode_app.UninstallToolchain(installPath, linkPath); err != nil {
		logger.Warnf("Could not uninstall Xcode toolchain bundle: %s", err)

		return
	}

	logger.Infof("Removed Xcode toolchain bundle at %s", installPath)
}

// resolveDeveloperDir derives the developer dir from originalXcodebuildPath
// when its shape matches <DeveloperDir>/usr/bin/xcodebuild, else falls back to
// `xcode-select -p`.
func resolveDeveloperDir(ctx context.Context, cmdFunc utils.CommandFunc, originalXcodebuildPath string) (string, error) {
	if derived := developerDirFromXcodebuildPath(originalXcodebuildPath); derived != "" {
		return derived, nil
	}

	cmd := cmdFunc(ctx, "xcode-select", "-p")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("xcode-select -p: %w", err)
	}
	developerDir := strings.TrimSpace(string(out))
	if developerDir == "" {
		return "", errors.New("xcode-select -p returned an empty developer dir")
	}

	return developerDir, nil
}

// UsesSelectedXcode reports whether a build through xcodebuildPath with
// developerDirEnv as DEVELOPER_DIR runs the xcode-select Xcode, which the
// toolchain bundles link into.
func UsesSelectedXcode(xcodebuildPath, developerDirEnv string, evalSymlinks func(string) (string, error)) bool {
	selected, err := evalSymlinks(paths.XcodeSelectLinkPath)
	if err != nil {
		return false
	}
	if resolved, err := evalSymlinks(xcodebuildPath); err == nil {
		xcodebuildPath = resolved
	}

	for _, dir := range []string{developerDirEnv, developerDirFromXcodebuildPath(xcodebuildPath)} {
		if dir != "" && !resolvesTo(dir, selected, evalSymlinks) {
			return false
		}
	}

	return true
}

func resolvesTo(developerDir, selected string, evalSymlinks func(string) (string, error)) bool {
	for _, candidate := range []string{developerDir, paths.AppBundleDeveloperDir(developerDir)} {
		if resolved, err := evalSymlinks(candidate); err == nil && resolved == selected {
			return true
		}
	}

	return false
}

func developerDirFromXcodebuildPath(path string) string {
	const suffix = "/usr/bin/xcodebuild"
	if !strings.HasSuffix(path, suffix) {
		return ""
	}

	return strings.TrimSuffix(path, suffix)
}
