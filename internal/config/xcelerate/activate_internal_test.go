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

func TestOverrideFromExistingConfig_CarriesWrapperlessPipelineForward(t *testing.T) {
	params := loadParamsWithSavedWrapperless(t, true, Params{})

	assert.True(t, params.WrapperlessPipelineEnabled, "silent re-run must preserve the persisted opt-in")
}

func TestOverrideFromExistingConfig_ExplicitFalseTurnsWrapperlessOff(t *testing.T) {
	params := loadParamsWithSavedWrapperless(t, true, Params{WrapperlessPipelineExplicit: true})

	assert.False(t, params.WrapperlessPipelineEnabled, "explicit --wrapperless-pipeline=false must beat persisted true")
}

func TestOverrideFromExistingConfig_ExplicitTrueStaysOn(t *testing.T) {
	params := loadParamsWithSavedWrapperless(t, false, Params{
		WrapperlessPipelineEnabled:  true,
		WrapperlessPipelineExplicit: true,
	})

	assert.True(t, params.WrapperlessPipelineEnabled, "explicit --wrapperless-pipeline=true must beat persisted false")
}

func TestApplyPersistedToggles_ResolvesEachToggleIndependently(t *testing.T) {
	type toggle struct{ explicit, flag, saved bool }

	cases := []struct {
		name                 string
		wrapperless, details toggle
		wantW, wantD         bool
	}{
		{name: "D unset carries saved on", details: toggle{saved: true}, wrapperless: toggle{explicit: true, flag: true}, wantD: true, wantW: true},
		{name: "D unset carries saved off", wrapperless: toggle{explicit: true, saved: true}},
		{name: "D explicit on beats saved off", details: toggle{explicit: true, flag: true}, wrapperless: toggle{saved: true}, wantD: true, wantW: true},
		{name: "D explicit off beats saved on", details: toggle{explicit: true, saved: true}},
		{name: "D explicit on keeps saved on", details: toggle{explicit: true, flag: true, saved: true}, wantD: true},
		{name: "D unset replaces a non-flag on with saved", details: toggle{flag: true}},
		{name: "W unset replaces a non-flag on with saved", wrapperless: toggle{flag: true}, details: toggle{saved: true}, wantD: true},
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

func TestOverrideFromExistingConfig_CarriesDetailsUploadForward(t *testing.T) {
	osProxy := osProxyWithConfig(t, t.TempDir(), Config{DetailsUploadEnabled: true})

	params := Params{}
	overrideActivateXcodeParamsFromExistingConfig(
		log.NewLogger(), osProxy, &params, utils.DefaultDecoderFactory{}, map[string]string{})

	assert.True(t, params.DetailsUploadEnabled, "a re-run without --details-upload must keep the persisted opt-in")
}

func loadParamsWithSavedWrapperless(t *testing.T, savedWrapperless bool, params Params) Params {
	t.Helper()

	osProxy := osProxyWithConfig(t, t.TempDir(), Config{WrapperlessPipelineEnabled: savedWrapperless})
	overrideActivateXcodeParamsFromExistingConfig(
		log.NewLogger(), osProxy, &params, utils.DefaultDecoderFactory{}, map[string]string{})

	return params
}

func osProxyWithConfig(t *testing.T, home string, cfg Config) *utilsMocks.OsProxyMock {
	t.Helper()

	osProxy := &utilsMocks.OsProxyMock{
		UserHomeDirFunc: func() (string, error) { return home, nil },
		OpenFileFunc:    os.OpenFile,
	}

	configPath := PathFor(osProxy, xcelerateConfigFileName)
	require.NoError(t, os.MkdirAll(filepath.Dir(configPath), 0o755))
	body, err := json.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(configPath, body, 0o600))

	return osProxy
}

func TestOverrideFromExistingConfig_ReturnsConfigAsRead(t *testing.T) {
	home := t.TempDir()
	wrapperPath := filepath.Join(paths.FromHome(home).XcelerateBinDir(), "xcodebuild")
	osProxy := osProxyWithConfig(t, home, Config{PushEnabled: true, OriginalXcodebuildPath: wrapperPath})

	var params Params
	previous := overrideActivateXcodeParamsFromExistingConfig(
		log.NewLogger(), osProxy, &params, utils.DefaultDecoderFactory{}, map[string]string{})

	assert.True(t, previous.PushEnabled)
	assert.Equal(t, wrapperPath, previous.OriginalXcodebuildPath, "must return what the proxy started with, not the sanitised path")
	assert.Empty(t, params.XcodePathOverride)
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
