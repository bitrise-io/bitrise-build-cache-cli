//go:build unit

package xcelerate_test

import (
	"encoding/json"
	"testing"

	"github.com/bitrise-io/go-utils/v2/log"
	utilsMocks "github.com/bitrise-io/go-utils/v2/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/xcelerate"
)

func TestResolveDetailsUpload(t *testing.T) {
	cases := []struct {
		name     string
		config   bool
		env      string
		want     bool
		wantWarn bool
	}{
		{name: "config off, env unset", config: false},
		{name: "config on, env unset", config: true, want: true},
		{name: "config off, env true", config: false, env: "true", want: true},
		{name: "config on, env true", config: true, env: "1", want: true},
		{name: "config off, env false", config: false, env: "false"},
		{name: "config on, env false", config: true, env: "0"},
		{name: "config off, env invalid", config: false, env: "yes please", wantWarn: true},
		{name: "config on, env invalid", config: true, env: "yes please", want: true, wantWarn: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logger := &utilsMocks.Logger{}
			logger.On("Warnf", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
			envs := map[string]string{}
			if tc.env != "" {
				envs[xcelerate.EnvDetailsUpload] = tc.env
			}

			got := xcelerate.ResolveDetailsUpload(xcelerate.Config{DetailsUploadEnabled: tc.config}, envs, logger)

			assert.Equal(t, tc.want, got)
			if tc.wantWarn {
				logger.AssertCalled(t, "Warnf", "Ignoring invalid %s=%q: %s", xcelerate.EnvDetailsUpload, tc.env, mock.Anything)
			} else {
				logger.AssertNotCalled(t, "Warnf", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
			}
		})
	}
}

func TestConfig_DetailsUploadJSONRoundTrip(t *testing.T) {
	data, err := json.Marshal(xcelerate.Config{DetailsUploadEnabled: true})
	require.NoError(t, err)
	assert.Contains(t, string(data), `"detailsUploadEnabled":true`)

	var out xcelerate.Config
	require.NoError(t, json.Unmarshal(data, &out))
	assert.True(t, out.DetailsUploadEnabled)

	off, err := json.Marshal(xcelerate.Config{})
	require.NoError(t, err)
	assert.NotContains(t, string(off), "detailsUploadEnabled")
}

func TestConfigMigrator_KeepsDetailsUploadOptIn(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	path := writeStoredConfig(t, home, map[string]any{"detailsUploadEnabled": true})

	require.NoError(t, xcelerate.ConfigMigrator{Logger: log.NewLogger()}.Migrate(home))

	assert.Equal(t, true, readStoredConfig(t, path)["detailsUploadEnabled"])
}
