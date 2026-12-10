//go:build unit

package xcelerate

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/trampoline/download"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/utils"
	utilsMocks "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/utils/mocks"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcode_app"
)

func TestInstallXcodeToolchain_endToEnd(t *testing.T) {
	skipIfNonUnix(t)

	home := t.TempDir()
	fakeDeveloperDir := filepath.Join(t.TempDir(), "Developer")
	seedFakeDeveloperDir(t, fakeDeveloperDir)

	osProxy := &utilsMocks.OsProxyMock{
		UserHomeDirFunc: func() (string, error) { return home, nil },
	}

	installXcodeToolchain(context.Background(), log.NewLogger(), osProxy,
		"/tmp/proxy.sock", fakeDeveloperDir, "/anchor/plugin.dylib", false, dsymutilCASSupported)

	p := paths.FromHome(home)
	assert.FileExists(t, filepath.Join(p.XcodeToolchainBundleDir(), "ToolchainInfo.plist"))
	target, err := os.Readlink(p.XcodeToolchainsLinkPath())
	require.NoError(t, err)
	assert.Equal(t, p.XcodeToolchainBundleDir(), target)
}

func TestInstallXcodeToolchain_writesPluginPathIntoPlist(t *testing.T) {
	skipIfNonUnix(t)

	home := t.TempDir()
	fakeDeveloperDir := filepath.Join(t.TempDir(), "Developer")
	seedFakeDeveloperDir(t, fakeDeveloperDir)

	osProxy := &utilsMocks.OsProxyMock{
		UserHomeDirFunc: func() (string, error) { return home, nil },
	}

	installXcodeToolchain(context.Background(), log.NewLogger(), osProxy,
		"/tmp/proxy.sock", fakeDeveloperDir, "/opt/custom/libToolchainCASPlugin.dylib", false, dsymutilCASSupported)

	body := readToolchainPlist(t, home)
	assert.Contains(t, body, "<string>/opt/custom/libToolchainCASPlugin.dylib</string>",
		"caller-supplied plugin path must reach the plist verbatim")
}

func TestUninstallXcodeToolchain_removesBundleAndSymlink(t *testing.T) {
	skipIfNonUnix(t)

	home := t.TempDir()
	fakeDeveloperDir := filepath.Join(t.TempDir(), "Developer")
	seedFakeDeveloperDir(t, fakeDeveloperDir)

	osProxy := &utilsMocks.OsProxyMock{
		UserHomeDirFunc: func() (string, error) { return home, nil },
	}

	installXcodeToolchain(context.Background(), log.NewLogger(), osProxy,
		"/tmp/proxy.sock", fakeDeveloperDir, "/anchor/plugin.dylib", false, dsymutilCASSupported)
	uninstallXcodeToolchain(log.NewLogger(), osProxy)

	p := paths.FromHome(home)
	_, err := os.Lstat(p.XcodeToolchainBundleDir())
	assert.True(t, errors.Is(err, fs.ErrNotExist))
	_, err = os.Lstat(p.XcodeToolchainsLinkPath())
	assert.True(t, errors.Is(err, fs.ErrNotExist))
}

// Helpers.

func seedFakeDeveloperDir(t *testing.T, root string) {
	t.Helper()

	defaultTC := filepath.Join(root, "Toolchains", "XcodeDefault.xctoolchain")
	for _, d := range []string{"usr/bin", "usr/lib", "Developer"} {
		require.NoError(t, os.MkdirAll(filepath.Join(defaultTC, d), 0o755))
	}
	for _, name := range []string{"swiftc", "clang"} {
		require.NoError(t, os.WriteFile(filepath.Join(defaultTC, "usr", "bin", name), []byte("#!/bin/sh\nexit 0\n"), 0o755)) //nolint:gosec
	}
}

func failingCmdFunc(t *testing.T) utils.CommandFunc {
	return func(_ context.Context, cmd string, args ...string) utils.Command {
		t.Fatalf("cmd should not be invoked (got %s %v)", cmd, args)

		return nil
	}
}

func dsymutilCASSupported(context.Context, string) bool { return true }

func skipIfNonUnix(t *testing.T) {
	t.Helper()

	if runtime.GOOS == "windows" {
		t.Skip("symlink tests are POSIX-only")
	}
}

func readToolchainPlist(t *testing.T, home string) string {
	t.Helper()

	plistPath := filepath.Join(paths.FromHome(home).XcodeToolchainBundleDir(), "ToolchainInfo.plist")
	body, err := os.ReadFile(plistPath) //nolint:gosec // test-controlled path
	require.NoError(t, err)

	return string(body)
}

func TestDeveloperDirFromXcodebuildPath(t *testing.T) {
	cases := map[string]string{
		"/Applications/Xcode.app/Contents/Developer/usr/bin/xcodebuild": "/Applications/Xcode.app/Contents/Developer",
		"/opt/some-wrapper/xcodebuild":                                  "",
		"":                                                              "",
	}
	for in, want := range cases {
		assert.Equal(t, want, developerDirFromXcodebuildPath(in), "input: %s", in)
	}
}

func TestResolveDeveloperDir_derivesFromXcodebuildPath(t *testing.T) {
	got, err := resolveDeveloperDir(context.Background(), failingCmdFunc(t),
		"/Applications/Xcode.app/Contents/Developer/usr/bin/xcodebuild")
	require.NoError(t, err)
	assert.Equal(t, "/Applications/Xcode.app/Contents/Developer", got)
}

func TestResolveDeveloperDir_fallsBackToXcodeSelect(t *testing.T) {
	called := false
	cmdFunc := func(_ context.Context, cmd string, args ...string) utils.Command {
		if cmd == "xcode-select" && len(args) > 0 && args[0] == "-p" {
			called = true

			return &utilsMocks.CommandMock{
				CombinedOutputFunc: func() ([]byte, error) {
					return []byte("/Applications/Xcode.app/Contents/Developer\n"), nil
				},
			}
		}

		t.Fatalf("unexpected command %s %v", cmd, args)

		return nil
	}

	got, err := resolveDeveloperDir(context.Background(), cmdFunc, "/opt/some-wrapper/xcodebuild")
	require.NoError(t, err)
	assert.True(t, called)
	assert.Equal(t, "/Applications/Xcode.app/Contents/Developer", got)
}

func TestResolveDeveloperDir_xcodeSelectErrorPropagates(t *testing.T) {
	cmdFunc := func(_ context.Context, _ string, _ ...string) utils.Command {
		return &utilsMocks.CommandMock{
			CombinedOutputFunc: func() ([]byte, error) {
				return nil, errors.New("xcode-select missing")
			},
		}
	}

	_, err := resolveDeveloperDir(context.Background(), cmdFunc, "/opt/not-matching/path")
	require.Error(t, err)
}

func TestResolveDeveloperDir_xcodeSelectEmptyIsError(t *testing.T) {
	cmdFunc := func(_ context.Context, _ string, _ ...string) utils.Command {
		return &utilsMocks.CommandMock{
			CombinedOutputFunc: func() ([]byte, error) {
				return []byte("\n"), nil
			},
		}
	}

	_, err := resolveDeveloperDir(context.Background(), cmdFunc, "/opt/not-matching/path")
	require.Error(t, err)
}

func TestInstallXcodeToolchain_dsymutilToolchain(t *testing.T) {
	skipIfNonUnix(t)

	home := t.TempDir()
	fakeDeveloperDir := filepath.Join(t.TempDir(), "Developer")
	seedFakeDeveloperDir(t, fakeDeveloperDir)
	trampoline := filepath.Join(t.TempDir(), "trampoline")
	require.NoError(t, os.WriteFile(trampoline, []byte("TRAMPOLINE"), 0o755)) //nolint:gosec // test fixture
	t.Setenv(download.EnvOverride, trampoline)

	osProxy := &utilsMocks.OsProxyMock{
		UserHomeDirFunc: func() (string, error) { return home, nil },
	}
	p := paths.FromHome(home)
	installed := func() bool {
		return xcode_app.DsymutilToolchainInstalled(p.XcodeDsymutilToolchainBundleDir(), p.XcodeDsymutilToolchainsLinkPath())
	}

	installXcodeToolchain(context.Background(), log.NewLogger(), osProxy, "/tmp/proxy.sock", fakeDeveloperDir, "/anchor/plugin.dylib", false, dsymutilCASSupported)
	assert.True(t, installed())

	installXcodeToolchain(context.Background(), log.NewLogger(), osProxy, "/tmp/proxy.sock", fakeDeveloperDir, "/anchor/plugin.dylib", true, dsymutilCASSupported)
	assert.False(t, installed(), "killswitch must remove an earlier install")
	assert.NoDirExists(t, p.XcodeDsymutilToolchainBundleDir())

	installXcodeToolchain(context.Background(), log.NewLogger(), osProxy, "/tmp/proxy.sock", fakeDeveloperDir, "/anchor/plugin.dylib", false, dsymutilCASSupported)
	installXcodeToolchain(context.Background(), log.NewLogger(), osProxy, "/tmp/proxy.sock", "", "/anchor/plugin.dylib", false, dsymutilCASSupported)
	assert.True(t, installed(), "an activation without a developer dir keeps an earlier install")
	installXcodeToolchain(context.Background(), log.NewLogger(), osProxy, "/tmp/proxy.sock", "", "/anchor/plugin.dylib", true, dsymutilCASSupported)
	assert.False(t, installed(), "killswitch without a developer dir must remove an earlier install")
	assert.FileExists(t, filepath.Join(p.XcodeToolchainBundleDir(), "usr", "bin", "swiftc"), "only the dsymutil toolchain goes")

	installXcodeToolchain(context.Background(), log.NewLogger(), osProxy, "/tmp/proxy.sock", fakeDeveloperDir, "/anchor/plugin.dylib", false, dsymutilCASSupported)
	uninstallXcodeToolchain(log.NewLogger(), osProxy)
	assert.False(t, installed())
	assert.NoDirExists(t, p.XcodeDsymutilToolchainBundleDir())
	_, err := os.Lstat(p.XcodeDsymutilToolchainsLinkPath())
	assert.True(t, errors.Is(err, fs.ErrNotExist))
}

func TestInstallXcodeToolchain_dsymutilWithoutCASSupport(t *testing.T) {
	skipIfNonUnix(t)

	home := t.TempDir()
	fakeDeveloperDir := filepath.Join(t.TempDir(), "Developer")
	seedFakeDeveloperDir(t, fakeDeveloperDir)
	trampoline := filepath.Join(t.TempDir(), "trampoline")
	require.NoError(t, os.WriteFile(trampoline, []byte("TRAMPOLINE"), 0o755)) //nolint:gosec // test fixture
	t.Setenv(download.EnvOverride, trampoline)

	osProxy := &utilsMocks.OsProxyMock{
		UserHomeDirFunc: func() (string, error) { return home, nil },
	}
	p := paths.FromHome(home)
	var probed string
	noCASSupport := func(_ context.Context, dsymutilPath string) bool {
		probed = dsymutilPath

		return false
	}

	installXcodeToolchain(context.Background(), log.NewLogger(), osProxy, "/tmp/proxy.sock", fakeDeveloperDir, "/anchor/plugin.dylib", false, dsymutilCASSupported)
	require.True(t, xcode_app.DsymutilToolchainInstalled(p.XcodeDsymutilToolchainBundleDir(), p.XcodeDsymutilToolchainsLinkPath()))

	installXcodeToolchain(context.Background(), log.NewLogger(), osProxy, "/tmp/proxy.sock", fakeDeveloperDir, "/anchor/plugin.dylib", false, noCASSupport)

	assert.Equal(t, filepath.Join(fakeDeveloperDir, "Toolchains", "XcodeDefault.xctoolchain", "usr", "bin", "dsymutil"), probed)
	assert.False(t, xcode_app.DsymutilToolchainInstalled(p.XcodeDsymutilToolchainBundleDir(), p.XcodeDsymutilToolchainsLinkPath()))
	assert.NoDirExists(t, p.XcodeDsymutilToolchainBundleDir())
	assert.FileExists(t, filepath.Join(p.XcodeToolchainBundleDir(), "ToolchainInfo.plist"), "the main toolchain still installs")
}

func TestInstallXcodeAppIntegration_killswitchWithoutDeveloperDir(t *testing.T) {
	skipIfNonUnix(t)

	home := t.TempDir()
	fakeDeveloperDir := filepath.Join(t.TempDir(), "Developer")
	seedFakeDeveloperDir(t, fakeDeveloperDir)
	trampoline := filepath.Join(t.TempDir(), "trampoline")
	require.NoError(t, os.WriteFile(trampoline, []byte("TRAMPOLINE"), 0o755)) //nolint:gosec // test fixture
	t.Setenv(download.EnvOverride, trampoline)

	osProxy := &utilsMocks.OsProxyMock{
		UserHomeDirFunc: func() (string, error) { return home, nil },
		LstatFunc:       os.Lstat,
		MkdirAllFunc:    os.MkdirAll,
		WriteFileFunc:   os.WriteFile,
	}
	p := paths.FromHome(home)
	installXcodeToolchain(context.Background(), log.NewLogger(), osProxy, "/tmp/proxy.sock", fakeDeveloperDir, "/anchor/plugin.dylib", false, dsymutilCASSupported)
	require.True(t, xcode_app.DsymutilToolchainInstalled(p.XcodeDsymutilToolchainBundleDir(), p.XcodeDsymutilToolchainsLinkPath()))

	failingXcodeSelect := func(_ context.Context, _ string, _ ...string) utils.Command {
		return &utilsMocks.CommandMock{CombinedOutputFunc: func() ([]byte, error) { return nil, errors.New("xcode-select failed") }}
	}
	installXcodeAppIntegration(context.Background(), log.NewLogger(), osProxy, failingXcodeSelect,
		map[string]string{EnvSkipDsymutilShim: "1"}, "/opt/wrapper/xcodebuild", "/tmp/proxy.sock")

	assert.NoDirExists(t, p.XcodeDsymutilToolchainBundleDir())
}

func TestUsesSelectedXcode(t *testing.T) {
	const selected = "/Applications/Xcode.app/Contents/Developer"
	const other = "/Applications/Xcode-26.app/Contents/Developer"
	links := map[string]string{
		paths.XcodeSelectLinkPath:      selected,
		selected:                       selected,
		other:                          other,
		"/opt/bin/xcodebuild-other":    other + "/usr/bin/xcodebuild",
		"/opt/bin/xcodebuild-selected": selected + "/usr/bin/xcodebuild",
	}
	evalSymlinks := func(p string) (string, error) {
		if v, ok := links[p]; ok {
			return v, nil
		}

		return "", fs.ErrNotExist
	}

	for _, tt := range []struct {
		name           string
		xcodebuildPath string
		developerDir   string
		want           bool
	}{
		{name: "xcode-select shim", xcodebuildPath: "/usr/bin/xcodebuild", want: true},
		{name: "no xcodebuild path", want: true},
		{name: "selected Xcode by absolute path", xcodebuildPath: selected + "/usr/bin/xcodebuild", want: true},
		{name: "other Xcode by absolute path", xcodebuildPath: other + "/usr/bin/xcodebuild"},
		{name: "DEVELOPER_DIR on the selected Xcode", xcodebuildPath: "/usr/bin/xcodebuild", developerDir: selected, want: true},
		{name: "DEVELOPER_DIR as app bundle", xcodebuildPath: "/usr/bin/xcodebuild", developerDir: "/Applications/Xcode.app", want: true},
		{name: "DEVELOPER_DIR on another Xcode", xcodebuildPath: "/usr/bin/xcodebuild", developerDir: other},
		{name: "DEVELOPER_DIR does not resolve", xcodebuildPath: "/usr/bin/xcodebuild", developerDir: "/nowhere"},
		{name: "DEVELOPER_DIR on the selected Xcode, xcodebuild from another", xcodebuildPath: other + "/usr/bin/xcodebuild", developerDir: selected},
		{name: "DEVELOPER_DIR and xcodebuild both on the selected Xcode", xcodebuildPath: selected + "/usr/bin/xcodebuild", developerDir: selected, want: true},
		{name: "xcodebuild symlink into another Xcode", xcodebuildPath: "/opt/bin/xcodebuild-other"},
		{name: "xcodebuild symlink into the selected Xcode", xcodebuildPath: "/opt/bin/xcodebuild-selected", want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, UsesSelectedXcode(tt.xcodebuildPath, tt.developerDir, evalSymlinks))
		})
	}

	t.Run("anchor does not resolve", func(t *testing.T) {
		noLinks := func(string) (string, error) { return "", fs.ErrNotExist }
		assert.False(t, UsesSelectedXcode("/usr/bin/xcodebuild", selected, noLinks))
		assert.False(t, UsesSelectedXcode("/usr/bin/xcodebuild", "", noLinks))
	})
}
