//nolint:maintidx
package gradleconfig

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/bitrise-io/go-utils/v2/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/common"
	commonmocks "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/common/mocks"
	machineconfig "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/machine"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/consts"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/utils"
)

func Test_activateGradleParams(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	prep := func() log.Logger {
		mockLogger := &mocks.Logger{}
		mockLogger.On("Infof", mock.Anything).Return()
		mockLogger.On("Infof", mock.Anything, mock.Anything).Return()
		mockLogger.On("Debugf", mock.Anything).Return()
		mockLogger.On("Debugf", mock.Anything, mock.Anything).Return()
		mockLogger.On("Errorf", mock.Anything).Return()
		mockLogger.On("Errorf", mock.Anything, mock.Anything).Return()
		mockLogger.On("Warnf", mock.Anything).Return()
		mockLogger.On("Warnf", mock.Anything, mock.Anything).Return()

		return mockLogger
	}

	tests := []struct {
		name    string
		debug   bool
		params  ActivateGradleParams
		envVars map[string]string
		want    TemplateInventory
		wantErr string
	}{
		{
			name: "no auth token",
			params: ActivateGradleParams{
				Cache:      CacheParams{Enabled: false},
				Analytics:  AnalyticsParams{Enabled: false},
				TestDistro: TestDistroParams{Enabled: false},
			},
			envVars: map[string]string{},
			wantErr: fmt.Errorf(ErrFmtReadAuthConfig, auth.ErrTokenNotProvided).Error(),
		},
		{
			name: "no workspaceID",
			params: ActivateGradleParams{
				Cache:      CacheParams{Enabled: false},
				Analytics:  AnalyticsParams{Enabled: false},
				TestDistro: TestDistroParams{Enabled: false},
			},
			envVars: map[string]string{
				"BITRISE_BUILD_CACHE_AUTH_TOKEN": "AuthTokenValue",
			},
			wantErr: fmt.Errorf(ErrFmtReadAuthConfig, auth.ErrWorkspaceIDNotProvided).Error(),
		},
		{
			name: "no plugins",
			params: ActivateGradleParams{
				Cache:      CacheParams{Enabled: false},
				Analytics:  AnalyticsParams{Enabled: false},
				TestDistro: TestDistroParams{Enabled: false},
			},
			envVars: map[string]string{
				"BITRISE_BUILD_CACHE_AUTH_TOKEN":   "AuthTokenValue",
				"BITRISE_BUILD_CACHE_WORKSPACE_ID": "WorkspaceIDValue",
			},
			want: TemplateInventory{
				Common: PluginCommonTemplateInventory{
					AuthToken:   "WorkspaceIDValue:AuthTokenValue",
					Version:     consts.GradleCommonPluginDepVersion,
					CLIPath:     "bitrise-build-cache",
					ProjectMode: "always",
				},
				Cache: CacheTemplateInventory{
					Usage: UsageLevelNone,
				},
				Analytics: AnalyticsTemplateInventory{
					Usage: UsageLevelNone,
				},
				TestDistro: TestDistroTemplateInventory{
					Usage: UsageLevelNone,
				},
			},
		},
		{
			name: "dependency only plugins",
			params: ActivateGradleParams{
				Cache: CacheParams{
					Enabled:        false,
					JustDependency: true,
				},
				Analytics: AnalyticsParams{
					Enabled:        false,
					JustDependency: true,
				},
				TestDistro: TestDistroParams{
					Enabled:        false,
					JustDependency: true,
				},
			},
			envVars: map[string]string{
				"BITRISE_BUILD_CACHE_AUTH_TOKEN":   "AuthTokenValue",
				"BITRISE_BUILD_CACHE_WORKSPACE_ID": "WorkspaceIDValue",
			},
			want: TemplateInventory{
				Common: PluginCommonTemplateInventory{
					AuthToken:   "WorkspaceIDValue:AuthTokenValue",
					Version:     consts.GradleCommonPluginDepVersion,
					CLIPath:     "bitrise-build-cache",
					ProjectMode: "always",
				},
				Cache: CacheTemplateInventory{
					Usage:   UsageLevelDependency,
					Version: consts.GradleRemoteBuildCachePluginDepVersion,
				},
				Analytics: AnalyticsTemplateInventory{
					Usage:   UsageLevelDependency,
					Version: consts.GradleAnalyticsPluginDepVersion,
				},
				TestDistro: TestDistroTemplateInventory{
					Usage:   UsageLevelDependency,
					Version: consts.GradleTestDistributionPluginDepVersion,
				},
			},
		},
		{
			name: "activate cache",
			params: ActivateGradleParams{
				Cache: CacheParams{
					Enabled:         true,
					JustDependency:  true, // gets overridden by enable
					ValidationLevel: string(CacheValidationLevelError),
					Endpoint:        "EndpointValue",
					PushEnabled:     true,
				},
				Analytics: AnalyticsParams{
					Enabled: false,
				},
				TestDistro: TestDistroParams{
					Enabled: false,
				},
			},
			envVars: map[string]string{
				"BITRISE_BUILD_CACHE_AUTH_TOKEN":   "AuthTokenValue",
				"BITRISE_BUILD_CACHE_WORKSPACE_ID": "WorkspaceIDValue",
			},
			want: TemplateInventory{
				Common: PluginCommonTemplateInventory{
					AuthToken:   "WorkspaceIDValue:AuthTokenValue",
					Version:     consts.GradleCommonPluginDepVersion,
					CLIPath:     "bitrise-build-cache",
					ProjectMode: "always",
				},
				Cache: CacheTemplateInventory{
					Usage:               UsageLevelEnabled,
					Version:             consts.GradleRemoteBuildCachePluginDepVersion,
					EndpointURLWithPort: "EndpointValue",
					IsPushEnabled:       true,
					ValidationLevel:     string(CacheValidationLevelError),
				},
				Analytics: AnalyticsTemplateInventory{
					Usage: UsageLevelNone,
				},
				TestDistro: TestDistroTemplateInventory{
					Usage: UsageLevelNone,
				},
			},
		},
		{
			name: "cache-push implies cache-enabled",
			params: ActivateGradleParams{
				Cache: CacheParams{
					Enabled:         false,
					PushEnabled:     true,
					ValidationLevel: string(CacheValidationLevelWarning),
					Endpoint:        "EndpointValue",
				},
				Analytics: AnalyticsParams{
					Enabled: false,
				},
				TestDistro: TestDistroParams{
					Enabled: false,
				},
			},
			envVars: map[string]string{
				"BITRISE_BUILD_CACHE_AUTH_TOKEN":   "AuthTokenValue",
				"BITRISE_BUILD_CACHE_WORKSPACE_ID": "WorkspaceIDValue",
			},
			want: TemplateInventory{
				Common: PluginCommonTemplateInventory{
					AuthToken:   "WorkspaceIDValue:AuthTokenValue",
					Version:     consts.GradleCommonPluginDepVersion,
					CLIPath:     "bitrise-build-cache",
					ProjectMode: "always",
				},
				Cache: CacheTemplateInventory{
					Usage:               UsageLevelEnabled,
					Version:             consts.GradleRemoteBuildCachePluginDepVersion,
					EndpointURLWithPort: "EndpointValue",
					IsPushEnabled:       true,
					ValidationLevel:     string(CacheValidationLevelWarning),
				},
				Analytics: AnalyticsTemplateInventory{
					Usage: UsageLevelNone,
				},
				TestDistro: TestDistroTemplateInventory{
					Usage: UsageLevelNone,
				},
			},
		},
		{
			name: "given invalid cache validation level cache activation throws error",
			params: ActivateGradleParams{
				Cache: CacheParams{
					Enabled:         true,
					ValidationLevel: "InvalidLevel",
					Endpoint:        "EndpointValue",
					PushEnabled:     true,
				},
				Analytics: AnalyticsParams{
					Enabled: false,
				},
				TestDistro: TestDistroParams{
					Enabled: false,
				},
			},
			envVars: map[string]string{
				"BITRISE_BUILD_CACHE_AUTH_TOKEN":   "AuthTokenValue",
				"BITRISE_BUILD_CACHE_WORKSPACE_ID": "WorkspaceIDValue",
			},
			wantErr: fmt.Errorf(errFmtCacheConfigCreation, errors.New(errFmtInvalidCacheLevel)).Error(),
		},
		{
			name: "activate analytics",
			params: ActivateGradleParams{
				Cache: CacheParams{
					Enabled: false,
				},
				Analytics: AnalyticsParams{
					Enabled:        true,
					JustDependency: true, // gets overridden by enable
				},
				TestDistro: TestDistroParams{
					Enabled: false,
				},
			},
			envVars: map[string]string{
				"BITRISE_BUILD_CACHE_AUTH_TOKEN":   "AuthTokenValue",
				"BITRISE_BUILD_CACHE_WORKSPACE_ID": "WorkspaceIDValue",
			},
			want: TemplateInventory{
				Common: PluginCommonTemplateInventory{
					AuthToken:   "WorkspaceIDValue:AuthTokenValue",
					Version:     consts.GradleCommonPluginDepVersion,
					CLIPath:     "bitrise-build-cache",
					ProjectMode: "always",
				},
				Cache: CacheTemplateInventory{
					Usage: UsageLevelNone,
				},
				Analytics: AnalyticsTemplateInventory{
					Usage:        UsageLevelEnabled,
					Version:      consts.GradleAnalyticsPluginDepVersion,
					Endpoint:     consts.GradleAnalyticsEndpoint,
					Port:         consts.GradleAnalyticsPort,
					HTTPEndpoint: consts.GradleAnalyticsHTTPEndpoint,
					GRPCEndpoint: consts.GradleAnalyticsGRPCEndpoint,
				},
				TestDistro: TestDistroTemplateInventory{
					Usage: UsageLevelNone,
				},
			},
		},
		{
			name: "activate test distro",
			params: ActivateGradleParams{
				Cache: CacheParams{
					Enabled: false,
				},
				Analytics: AnalyticsParams{
					Enabled: false,
				},
				TestDistro: TestDistroParams{
					Enabled:        true,
					JustDependency: true, // gets overridden by enable
					ShardSize:      25,
					PoolName:       "pool-a",
				},
			},
			envVars: map[string]string{
				"BITRISE_BUILD_CACHE_AUTH_TOKEN":   "AuthTokenValue",
				"BITRISE_BUILD_CACHE_WORKSPACE_ID": "WorkspaceIDValue",
				"BITRISE_IO":                       "true",
				"BITRISE_BUILD_SLUG":               "BuildSlugValue",
				"BITRISE_APP_SLUG":                 "AppSlugValue",
			},
			want: TemplateInventory{
				Common: PluginCommonTemplateInventory{
					AuthToken:   "WorkspaceIDValue:AuthTokenValue",
					AppSlug:     "AppSlugValue",
					CIProvider:  "bitrise",
					Version:     consts.GradleCommonPluginDepVersion,
					CLIPath:     "bitrise-build-cache",
					ProjectMode: "always",
				},
				Cache: CacheTemplateInventory{
					Usage: UsageLevelNone,
				},
				Analytics: AnalyticsTemplateInventory{
					Usage: UsageLevelNone,
				},
				TestDistro: TestDistroTemplateInventory{
					Usage:      UsageLevelEnabled,
					Version:    consts.GradleTestDistributionPluginDepVersion,
					Endpoint:   consts.GradleTestDistributionEndpoint,
					KvEndpoint: consts.GradleTestDistributionKvEndpoint,
					Port:       consts.GradleTestDistributionPort,
					LogLevel:   "warning",
					ShardSize:  25,
					PoolName:   "pool-a",
				},
			},
		},
		{
			name: "test distro enabled without pool name errors",
			params: ActivateGradleParams{
				Cache:     CacheParams{Enabled: false},
				Analytics: AnalyticsParams{Enabled: false},
				TestDistro: TestDistroParams{
					Enabled: true,
				},
			},
			envVars: map[string]string{
				"BITRISE_BUILD_CACHE_AUTH_TOKEN":   "AuthTokenValue",
				"BITRISE_BUILD_CACHE_WORKSPACE_ID": "WorkspaceIDValue",
				"BITRISE_IO":                       "true",
				"BITRISE_BUILD_SLUG":               "BuildSlugValue",
				"BITRISE_APP_SLUG":                 "AppSlugValue",
			},
			wantErr: fmt.Errorf(errFmtTestDistroConfigCreation, errors.New(errFmtTestDistroPoolName)).Error(),
		},
		{
			name: "test distro enabled with blank pool name errors",
			params: ActivateGradleParams{
				Cache:     CacheParams{Enabled: false},
				Analytics: AnalyticsParams{Enabled: false},
				TestDistro: TestDistroParams{
					Enabled:  true,
					PoolName: "   ",
				},
			},
			envVars: map[string]string{
				"BITRISE_BUILD_CACHE_AUTH_TOKEN":   "AuthTokenValue",
				"BITRISE_BUILD_CACHE_WORKSPACE_ID": "WorkspaceIDValue",
				"BITRISE_IO":                       "true",
				"BITRISE_BUILD_SLUG":               "BuildSlugValue",
				"BITRISE_APP_SLUG":                 "AppSlugValue",
			},
			wantErr: fmt.Errorf(errFmtTestDistroConfigCreation, errors.New(errFmtTestDistroPoolName)).Error(),
		},
		{
			name: "test distro pool name is trimmed before rendering",
			params: ActivateGradleParams{
				Cache:     CacheParams{Enabled: false},
				Analytics: AnalyticsParams{Enabled: false},
				TestDistro: TestDistroParams{
					Enabled:   true,
					ShardSize: 25,
					PoolName:  "  pool-a  ",
				},
			},
			envVars: map[string]string{
				"BITRISE_BUILD_CACHE_AUTH_TOKEN":   "AuthTokenValue",
				"BITRISE_BUILD_CACHE_WORKSPACE_ID": "WorkspaceIDValue",
				"BITRISE_IO":                       "true",
				"BITRISE_BUILD_SLUG":               "BuildSlugValue",
				"BITRISE_APP_SLUG":                 "AppSlugValue",
			},
			want: TemplateInventory{
				Common: PluginCommonTemplateInventory{
					AuthToken:   "WorkspaceIDValue:AuthTokenValue",
					AppSlug:     "AppSlugValue",
					CIProvider:  "bitrise",
					Version:     consts.GradleCommonPluginDepVersion,
					CLIPath:     "bitrise-build-cache",
					ProjectMode: "always",
				},
				Cache: CacheTemplateInventory{
					Usage: UsageLevelNone,
				},
				Analytics: AnalyticsTemplateInventory{
					Usage: UsageLevelNone,
				},
				TestDistro: TestDistroTemplateInventory{
					Usage:      UsageLevelEnabled,
					Version:    consts.GradleTestDistributionPluginDepVersion,
					Endpoint:   consts.GradleTestDistributionEndpoint,
					KvEndpoint: consts.GradleTestDistributionKvEndpoint,
					Port:       consts.GradleTestDistributionPort,
					LogLevel:   "warning",
					ShardSize:  25,
					PoolName:   "pool-a",
				},
			},
		},
		{
			name:  "activate plugins with debug mode",
			debug: true,
			params: ActivateGradleParams{
				Cache: CacheParams{
					Enabled: false,
				},
				Analytics: AnalyticsParams{
					Enabled: false,
				},
				TestDistro: TestDistroParams{
					Enabled:        true,
					JustDependency: true, // gets overridden by enable
					PoolName:       "pool-b",
				},
			},
			envVars: map[string]string{
				"BITRISE_BUILD_CACHE_AUTH_TOKEN":   "AuthTokenValue",
				"BITRISE_BUILD_CACHE_WORKSPACE_ID": "WorkspaceIDValue",
				"BITRISE_IO":                       "true",
				"BITRISE_BUILD_SLUG":               "BuildSlugValue",
				"BITRISE_APP_SLUG":                 "AppSlugValue",
			},
			want: TemplateInventory{
				Common: PluginCommonTemplateInventory{
					AuthToken:   "WorkspaceIDValue:AuthTokenValue",
					Debug:       true,
					AppSlug:     "AppSlugValue",
					CIProvider:  "bitrise",
					Version:     consts.GradleCommonPluginDepVersion,
					CLIPath:     "bitrise-build-cache",
					ProjectMode: "always",
				},
				Cache: CacheTemplateInventory{
					Usage: UsageLevelNone,
				},
				Analytics: AnalyticsTemplateInventory{
					Usage: UsageLevelNone,
				},
				TestDistro: TestDistroTemplateInventory{
					Usage:      UsageLevelEnabled,
					Version:    consts.GradleTestDistributionPluginDepVersion,
					Endpoint:   consts.GradleTestDistributionEndpoint,
					KvEndpoint: consts.GradleTestDistributionKvEndpoint,
					Port:       consts.GradleTestDistributionPort,
					LogLevel:   "debug",
					PoolName:   "pool-b",
				},
			},
		},
	}
	for _, tt := range tests { //nolint:varnamelen
		t.Run(tt.name, func(t *testing.T) {
			mockLogger := prep()
			got, err := tt.params.TemplateInventory(context.Background(), mockLogger, tt.envVars, tt.debug, nil, utils.DefaultOsProxy{})
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func Test_TemplateInventory_BenchmarkPhase(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	prep := func() log.Logger {
		mockLogger := &mocks.Logger{}
		mockLogger.On("Infof", mock.Anything).Return()
		mockLogger.On("Infof", mock.Anything, mock.Anything).Return()
		mockLogger.On("Infof", mock.Anything, mock.Anything, mock.Anything).Return()
		mockLogger.On("Debugf", mock.Anything).Return()
		mockLogger.On("Debugf", mock.Anything, mock.Anything).Return()
		mockLogger.On("Debugf", mock.Anything, mock.Anything, mock.Anything).Return()
		mockLogger.On("Debugf", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
		mockLogger.On("Errorf", mock.Anything).Return()
		mockLogger.On("Errorf", mock.Anything, mock.Anything).Return()
		mockLogger.On("Warnf", mock.Anything).Return()
		mockLogger.On("Warnf", mock.Anything, mock.Anything).Return()

		return mockLogger
	}

	t.Run("benchmark provider is called on CI and baseline disables cache", func(t *testing.T) {
		logger := prep()
		envs := map[string]string{
			"BITRISE_BUILD_CACHE_AUTH_TOKEN":   "auth-token",
			"BITRISE_BUILD_CACHE_WORKSPACE_ID": "workspace-id",
			"BITRISE_IO":                       "true",
			"BITRISE_BUILD_SLUG":               "build-slug",
			"BITRISE_APP_SLUG":                 "app-slug",
			"BITRISE_TRIGGERED_WORKFLOW_ID":    "primary",
		}

		mockProvider := &commonmocks.BenchmarkPhaseProviderMock{
			GetBenchmarkPhaseFunc: func(buildTool string, _ common.CacheConfigMetadata) (string, error) {
				assert.Equal(t, common.BuildToolGradle, buildTool)

				return common.BenchmarkPhaseBaseline, nil
			},
		}

		params := ActivateGradleParams{
			Cache:     CacheParams{Enabled: true, PushEnabled: true},
			Analytics: AnalyticsParams{Enabled: false},
		}

		inv, err := params.TemplateInventory(context.Background(), logger, envs, false, mockProvider, utils.DefaultOsProxy{})
		require.NoError(t, err)

		assert.Len(t, mockProvider.GetBenchmarkPhaseCalls(), 1)
		// Baseline disables cache
		assert.Equal(t, UsageLevelNone, inv.Cache.Usage)
	})

	t.Run("benchmark provider is not called when CI provider is empty", func(t *testing.T) {
		logger := prep()
		envs := map[string]string{
			"BITRISE_BUILD_CACHE_AUTH_TOKEN":   "auth-token",
			"BITRISE_BUILD_CACHE_WORKSPACE_ID": "workspace-id",
		}

		mockProvider := &commonmocks.BenchmarkPhaseProviderMock{
			GetBenchmarkPhaseFunc: func(_ string, _ common.CacheConfigMetadata) (string, error) {
				return common.BenchmarkPhaseBaseline, nil
			},
		}

		params := DefaultActivateGradleParams()

		_, err := params.TemplateInventory(context.Background(), logger, envs, false, mockProvider, utils.DefaultOsProxy{})
		require.NoError(t, err)

		assert.Empty(t, mockProvider.GetBenchmarkPhaseCalls())
	})
}

func Test_TemplateInventory_ReadsStoredOptInMode(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	mockLogger := &mocks.Logger{}
	mockLogger.On("Infof", mock.Anything).Return()
	mockLogger.On("Infof", mock.Anything, mock.Anything).Return()
	mockLogger.On("Debugf", mock.Anything).Return()
	mockLogger.On("Debugf", mock.Anything, mock.Anything).Return()
	mockLogger.On("Warnf", mock.Anything).Return()
	mockLogger.On("Warnf", mock.Anything, mock.Anything).Return()

	osProxy := utils.DefaultOsProxy{}
	p, err := paths.Default()
	require.NoError(t, err)
	require.NoError(t, machineconfig.Write(machineconfig.Config{ProjectMode: machineconfig.ModeOptIn}, osProxy, p))

	params := ActivateGradleParams{
		Cache:      CacheParams{Enabled: false},
		Analytics:  AnalyticsParams{Enabled: false},
		TestDistro: TestDistroParams{Enabled: false},
	}
	envs := map[string]string{
		"BITRISE_BUILD_CACHE_AUTH_TOKEN":   "AuthTokenValue",
		"BITRISE_BUILD_CACHE_WORKSPACE_ID": "WorkspaceIDValue",
	}

	inv, err := params.TemplateInventory(context.Background(), mockLogger, envs, false, nil, osProxy)
	require.NoError(t, err)
	assert.Equal(t, "opt-in", inv.Common.ProjectMode)
}

func Test_TemplateInventory_OptedOutDowngradesAnalyticsToNone(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Chdir(tempHome)

	mockLogger := &mocks.Logger{}
	mockLogger.On("Infof", mock.Anything).Return()
	mockLogger.On("Infof", mock.Anything, mock.Anything).Return()
	mockLogger.On("Debugf", mock.Anything).Return()
	mockLogger.On("Debugf", mock.Anything, mock.Anything).Return()
	mockLogger.On("Warnf", mock.Anything).Return()
	mockLogger.On("Warnf", mock.Anything, mock.Anything).Return()

	osProxy := utils.DefaultOsProxy{}
	p, err := paths.Default()
	require.NoError(t, err)
	require.NoError(t, machineconfig.Write(machineconfig.Config{ProjectMode: machineconfig.ModeOptIn}, osProxy, p))

	params := ActivateGradleParams{
		Cache:      CacheParams{Enabled: false},
		Analytics:  AnalyticsParams{Enabled: true},
		TestDistro: TestDistroParams{Enabled: false},
	}
	envs := map[string]string{
		"BITRISE_BUILD_CACHE_AUTH_TOKEN":   "AuthTokenValue",
		"BITRISE_BUILD_CACHE_WORKSPACE_ID": "WorkspaceIDValue",
	}

	inv, err := params.TemplateInventory(context.Background(), mockLogger, envs, false, nil, osProxy)
	require.NoError(t, err)
	assert.Equal(t, UsageLevelNone, inv.Analytics.Usage)
}

func Test_TemplateInventory_AnalyticsFollowsTheServicesDomain(t *testing.T) {
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Chdir(tempHome)

	mockLogger := &mocks.Logger{}
	mockLogger.On("Infof", mock.Anything).Return()
	mockLogger.On("Infof", mock.Anything, mock.Anything).Return()
	mockLogger.On("Debugf", mock.Anything).Return()
	mockLogger.On("Debugf", mock.Anything, mock.Anything).Return()
	mockLogger.On("Warnf", mock.Anything).Return()
	mockLogger.On("Warnf", mock.Anything, mock.Anything).Return()

	params := ActivateGradleParams{
		Cache:      CacheParams{Enabled: false},
		Analytics:  AnalyticsParams{Enabled: true},
		TestDistro: TestDistroParams{Enabled: false},
	}
	envs := map[string]string{
		"BITRISE_BUILD_CACHE_AUTH_TOKEN":   "AuthTokenValue",
		"BITRISE_BUILD_CACHE_WORKSPACE_ID": "WorkspaceIDValue",
		consts.EnvServicesDomain:           "bitrise.dev",
	}

	inv, err := params.TemplateInventory(context.Background(), mockLogger, envs, false, nil, utils.DefaultOsProxy{})
	require.NoError(t, err)
	assert.Equal(t, "gradle-analytics.services.bitrise.dev", inv.Analytics.Endpoint)
	assert.Equal(t, "https://gradle-sink.services.bitrise.dev", inv.Analytics.HTTPEndpoint)
	assert.Equal(t, "grpcs://gradle-analytics.services.bitrise.dev:444", inv.Analytics.GRPCEndpoint)

	script, err := inv.GenerateInitGradle(GradleTemplateProxy())
	require.NoError(t, err)
	assert.Contains(t, script, `endpoint.set("gradle-analytics.services.bitrise.dev:`)
	assert.Contains(t, script, `httpEndpoint.set("https://gradle-sink.services.bitrise.dev")`)
	assert.Contains(t, script, `grpcEndpoint.set("grpcs://gradle-analytics.services.bitrise.dev:444")`)
	assert.NotContains(t, script, "services.bitrise.io")
}

func analyticsTestEnvs(t *testing.T) map[string]string {
	t.Helper()

	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Chdir(tempHome)

	return map[string]string{
		"BITRISE_BUILD_CACHE_AUTH_TOKEN":   "AuthTokenValue",
		"BITRISE_BUILD_CACHE_WORKSPACE_ID": "WorkspaceIDValue",
	}
}

func Test_TemplateInventory_AnalyticsEndpointsFromParams(t *testing.T) {
	envs := analyticsTestEnvs(t)
	envs[consts.EnvServicesDomain] = "bitrise.dev"

	params := ActivateGradleParams{
		Analytics: AnalyticsParams{
			Enabled:      true,
			Endpoint:     "gradle-sink:5050",
			HTTPEndpoint: "http://gradle-sink:5051",
			GRPCEndpoint: "grpc://gradle-sink:5052",
		},
	}
	inv, err := params.TemplateInventory(context.Background(), newSilentGradleTestLogger(), envs, false, nil, utils.DefaultOsProxy{})
	require.NoError(t, err)
	assert.Equal(t, AnalyticsTemplateInventory{
		Usage:        UsageLevelEnabled,
		Version:      consts.GradleAnalyticsPluginDepVersion,
		Endpoint:     "gradle-sink",
		Port:         5050,
		HTTPEndpoint: "http://gradle-sink:5051",
		GRPCEndpoint: "grpc://gradle-sink:5052",
	}, inv.Analytics)

	script, err := inv.GenerateInitGradle(GradleTemplateProxy())
	require.NoError(t, err)
	assert.Contains(t, script, `endpoint.set("gradle-sink:5050")`)
	assert.Contains(t, script, `httpEndpoint.set("http://gradle-sink:5051")`)
	assert.Contains(t, script, `grpcEndpoint.set("grpc://gradle-sink:5052")`)
	assert.NotContains(t, script, "gradle-analytics.services")
}

func Test_TemplateInventory_AnalyticsEndpointKeepsTheOtherDefaults(t *testing.T) {
	envs := analyticsTestEnvs(t)

	params := ActivateGradleParams{Analytics: AnalyticsParams{Enabled: true, Endpoint: "gradle-sink:5050"}}

	inv, err := params.TemplateInventory(context.Background(), newSilentGradleTestLogger(), envs, false, nil, utils.DefaultOsProxy{})
	require.NoError(t, err)
	assert.Equal(t, "gradle-sink", inv.Analytics.Endpoint)
	assert.Equal(t, 5050, inv.Analytics.Port)
	assert.Equal(t, consts.GradleAnalyticsHTTPEndpoint, inv.Analytics.HTTPEndpoint)
	assert.Equal(t, consts.GradleAnalyticsGRPCEndpoint, inv.Analytics.GRPCEndpoint)
}

func Test_TemplateInventory_AnalyticsHTTPEndpointKeepsTheOtherDefaults(t *testing.T) {
	envs := analyticsTestEnvs(t)

	params := ActivateGradleParams{Analytics: AnalyticsParams{Enabled: true, HTTPEndpoint: " http://gradle-sink:8080/ "}}

	inv, err := params.TemplateInventory(context.Background(), newSilentGradleTestLogger(), envs, false, nil, utils.DefaultOsProxy{})
	require.NoError(t, err)
	assert.Equal(t, consts.GradleAnalyticsEndpoint, inv.Analytics.Endpoint)
	assert.Equal(t, consts.GradleAnalyticsPort, inv.Analytics.Port)
	assert.Equal(t, "http://gradle-sink:8080", inv.Analytics.HTTPEndpoint)
	assert.Equal(t, consts.GradleAnalyticsGRPCEndpoint, inv.Analytics.GRPCEndpoint)
}

func Test_TemplateInventory_AcceptsAnAnalyticsGRPCEndpoint(t *testing.T) {
	for name, endpoint := range map[string]string{
		"without a scheme":           "gradle-sink:50051",
		"with an absolute host name": "grpc://gradle-sink.local.:50051",
		"with an IPv4 address":       "grpcs://10.0.0.1:443",
		"with an IPv6 address":       "grpc://[::1]:50051",
		"with a digit-led host":      "grpc://3proxy:50051",
	} {
		t.Run(name, func(t *testing.T) {
			envs := analyticsTestEnvs(t)

			params := ActivateGradleParams{Analytics: AnalyticsParams{Enabled: true, GRPCEndpoint: endpoint}}
			inv, err := params.TemplateInventory(context.Background(), newSilentGradleTestLogger(), envs, false, nil, utils.DefaultOsProxy{})
			require.NoError(t, err)
			assert.Equal(t, endpoint, inv.Analytics.GRPCEndpoint)
		})
	}
}

func Test_AnalyticsTemplateInventory_RejectsAnInvalidEndpointWhenOptedOut(t *testing.T) {
	params := ActivateGradleParams{Analytics: AnalyticsParams{Enabled: true, GRPCEndpoint: "https://gradle-sink:50051"}}

	_, err := params.analyticsTemplateInventory(newSilentGradleTestLogger(), true, analyticsTestEnvs(t))
	require.ErrorContains(t, err, "analytics gRPC endpoint")
}

func Test_TemplateInventory_RejectsAnInvalidAnalyticsEndpoint(t *testing.T) {
	for name, tc := range map[string]struct {
		analytics AnalyticsParams
		wantErr   string
	}{
		"endpoint without a port":                           {analytics: AnalyticsParams{Enabled: true, Endpoint: "gradle-sink"}, wantErr: "analytics endpoint"},
		"endpoint with a named port":                        {analytics: AnalyticsParams{Enabled: true, Endpoint: "gradle-sink:http"}, wantErr: "analytics endpoint"},
		"endpoint with port 0":                              {analytics: AnalyticsParams{Enabled: true, Endpoint: "gradle-sink:0"}, wantErr: "analytics endpoint"},
		"endpoint with port 65536":                          {analytics: AnalyticsParams{Enabled: true, Endpoint: "gradle-sink:65536"}, wantErr: "analytics endpoint"},
		"endpoint without a host":                           {analytics: AnalyticsParams{Enabled: true, Endpoint: ":5050"}, wantErr: "analytics endpoint"},
		"endpoint with an IPv6 host":                        {analytics: AnalyticsParams{Enabled: true, Endpoint: "[::1]:6668"}, wantErr: "analytics endpoint"},
		"endpoint with a quote":                             {analytics: AnalyticsParams{Enabled: true, Endpoint: `gradle"sink:5050`}, wantErr: "analytics endpoint"},
		"HTTP endpoint with a gRPC URL":                     {analytics: AnalyticsParams{Enabled: true, HTTPEndpoint: "grpc://gradle-sink:8080"}, wantErr: "analytics HTTP endpoint"},
		"HTTP endpoint without a host":                      {analytics: AnalyticsParams{Enabled: true, HTTPEndpoint: "http:///invocations"}, wantErr: "analytics HTTP endpoint"},
		"HTTP endpoint with only a port":                    {analytics: AnalyticsParams{Enabled: true, HTTPEndpoint: "http://:8080"}, wantErr: "analytics HTTP endpoint"},
		"HTTP endpoint with an empty port":                  {analytics: AnalyticsParams{Enabled: true, HTTPEndpoint: "http://gradle-sink:"}, wantErr: "analytics HTTP endpoint"},
		"HTTP endpoint of only slashes":                     {analytics: AnalyticsParams{Enabled: true, HTTPEndpoint: "//"}, wantErr: "analytics HTTP endpoint"},
		"HTTP endpoint with credentials":                    {analytics: AnalyticsParams{Enabled: true, HTTPEndpoint: "http://user:secret@gradle-sink:8080"}, wantErr: "analytics HTTP endpoint"},
		"gRPC endpoint without a host":                      {analytics: AnalyticsParams{Enabled: true, GRPCEndpoint: "grpc://:50051"}, wantErr: "analytics gRPC endpoint"},
		"gRPC endpoint with credentials and an HTTP scheme": {analytics: AnalyticsParams{Enabled: true, GRPCEndpoint: "https://user:secret@gradle-sink:50051"}, wantErr: "analytics gRPC endpoint"},
		"HTTP endpoint with credentials and a bad escape":   {analytics: AnalyticsParams{Enabled: true, HTTPEndpoint: "http://user:secret@gradle-sink:8080/%zz"}, wantErr: "analytics HTTP endpoint"},
		"endpoint with a token before the host":             {analytics: AnalyticsParams{Enabled: true, Endpoint: "secret@gradle-sink:5050"}, wantErr: "analytics endpoint"},
		"HTTP endpoint with credentials and a quote":        {analytics: AnalyticsParams{Enabled: true, HTTPEndpoint: `http://user:secret@gradle-sink:8080/"x`}, wantErr: "analytics HTTP endpoint"},
		"endpoint with credentials":                         {analytics: AnalyticsParams{Enabled: true, Endpoint: "user:secret@gradle-sink:5050"}, wantErr: "analytics endpoint"},
		"gRPC endpoint with credentials":                    {analytics: AnalyticsParams{Enabled: true, GRPCEndpoint: "grpc://user:secret@gradle-sink:50051"}, wantErr: "analytics gRPC endpoint"},
		"HTTP endpoint with a dollar":                       {analytics: AnalyticsParams{Enabled: true, HTTPEndpoint: "http://gradle-sink:8080/${x}"}, wantErr: "analytics HTTP endpoint"},
		"gRPC endpoint with an HTTP URL":                    {analytics: AnalyticsParams{Enabled: true, GRPCEndpoint: "https://gradle-sink:50051"}, wantErr: "analytics gRPC endpoint"},
		"gRPC endpoint without a port":                      {analytics: AnalyticsParams{Enabled: true, GRPCEndpoint: "grpc://gradle-sink"}, wantErr: "analytics gRPC endpoint"},
		"gRPC endpoint with a backslash":                    {analytics: AnalyticsParams{Enabled: true, GRPCEndpoint: `grpc://gradle-sink:50051/a\b`}, wantErr: "analytics gRPC endpoint"},
		"HTTP endpoint with a query":                        {analytics: AnalyticsParams{Enabled: true, HTTPEndpoint: "http://gradle-sink:8080?x=1"}, wantErr: "analytics HTTP endpoint"},
		"HTTP endpoint with a fragment":                     {analytics: AnalyticsParams{Enabled: true, HTTPEndpoint: "http://gradle-sink:8080#f"}, wantErr: "analytics HTTP endpoint"},
		"HTTP endpoint with port 99999":                     {analytics: AnalyticsParams{Enabled: true, HTTPEndpoint: "http://gradle-sink:99999"}, wantErr: "analytics HTTP endpoint"},
		"endpoint with a slash":                             {analytics: AnalyticsParams{Enabled: true, Endpoint: "sink/x:5050"}, wantErr: "analytics endpoint"},
		"endpoint with analytics off":                       {analytics: AnalyticsParams{Endpoint: "gradle-sink"}, wantErr: "analytics endpoint"},
		"gRPC endpoint with analytics dep only":             {analytics: AnalyticsParams{JustDependency: true, GRPCEndpoint: "http://gradle-sink:50051"}, wantErr: "analytics gRPC endpoint"},
	} {
		t.Run(name, func(t *testing.T) {
			envs := analyticsTestEnvs(t)

			params := ActivateGradleParams{Analytics: tc.analytics}
			_, err := params.TemplateInventory(context.Background(), newSilentGradleTestLogger(), envs, false, nil, utils.DefaultOsProxy{})
			require.ErrorContains(t, err, tc.wantErr)
			assert.NotContains(t, err.Error(), "secret")
		})
	}
}
