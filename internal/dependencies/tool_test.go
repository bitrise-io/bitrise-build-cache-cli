//go:build unit

package dependencies

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
)

func skipIfRoot(t *testing.T) {
	t.Helper()

	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
}

func readOnlyDir(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	return dir
}

func fallbackTo(dir string) func() (string, error) {
	return func() (string, error) { return dir, nil }
}

func TestChooseInstallDir_PreferredWritable(t *testing.T) {
	preferred := t.TempDir()

	dir, err := chooseInstallDir(preferred, func() (string, error) {
		t.Fatal("fallback must not be resolved when the preferred dir is writable")

		return "", nil
	}, log.NewLogger())

	require.NoError(t, err)
	assert.Equal(t, preferred, dir)

	entries, err := os.ReadDir(preferred)
	require.NoError(t, err)
	assert.Empty(t, entries, "write probe must be cleaned up")
}

func TestChooseInstallDir_PreferredMissing_CreatesFallback(t *testing.T) {
	preferred := filepath.Join(t.TempDir(), "missing")
	fallback := filepath.Join(t.TempDir(), ".local", "bin")

	dir, err := chooseInstallDir(preferred, fallbackTo(fallback), log.NewLogger())

	require.NoError(t, err)
	assert.Equal(t, fallback, dir)
	assert.DirExists(t, fallback)
	assert.NoDirExists(t, preferred, "preferred dir must not be created")
}

func TestChooseInstallDir_PreferredReadOnly_UsesFallback(t *testing.T) {
	skipIfRoot(t)

	fallback := t.TempDir()

	dir, err := chooseInstallDir(readOnlyDir(t), fallbackTo(fallback), log.NewLogger())

	require.NoError(t, err)
	assert.Equal(t, fallback, dir)
}

func TestChooseInstallDir_NeitherWritable(t *testing.T) {
	skipIfRoot(t)

	preferred := readOnlyDir(t)
	fallback := filepath.Join(readOnlyDir(t), "bin")

	_, err := chooseInstallDir(preferred, fallbackTo(fallback), log.NewLogger())

	require.Error(t, err)
	assert.Contains(t, err.Error(), preferred)
	assert.Contains(t, err.Error(), fallback)
}

func TestChooseInstallDir_FallbackExistsButReadOnly(t *testing.T) {
	skipIfRoot(t)

	preferred := readOnlyDir(t)
	fallback := readOnlyDir(t)

	_, err := chooseInstallDir(preferred, fallbackTo(fallback), log.NewLogger())

	require.Error(t, err)
	assert.Contains(t, err.Error(), preferred)
	assert.Contains(t, err.Error(), fallback)
}

func TestChooseInstallDir_FallbackUnresolvable(t *testing.T) {
	preferred := filepath.Join(t.TempDir(), "missing")

	_, err := chooseInstallDir(preferred, func() (string, error) {
		return "", errors.New("no home")
	}, log.NewLogger())

	require.Error(t, err)
	assert.Contains(t, err.Error(), preferred)
	assert.Contains(t, err.Error(), "no home")
}

func TestEnsureAll_AllInstalled_SkipsDirChoice(t *testing.T) {
	pathDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(pathDir, "present-tool"), []byte("#!/bin/sh\n"), 0o755))
	t.Setenv("PATH", pathDir)

	tools := []Tool{{
		Name: "present-tool",
		Install: func(context.Context, string, log.Logger) error {
			t.Fatal("installed tool must not be reinstalled")

			return nil
		},
	}}

	dir, err := ensureAll(t.Context(), tools, log.NewLogger(), func() (string, error) {
		t.Fatal("install dir must not be chosen when nothing is missing")

		return "", nil
	})

	require.NoError(t, err)
	assert.Empty(t, dir)
}

func TestEnsureAll_InstallsMissingIntoChosenDir(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	chosen := t.TempDir()

	var installedInto []string
	install := func(_ context.Context, dir string, _ log.Logger) error {
		installedInto = append(installedInto, dir)

		return nil
	}
	tools := []Tool{
		{Name: "missing-a", Install: install},
		{Name: "missing-b", Install: install},
	}

	chooseCalls := 0
	dir, err := ensureAll(t.Context(), tools, log.NewLogger(), func() (string, error) {
		chooseCalls++

		return chosen, nil
	})

	require.NoError(t, err)
	assert.Equal(t, chosen, dir)
	assert.Equal(t, 1, chooseCalls)
	assert.Equal(t, []string{chosen, chosen}, installedInto)
}

func TestEnsureAll_DirChoiceError(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	tools := []Tool{{
		Name: "missing",
		Install: func(context.Context, string, log.Logger) error {
			t.Fatal("must not install without an install dir")

			return nil
		},
	}}

	_, err := ensureAll(t.Context(), tools, log.NewLogger(), func() (string, error) {
		return "", errors.New("no writable install dir")
	})

	require.ErrorContains(t, err, "no writable install dir")
}

func TestEnsureAll_InstallError(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	tools := []Tool{{
		Name: "missing",
		Install: func(context.Context, string, log.Logger) error {
			return errors.New("boom")
		},
	}}

	_, err := ensureAll(t.Context(), tools, log.NewLogger(), fallbackTo(t.TempDir()))

	require.ErrorContains(t, err, "install missing: boom")
}

func TestInstallFromMirrors_ExtractsIntoDir(t *testing.T) {
	archive := tarGz(t, "ccache-4.13.2-linux/ccache", []byte("binary"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(archive)
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()

	require.NoError(t, installFromMirrors(t.Context(), dir, log.NewLogger(), []string{srv.URL}, "ccache"))

	content, err := os.ReadFile(filepath.Join(dir, "ccache"))
	require.NoError(t, err)
	assert.Equal(t, "binary", string(content))

	info, err := os.Stat(filepath.Join(dir, "ccache"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), info.Mode().Perm())
}

func tarGz(t *testing.T, name string, content []byte) []byte {
	t.Helper()

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg}))
	_, err := tw.Write(content)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())

	return buf.Bytes()
}

func TestCLITool_SelfInstallsIntoDir(t *testing.T) {
	require.True(t, isMainCLIBinary(), "test binary is built from the CLI module")

	tool, err := CLITool()
	require.NoError(t, err)

	dir := t.TempDir()
	require.NoError(t, tool.Install(t.Context(), dir, log.NewLogger()))

	info, err := os.Stat(filepath.Join(dir, paths.CLIBinaryName))
	require.NoError(t, err)
	assert.NotZero(t, info.Size())
	assert.Equal(t, os.FileMode(0o755), info.Mode().Perm())
}
