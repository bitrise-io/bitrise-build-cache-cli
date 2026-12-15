//go:build unit

package buildrequest_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildrequest"
)

func TestLoad_RealXcodeShapes(t *testing.T) {
	for _, tc := range []struct {
		fixture string
		want    buildrequest.Info
	}{
		{"build", buildrequest.Info{Action: "build", SchemeCommand: "launch"}},
		{"ide-dark-build", buildrequest.Info{Action: "build", QoS: "default", SchemeCommand: "launch"}},
		{"indexbuild", buildrequest.Info{Action: "indexbuild", QoS: "utility", SchemeCommand: "launch"}},
		{"archive", buildrequest.Info{Action: "install", SchemeCommand: "archive"}},
		{"archive-pkg", buildrequest.Info{Action: "install", SchemeCommand: "archive"}},
		{"analyze", buildrequest.Info{Action: "build", SchemeCommand: "launch", RunStaticAnalyzer: "YES"}},
		{"test", buildrequest.Info{Action: "build", SchemeCommand: "test"}},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			info, err := buildrequest.Load(filepath.Join("testdata", tc.fixture))
			require.NoError(t, err)
			assert.Equal(t, tc.want, info)
		})
	}
}

func TestLoad_LegacyShapes(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       buildrequest.Info
	}{
		{"parameters", `{"parameters":{"action":"build","qos":"default"}}`, buildrequest.Info{Action: "build", QoS: "default"}},
		{"flat", `{"action":"indexbuild","qos":"prepareForIndexing"}`, buildrequest.Info{Action: "indexbuild", QoS: "prepareForIndexing"}},
		{"buildRequest", `{"buildRequest":{"action":"archive"}}`, buildrequest.Info{Action: "archive"}},
		{"analyzer only from synthesized", `{"parameters":{"action":"build","overrides":{"commandLine":{"table":{"RUN_CLANG_STATIC_ANALYZER":"YES"}}}}}`, buildrequest.Info{Action: "build"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "build-request.json"), []byte(tc.body), 0o644))

			info, err := buildrequest.Load(dir)
			require.NoError(t, err)
			assert.Equal(t, tc.want, info)
		})
	}
}

func TestLoad_MissingReturnsErrNotFound(t *testing.T) {
	_, err := buildrequest.Load(t.TempDir())
	require.ErrorIs(t, err, buildrequest.ErrNotFound)
}

func TestLoad_EmptyDir(t *testing.T) {
	_, err := buildrequest.Load("")
	require.Error(t, err)
	assert.False(t, errors.Is(err, buildrequest.ErrNotFound))
}

func TestLoad_MalformedJSONReturnsDecodeError(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "build-request.json"), []byte(`not json`), 0o644))

	_, err := buildrequest.Load(dir)
	require.Error(t, err)
	assert.False(t, errors.Is(err, buildrequest.ErrNotFound))
}
