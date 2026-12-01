//go:build unit

package xcode

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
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

func capturingDetailsClient(t *testing.T) (*analytics.Client, *[]byte) {
	t.Helper()

	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		zr, err := gzip.NewReader(r.Body)
		if assert.NoError(t, err) {
			body, err = io.ReadAll(zr)
			assert.NoError(t, err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	client, err := analytics.NewClient(srv.URL, nil, bundleTestLogger)
	require.NoError(t, err)

	return client, &body
}

const wiringTestSecret = "AIzaFAKE123"

func secretArgReport() buildanalyzer.Report {
	return buildanalyzer.Report{Tasks: []buildanalyzer.Task{{Args: []string{`-DMAPS_SDK_KEY=@"` + wiringTestSecret + `"`}}}}
}

func assertSecretMasked(t *testing.T, uploader *analyzersidecar.Uploader) {
	t.Helper()

	client, body := capturingDetailsClient(t)
	uploader.Client = client

	uploader.Upload(context.Background(), "inv-1", secretArgReport())

	require.NotEmpty(t, *body)
	assert.False(t, bytes.Contains(*body, []byte(wiringTestSecret)), "declared secret value reached the upload: %s", *body)
}

func TestXcodebuildRunner_resolveAnalyzerSidecar_masksDeclaredSecretValues(t *testing.T) {
	t.Setenv(xcelerate.EnvDetailsUpload, "1")
	t.Setenv("BITRISE_SECRET_ENV_KEY_LIST", "MAPS_SDK_KEY")
	t.Setenv("MAPS_SDK_KEY", wiringTestSecret)
	c := &XcodebuildRunner{Logger: bundleTestLogger, Paths: paths.FromHome(t.TempDir())}

	producer, ok := c.resolveAnalyzerSidecar().(*analyzersidecar.Producer)
	require.True(t, ok)
	require.NotNil(t, producer.Uploader)

	assertSecretMasked(t, producer.Uploader)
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
			producer := newAnalyzerSidecarProducer(paths.FromHome(t.TempDir()), bundleTestLogger, client, nil, func() bool { return tc.gate })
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
