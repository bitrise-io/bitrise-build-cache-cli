//go:build unit

package xcode

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/xcelerate"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/analytics"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/analyzersidecar"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
)

func countingDetailsClient(t *testing.T) (*analytics.Client, *atomic.Int32) {
	t.Helper()

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	client, err := analytics.NewClient(srv.URL, nil, bundleTestLogger)
	require.NoError(t, err)

	return client, &hits
}

func TestNewAnalyzerSidecarProducer_uploadsWhileTheGateIsOn(t *testing.T) {
	cases := map[string]struct {
		gate         bool
		withClient   bool
		wantRequests int32
	}{
		"gate off":            {withClient: true},
		"gate on":             {gate: true, withClient: true, wantRequests: 1},
		"gate on, nil client": {gate: true},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			client, hits := countingDetailsClient(t)
			if !tc.withClient {
				client = nil
			}
			producer := newAnalyzerSidecarProducer(paths.FromHome(t.TempDir()), bundleTestLogger, client, func() bool { return tc.gate })
			if producer.Uploader != nil {
				producer.Uploader.Upload(context.Background(), "inv-1", buildanalyzer.Report{})
			}

			assert.Equal(t, tc.withClient, producer.Uploader != nil)
			assert.Equal(t, tc.wantRequests, hits.Load())
		})
	}
}

func TestXcodebuildRunner_resolveAnalyzerSidecar_gateFollowsConfigOrEnv(t *testing.T) {
	cases := map[string]struct {
		config bool
		env    string
		want   bool
	}{
		"off":     {},
		"config":  {config: true, want: true},
		"env":     {env: "true", want: true},
		"env off": {config: true, env: "false"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Setenv(xcelerate.EnvDetailsUpload, tc.env)
			c := &XcodebuildRunner{
				Config: xcelerate.Config{DetailsUploadEnabled: tc.config},
				Logger: bundleTestLogger,
				Paths:  paths.FromHome(t.TempDir()),
			}

			producer, ok := c.resolveAnalyzerSidecar().(*analyzersidecar.Producer)
			require.True(t, ok)
			require.NotNil(t, producer.Uploader)

			assert.Equal(t, tc.want, producer.Uploader.Enabled())
		})
	}
}
