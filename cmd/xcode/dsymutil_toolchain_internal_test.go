//go:build unit

package xcode

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/analytics/multiplatform"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/common"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/xcelerate"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/invocations"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/xcodeargs"
	xcodeargsMocks "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/xcodeargs/mocks"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcode_app"
)

const (
	testSelectedDeveloperDir = "/Applications/Xcode.app/Contents/Developer"
	testOtherDeveloperDir    = "/Applications/Xcode-26.app/Contents/Developer"
)

func testEvalSymlinks(p string) (string, error) {
	switch p {
	case paths.XcodeSelectLinkPath, testSelectedDeveloperDir:
		return testSelectedDeveloperDir, nil
	case testOtherDeveloperDir:
		return testOtherDeveloperDir, nil
	}

	return "", fs.ErrNotExist
}

func Test_assembleArgs_dsymutilToolchain(t *testing.T) {
	const ours = "TOOLCHAINS=" + xcode_app.DsymutilToolchainID + " $(inherited)"

	for _, tt := range []struct {
		name          string
		install       bool
		config        xcelerate.Config
		args          []string
		noArchive     bool
		toolchainsEnv string
		developerDir  string
		want          []string
	}{
		{name: "toolchain installed", install: true, config: xcelerate.Config{BuildCacheEnabled: true}, want: []string{ours}},
		{name: "DEVELOPER_DIR on the selected Xcode", install: true, config: xcelerate.Config{BuildCacheEnabled: true}, developerDir: testSelectedDeveloperDir, want: []string{ours}},
		{name: "toolchain not installed", config: xcelerate.Config{BuildCacheEnabled: true}},
		{name: "cache disabled", install: true},
		{name: "cache flags skipped", install: true, config: xcelerate.Config{BuildCacheEnabled: true, BuildCacheSkipFlags: true}},
		{name: "install action", install: true, config: xcelerate.Config{BuildCacheEnabled: true}, noArchive: true, args: []string{"install"}, want: []string{ours}},
		{name: "test action", install: true, config: xcelerate.Config{BuildCacheEnabled: true}, noArchive: true, args: []string{"test"}},
		{name: "build action", install: true, config: xcelerate.Config{BuildCacheEnabled: true}, noArchive: true, args: []string{"build"}},
		{name: "scheme named install matches like HasBuildAction", install: true, config: xcelerate.Config{BuildCacheEnabled: true}, noArchive: true, args: []string{"-scheme", "install", "build"}, want: []string{ours}},
		{name: "query action", install: true, config: xcelerate.Config{BuildCacheEnabled: true}, noArchive: true, args: []string{"-showBuildSettings"}},
		{name: "user TOOLCHAINS on argv", install: true, config: xcelerate.Config{BuildCacheEnabled: true}, args: []string{"TOOLCHAINS=org.swift.62"}, want: []string{"TOOLCHAINS=org.swift.62"}},
		{name: "user -toolchain on argv", install: true, config: xcelerate.Config{BuildCacheEnabled: true}, args: []string{"-toolchain", "org.swift.62"}},
		{name: "user TOOLCHAINS in env", install: true, config: xcelerate.Config{BuildCacheEnabled: true}, toolchainsEnv: "org.swift.62"},
		{name: "DEVELOPER_DIR on another Xcode", install: true, config: xcelerate.Config{BuildCacheEnabled: true}, developerDir: testOtherDeveloperDir},
		{name: "xcodebuild of another Xcode", install: true, config: xcelerate.Config{BuildCacheEnabled: true, OriginalXcodebuildPath: testOtherDeveloperDir + "/usr/bin/xcodebuild"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("TOOLCHAINS", tt.toolchainsEnv)
			t.Setenv("DEVELOPER_DIR", tt.developerDir)
			p := paths.FromHome(t.TempDir())
			if tt.install {
				installFakeDsymutilToolchain(t, p)
			}
			argv := []string{"-project", "Example.xcodeproj", "-target", "Example"}
			if !tt.noArchive {
				argv = append(argv, "archive")
			}
			argv = append(argv, tt.args...)
			r := XcodebuildRunner{
				Config:       tt.config,
				Logger:       bundleTestLogger,
				Paths:        p,
				NoXcresult:   true,
				XcodeArgs:    xcodeargs.NewDefault(&cobra.Command{Use: "xcodebuild"}, argv, bundleTestLogger),
				evalSymlinks: testEvalSymlinks,
			}

			var got []string
			for _, arg := range r.assembleArgs() {
				if strings.HasPrefix(arg, "TOOLCHAINS=") {
					got = append(got, arg)
				}
			}

			assert.Equal(t, tt.want, got)
		})
	}
}

func Test_selectsDsymutilToolchain_userToolchainOnArgv(t *testing.T) {
	t.Setenv("TOOLCHAINS", "")
	t.Setenv("DEVELOPER_DIR", "")
	p := paths.FromHome(t.TempDir())
	installFakeDsymutilToolchain(t, p)

	for _, tt := range []struct {
		args []string
		want bool
	}{
		{want: true},
		{args: []string{"TOOLCHAINS=org.swift.62"}},
		{args: []string{"TOOLCHAINS="}},
		{args: []string{"-toolchain", "org.swift.62"}},
		{args: []string{"-toolchain=org.swift.62"}},
		{args: []string{"--toolchain", "org.swift.62"}},
	} {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			argv := append([]string{"-project", "Example.xcodeproj", "archive"}, tt.args...)
			r := XcodebuildRunner{
				Logger:       bundleTestLogger,
				XcodeArgs:    xcodeargs.NewDefault(&cobra.Command{Use: "xcodebuild"}, argv, bundleTestLogger),
				evalSymlinks: testEvalSymlinks,
			}

			assert.Equal(t, tt.want, r.selectsDsymutilToolchain(p))
		})
	}
}

func Test_dsymutilShimEnv(t *testing.T) {
	ours := "TOOLCHAINS=" + dsymutilToolchains
	anchorPlugin := paths.XcodeSelectLinkCASPluginPath()
	cwd, err := os.Getwd()
	require.NoError(t, err)

	for _, tt := range []struct {
		name string
		argv []string
		want []string
	}{
		{
			name: "managed CAS",
			argv: []string{"build", ours, "COMPILATION_CACHE_CAS_PATH=/home/.bitrise/cache/xcode-cas"},
			want: []string{
				"BITRISE_XCELERATE_DSYMUTIL_CAS_PATH=/home/.bitrise/cache/xcode-cas/plugin",
				"BITRISE_XCELERATE_DSYMUTIL_CAS_PLUGIN_PATH=" + anchorPlugin,
			},
		},
		{
			name: "user CAS and plugin",
			argv: []string{"build", "COMPILATION_CACHE_CAS_PATH=/custom/cas", "COMPILATION_CACHE_PLUGIN_PATH=/custom/plugin.dylib", ours},
			want: []string{
				"BITRISE_XCELERATE_DSYMUTIL_CAS_PATH=/custom/cas/plugin",
				"BITRISE_XCELERATE_DSYMUTIL_CAS_PLUGIN_PATH=/custom/plugin.dylib",
			},
		},
		{
			name: "relative CAS and plugin resolve against the working directory",
			argv: []string{"build", ours, "COMPILATION_CACHE_CAS_PATH=cas", "COMPILATION_CACHE_PLUGIN_PATH=lib/plugin.dylib"},
			want: []string{
				"BITRISE_XCELERATE_DSYMUTIL_CAS_PATH=" + filepath.Join(cwd, "cas", "plugin"),
				"BITRISE_XCELERATE_DSYMUTIL_CAS_PLUGIN_PATH=" + filepath.Join(cwd, "lib", "plugin.dylib"),
			},
		},
		{name: "toolchain not selected", argv: []string{"build", "COMPILATION_CACHE_CAS_PATH=/cas"}},
		{name: "user toolchain", argv: []string{"build", "TOOLCHAINS=org.swift.62", "COMPILATION_CACHE_CAS_PATH=/cas"}},
		{name: "no CAS path", argv: []string{"build", ours}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, dsymutilShimEnv(tt.argv))
		})
	}
}

func Test_Run_HandsDsymutilShimEnvToXcodebuild(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BITRISE_INVOCATION_ID", "")

	argsMock := &xcodeargsMocks.XcodeArgsMock{
		HasBuildActionFunc: func() bool { return true },
		ArgsFunc: func(_ map[string]string) []string {
			return []string{"build", "TOOLCHAINS=" + dsymutilToolchains, "COMPILATION_CACHE_CAS_PATH=/cas"}
		},
		CommandFunc:      func() string { return "xcodebuild build" },
		ShortCommandFunc: func() string { return "xcodebuild build" },
	}
	xcodeRunner := &recordingXcodeRunner{stats: xcodeargs.RunStats{Success: true}}

	r := &XcodebuildRunner{
		Config:        xcelerate.Config{BuildCacheEnabled: true, ProxySocketPath: "/tmp/sock", Silent: true},
		Metadata:      common.CacheConfigMetadata{},
		InvocationID:  "build-inv-dsymutil",
		Logger:        bundleTestLogger,
		CacheLogger:   bundleTestLogger,
		XcodeRunner:   xcodeRunner,
		XcodeArgs:     argsMock,
		NoXcresult:    true,
		invocationAPI: &countingInvocationSaver{},
		relationAPI: &relationSenderMock{
			PutInvocationRelationFunc: func(_ multiplatform.InvocationRelation) error { return nil },
		},
		localLogger: &localInvocationLoggerMock{
			AppendFunc: func(_ invocations.Record) error { return nil },
		},
	}

	_ = r.Run(context.Background())

	assert.Contains(t, xcodeRunner.lastEnv, "BITRISE_XCELERATE_DSYMUTIL_CAS_PATH=/cas/plugin")
}

func installFakeDsymutilToolchain(t *testing.T, p paths.Paths) {
	t.Helper()

	defaultTC := filepath.Join(t.TempDir(), "XcodeDefault.xctoolchain")
	require.NoError(t, os.MkdirAll(filepath.Join(defaultTC, "usr", "lib"), 0o755))
	trampoline := filepath.Join(t.TempDir(), "trampoline")
	require.NoError(t, os.WriteFile(trampoline, []byte("TRAMPOLINE"), 0o755)) //nolint:gosec // test fixture

	require.NoError(t, xcode_app.InstallDsymutilToolchain(context.Background(), p.XcodeDsymutilToolchainBundleDir(), defaultTC, trampoline))
	require.NoError(t, xcode_app.LinkToolchain(p.XcodeDsymutilToolchainBundleDir(), p.XcodeDsymutilToolchainsLinkPath()))
}
