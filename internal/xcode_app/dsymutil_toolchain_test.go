//go:build unit

package xcode_app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
)

func TestInstallDsymutilToolchain_OnlyDsymutilInUsrBin(t *testing.T) {
	skipIfNonUnix(t)

	tmp := t.TempDir()
	defaultTC := filepath.Join(tmp, "XcodeDefault.xctoolchain")
	seedFakeDefaultToolchainWithExtras(t, defaultTC, []string{"swiftc", "clang", "dsymutil", "ld"})
	installPath := filepath.Join(tmp, "install", DsymutilToolchainID)
	trampoline := filepath.Join(tmp, "trampoline")
	require.NoError(t, os.WriteFile(trampoline, []byte("TRAMPOLINE"), 0o755)) //nolint:gosec // test fixture

	require.NoError(t, InstallDsymutilToolchain(context.Background(), installPath, defaultTC, trampoline))

	entries, err := os.ReadDir(filepath.Join(installPath, "usr", "bin"))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "dsymutil", entries[0].Name())
	body, err := os.ReadFile(filepath.Join(installPath, "usr", "bin", "dsymutil")) //nolint:gosec // test-controlled path
	require.NoError(t, err)
	assert.Equal(t, []byte("TRAMPOLINE"), body)

	anchor := paths.XcodeSelectLinkDefaultToolchainPath()
	for _, rel := range []string{"usr/lib", "Developer"} {
		target, err := os.Readlink(filepath.Join(installPath, rel))
		require.NoError(t, err, rel)
		assert.Equal(t, filepath.Join(anchor, rel), target)
	}

	plistBody, err := os.ReadFile(filepath.Join(installPath, ToolchainInfoPlistFile)) //nolint:gosec // test-controlled path
	require.NoError(t, err)
	plist := string(plistBody)
	assert.Contains(t, plist, "<string>io.bitrise.dsymutil.xctoolchain</string>")
	assert.NotContains(t, plist, "OverrideBuildSettings")
}

func TestInstallDsymutilToolchain_Reinstall(t *testing.T) {
	skipIfNonUnix(t)

	tmp := t.TempDir()
	defaultTC := filepath.Join(tmp, "XcodeDefault.xctoolchain")
	seedFakeDefaultToolchain(t, defaultTC)
	installPath := filepath.Join(tmp, "install", DsymutilToolchainID)
	shim := filepath.Join(installPath, "usr", "bin", "dsymutil")
	trampoline := filepath.Join(tmp, "trampoline")
	require.NoError(t, os.WriteFile(trampoline, []byte("TRAMPOLINE"), 0o755)) //nolint:gosec // test fixture

	require.NoError(t, InstallDsymutilToolchain(context.Background(), installPath, defaultTC, trampoline))

	require.NoError(t, os.WriteFile(trampoline, []byte("TRAMPOLINE v2"), 0o755)) //nolint:gosec // test fixture
	require.NoError(t, InstallDsymutilToolchain(context.Background(), installPath, defaultTC, trampoline))
	body, err := os.ReadFile(shim) //nolint:gosec // test-controlled path
	require.NoError(t, err)
	assert.Equal(t, []byte("TRAMPOLINE v2"), body)
}

func TestInstallDsymutilToolchain_RequiresExecutableTrampoline(t *testing.T) {
	skipIfNonUnix(t)

	tmp := t.TempDir()
	defaultTC := filepath.Join(tmp, "XcodeDefault.xctoolchain")
	seedFakeDefaultToolchain(t, defaultTC)
	installPath := filepath.Join(tmp, "install", DsymutilToolchainID)
	notExecutable := filepath.Join(tmp, "trampoline")
	require.NoError(t, os.WriteFile(notExecutable, []byte("TRAMPOLINE"), 0o600))

	require.Error(t, InstallDsymutilToolchain(context.Background(), installPath, defaultTC, ""))
	require.Error(t, InstallDsymutilToolchain(context.Background(), installPath, defaultTC, notExecutable))
	assert.NoDirExists(t, installPath)
}

func TestInstallDsymutilToolchain_RequiresDefaultToolchainLib(t *testing.T) {
	skipIfNonUnix(t)

	tmp := t.TempDir()
	defaultTC := filepath.Join(tmp, "CommandLineTools")
	require.NoError(t, os.MkdirAll(filepath.Join(defaultTC, "usr", "bin"), 0o755))
	installPath := filepath.Join(tmp, "install", DsymutilToolchainID)
	trampoline := filepath.Join(tmp, "trampoline")
	require.NoError(t, os.WriteFile(trampoline, []byte("TRAMPOLINE"), 0o755)) //nolint:gosec // test fixture

	require.Error(t, InstallDsymutilToolchain(context.Background(), installPath, defaultTC, trampoline))
	assert.NoDirExists(t, installPath)
}

func TestDsymutilToolchainInstalled(t *testing.T) {
	skipIfNonUnix(t)

	tmp := t.TempDir()
	defaultTC := filepath.Join(tmp, "XcodeDefault.xctoolchain")
	seedFakeDefaultToolchain(t, defaultTC)
	installPath := filepath.Join(tmp, "install", DsymutilToolchainID)
	linkPath := filepath.Join(tmp, "Toolchains", DsymutilToolchainID)
	trampoline := filepath.Join(tmp, "trampoline")
	require.NoError(t, os.WriteFile(trampoline, []byte("TRAMPOLINE"), 0o755)) //nolint:gosec // test fixture

	assert.False(t, DsymutilToolchainInstalled(installPath, linkPath), "nothing installed")

	require.NoError(t, InstallDsymutilToolchain(context.Background(), installPath, defaultTC, trampoline))
	assert.False(t, DsymutilToolchainInstalled(installPath, linkPath), "not linked")

	require.NoError(t, LinkToolchain(installPath, linkPath))
	assert.True(t, DsymutilToolchainInstalled(installPath, linkPath))

	shim := filepath.Join(installPath, "usr", "bin", "dsymutil")
	require.NoError(t, os.Remove(shim))
	require.NoError(t, os.Symlink(filepath.Join(defaultTC, "usr", "bin", "swiftc"), shim))
	assert.False(t, DsymutilToolchainInstalled(installPath, linkPath), "dsymutil is a symlink, not the trampoline")
}

func TestDsymutilSupportsCAS(t *testing.T) {
	skipIfNonUnix(t)

	tmp := t.TempDir()
	fake := func(name, help string) string {
		path := filepath.Join(tmp, name)
		require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nprintf '%s\\n' '"+help+"'\n"), 0o755)) //nolint:gosec // test fixture

		return path
	}

	assert.True(t, DsymutilSupportsCAS(context.Background(), fake("with", "  -cas-plugin-path <path>  CAS plugin")))
	assert.False(t, DsymutilSupportsCAS(context.Background(), fake("without", "  -o <filename>  Output file")))
	assert.False(t, DsymutilSupportsCAS(context.Background(), filepath.Join(tmp, "missing")))
}
