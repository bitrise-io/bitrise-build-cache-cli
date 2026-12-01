//go:build unit

package xcelerate

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/utils"
	utilsMocks "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/utils/mocks"
)

func TestApplyPersistedToggles_ResolvesEachToggleIndependently(t *testing.T) {
	type toggle struct{ explicit, flag, saved bool }

	cases := []struct {
		name                 string
		wrapperless, details toggle
		wantW, wantD         bool
	}{
		{name: "W unset carries saved on", wrapperless: toggle{saved: true}, details: toggle{explicit: true, flag: true}, wantW: true, wantD: true},
		{name: "W unset carries saved off", wrapperless: toggle{}, details: toggle{explicit: true, saved: true}},
		{name: "W explicit on beats saved on", wrapperless: toggle{explicit: true, flag: true, saved: true}, details: toggle{}, wantW: true},
		{name: "W explicit on beats saved off", wrapperless: toggle{explicit: true, flag: true}, details: toggle{saved: true}, wantW: true, wantD: true},
		{name: "W explicit off beats saved on", wrapperless: toggle{explicit: true, saved: true}, details: toggle{}},
		{name: "W explicit off beats saved off", wrapperless: toggle{explicit: true}, details: toggle{saved: true}, wantD: true},
		{name: "D unset carries saved on", details: toggle{saved: true}, wrapperless: toggle{explicit: true, flag: true}, wantD: true, wantW: true},
		{name: "D unset carries saved off", details: toggle{}, wrapperless: toggle{explicit: true, saved: true}},
		{name: "D explicit on beats saved on", details: toggle{explicit: true, flag: true, saved: true}, wrapperless: toggle{}, wantD: true},
		{name: "D explicit on beats saved off", details: toggle{explicit: true, flag: true}, wrapperless: toggle{saved: true}, wantD: true, wantW: true},
		{name: "D explicit off beats saved on", details: toggle{explicit: true, saved: true}, wrapperless: toggle{}},
		{name: "D explicit off beats saved off", details: toggle{explicit: true}, wrapperless: toggle{saved: true}, wantW: true},
		{name: "W unset replaces a non-flag on with saved", wrapperless: toggle{flag: true}},
		{name: "D unset keeps a non-flag on", details: toggle{flag: true}, wantD: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			params := Params{
				WrapperlessPipelineEnabled:  tc.wrapperless.flag,
				WrapperlessPipelineExplicit: tc.wrapperless.explicit,
				DetailsUploadEnabled:        tc.details.flag,
				DetailsUploadExplicit:       tc.details.explicit,
			}

			applyPersistedToggles(&params, Config{
				WrapperlessPipelineEnabled: tc.wrapperless.saved,
				DetailsUploadEnabled:       tc.details.saved,
			})

			assert.Equal(t, tc.wantW, params.WrapperlessPipelineEnabled, "wrapperless")
			assert.Equal(t, tc.wantD, params.DetailsUploadEnabled, "details upload")
		})
	}
}

func TestOverrideFromExistingConfig_AppliesPersistedToggles(t *testing.T) {
	home := t.TempDir()
	osProxy := &utilsMocks.OsProxyMock{
		UserHomeDirFunc: func() (string, error) { return home, nil },
		OpenFileFunc:    os.OpenFile,
	}

	configPath := PathFor(osProxy, "config.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(configPath), 0o755))
	body, err := json.Marshal(Config{WrapperlessPipelineEnabled: true, DetailsUploadEnabled: true})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(configPath, body, 0o600))

	params := Params{WrapperlessPipelineExplicit: true}
	overrideActivateXcodeParamsFromExistingConfig(
		log.NewLogger(), osProxy, &params, utils.DefaultDecoderFactory{}, map[string]string{})

	assert.False(t, params.WrapperlessPipelineEnabled, "explicit --wrapperless-pipeline=false must beat persisted true")
	assert.True(t, params.DetailsUploadEnabled, "re-run must preserve the persisted details opt-in")
}

func TestEnsureLogDir_CreatesWhatTheProxyWouldCreateLazily(t *testing.T) {
	home := t.TempDir()
	logDir := paths.FromHome(home).XcelerateLogDir()
	require.NoDirExists(t, logDir)

	ensureLogDir(log.NewLogger(), &utilsMocks.OsProxyMock{
		UserHomeDirFunc: func() (string, error) { return home, nil },
		MkdirAllFunc:    os.MkdirAll,
	})

	assert.DirExists(t, logDir)
}

func TestEnsureLogDir_FailureDoesNotStopActivation(t *testing.T) {
	ensureLogDir(log.NewLogger(), &utilsMocks.OsProxyMock{
		UserHomeDirFunc: func() (string, error) { return "", errors.New("no home") },
		MkdirAllFunc:    func(string, os.FileMode) error { return errors.New("read-only fs") },
	})
}
