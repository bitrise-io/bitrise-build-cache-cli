//go:build unit

package xcelerate

import (
	"bytes"
	"errors"
	"os"
	"testing"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/assert"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/utils"
	utilsMocks "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/utils/mocks"
)

func fakeProxyRestartSeams(t *testing.T, running bool, stopErr error) *int {
	t.Helper()

	var stopCalls int
	prevRunning, prevStop := proxyRunningFn, stopProxyFn
	proxyRunningFn = func(utils.OsProxy) bool { return running }
	stopProxyFn = func(log.Logger, utils.OsProxy) error {
		stopCalls++

		return stopErr
	}
	t.Cleanup(func() { proxyRunningFn, stopProxyFn = prevRunning, prevStop })

	return &stopCalls
}

func TestRestartProxyOnConfigDelta(t *testing.T) {
	base := Config{
		PushEnabled:                     true,
		BuildCacheEndpoint:              "grpcs://a",
		RemoteCacheCompression:          true,
		RemoteCacheCompressionThreshold: 1024,
		ProxySocketPath:                 "/tmp/a.sock",
	}
	with := func(mutate func(*Config)) Config {
		c := base
		mutate(&c)

		return c
	}

	tests := []struct {
		name      string
		previous  *Config
		next      Config
		running   bool
		wantStops int
	}{
		{"push flip stops live proxy", &base, with(func(c *Config) { c.PushEnabled = false }), true, 1},
		{"wrapperless flip stops live proxy", &base, with(func(c *Config) { c.WrapperlessPipelineEnabled = true }), true, 1},
		{"endpoint change stops live proxy", &base, with(func(c *Config) { c.BuildCacheEndpoint = "grpcs://b" }), true, 1},
		{"compression change stops live proxy", &base, with(func(c *Config) { c.RemoteCacheCompression = false }), true, 1},
		{"compression threshold change stops live proxy", &base, with(func(c *Config) { c.RemoteCacheCompressionThreshold = 2048 }), true, 1},
		{"debug flip stops live proxy", &base, with(func(c *Config) { c.DebugLogging = true }), true, 1},
		{"socket path change stops live proxy", &base, with(func(c *Config) { c.ProxySocketPath = "/tmp/b.sock" }), true, 1},
		{"non-startup field change is ignored", &base, with(func(c *Config) { c.XcodebuildTimestamps = true }), true, 0},
		{"no delta leaves proxy alone", &base, base, true, 0},
		{"delta without a live proxy is a no-op", &base, with(func(c *Config) { c.PushEnabled = false }), false, 0},
		{"first activation never stops", nil, with(func(c *Config) { c.PushEnabled = false }), true, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stopCalls := fakeProxyRestartSeams(t, tt.running, nil)

			restartProxyOnConfigDelta(log.NewLogger(), &utilsMocks.OsProxyMock{}, tt.previous, tt.next)

			assert.Equal(t, tt.wantStops, *stopCalls)
		})
	}
}

func TestRestartProxyOnConfigDelta_StopFailureOnlyWarns(t *testing.T) {
	stopCalls := fakeProxyRestartSeams(t, true, errors.New("no usable pid"))

	var out bytes.Buffer
	previous := Config{PushEnabled: true}

	assert.NotPanics(t, func() {
		restartProxyOnConfigDelta(log.NewLogger(log.WithOutput(&out)), &utilsMocks.OsProxyMock{}, &previous, Config{PushEnabled: false})
	})

	assert.Equal(t, 1, *stopCalls)
	assert.Contains(t, out.String(), "xcelerate config delta on cache-push; restarting the proxy.")
	assert.Contains(t, out.String(), "Failed to stop the xcelerate proxy for config reload: no usable pid")
}

func TestReadPreviousConfig_NilOnFirstActivation(t *testing.T) {
	home := t.TempDir()
	osProxy := &utilsMocks.OsProxyMock{
		UserHomeDirFunc: func() (string, error) { return home, nil },
		OpenFileFunc:    os.OpenFile,
	}

	assert.Nil(t, readPreviousConfig(osProxy, utils.DefaultDecoderFactory{}, map[string]string{}))
}
