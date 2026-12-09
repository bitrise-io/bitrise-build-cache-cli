package xcode_app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
)

const (
	DsymutilToolchainID          = paths.XcodeDsymutilToolchainBundleID
	DsymutilToolchainDisplayName = "Bitrise Build Cache dSYM helper (xcodebuild only, do not select)"
	DsymutilCASPluginPathFlag    = "-cas-plugin-path"

	dsymutilHelpProbeTimeout = 5 * time.Second
)

// InstallDsymutilToolchain writes a toolchain whose only usr/bin entry is the trampoline as dsymutil;
// selected ahead of the default it leaves compilers on the default toolchain. Idempotent.
func InstallDsymutilToolchain(ctx context.Context, installPath, defaultToolchainPath, trampolinePath string) error {
	if installPath == "" {
		return errors.New("install path is empty")
	}
	if defaultToolchainPath == "" {
		return errors.New("default toolchain path is empty")
	}
	if trampolinePath == "" || !isExecutable(trampolinePath) {
		return fmt.Errorf("trampoline %q is not executable", trampolinePath)
	}
	if fi, err := os.Stat(filepath.Join(defaultToolchainPath, "usr", "lib")); err != nil || !fi.IsDir() {
		return fmt.Errorf("default toolchain %s has no usr/lib", defaultToolchainPath)
	}

	if err := os.RemoveAll(installPath); err != nil {
		return fmt.Errorf("clean existing toolchain bundle %s: %w", installPath, err)
	}
	binDir := filepath.Join(installPath, "usr", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", binDir, err)
	}

	plistPath := filepath.Join(installPath, ToolchainInfoPlistFile)
	body := marshalToolchainPlist(DsymutilToolchainID, DsymutilToolchainDisplayName, nil)
	if err := os.WriteFile(plistPath, []byte(body), 0o644); err != nil { //nolint:gosec // plist must be readable by Xcode
		return fmt.Errorf("write %s: %w", plistPath, err)
	}

	if err := installTrampolineCopy(ctx, trampolinePath, filepath.Join(binDir, paths.DsymutilBinaryName)); err != nil {
		return err
	}

	anchorToolchainPath := paths.XcodeSelectLinkDefaultToolchainPath()
	if err := symlinkTopLevelUsrDirs(installPath, defaultToolchainPath, anchorToolchainPath); err != nil {
		return err
	}

	return symlinkDeveloperDir(installPath, defaultToolchainPath, anchorToolchainPath)
}

// DsymutilToolchainInstalled reports whether the dsymutil toolchain is linked
// for discovery and serves dsymutil through the trampoline.
func DsymutilToolchainInstalled(installPath, toolchainsLinkPath string) bool {
	if installPath == "" || toolchainsLinkPath == "" {
		return false
	}

	if target, err := os.Readlink(toolchainsLinkPath); err != nil || target != installPath {
		return false
	}

	fi, err := os.Lstat(filepath.Join(installPath, "usr", "bin", paths.DsymutilBinaryName))

	return err == nil && fi.Mode().IsRegular()
}

// DsymutilSupportsCAS reports whether dsymutilPath's --help lists -cas-plugin-path.
func DsymutilSupportsCAS(ctx context.Context, dsymutilPath string) bool {
	ctx, cancel := context.WithTimeout(ctx, dsymutilHelpProbeTimeout)
	defer cancel()

	out, err := exec.CommandContext(ctx, dsymutilPath, "--help").Output() //nolint:gosec // toolchain dsymutil
	if err != nil {
		return false
	}

	return strings.Contains(string(out), DsymutilCASPluginPathFlag+" ")
}
