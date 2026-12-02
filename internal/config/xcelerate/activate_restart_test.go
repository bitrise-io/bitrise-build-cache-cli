//go:build unit

package xcelerate

import (
	"bytes"
	"errors"
	"testing"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/assert"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/utils"
	utilsMocks "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/utils/mocks"
)

func fakeProxyStopSeams(t *testing.T, running bool, stopErr error) *int {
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

func TestStopProxyOnConfigDelta(t *testing.T) {
	base := Config{
		PushEnabled:                     true,
		BuildCacheEndpoint:              "grpcs://a",
		RemoteCacheCompression:          true,
		RemoteCacheCompressionThreshold: 1024,
		ProxySocketPath:                 "/tmp/a.sock",
		OriginalXcodebuildPath:          "/usr/bin/xcodebuild",
	}
	with := func(mutate func(*Config)) Config {
		c := base
		mutate(&c)

		return c
	}

	tests := []struct {
		name      string
		previous  Config
		next      Config
		running   bool
		wantStops int
	}{
		{"push flip stops live proxy", base, with(func(c *Config) { c.PushEnabled = false }), true, 1},
		{"wrapperless flip stops live proxy", base, with(func(c *Config) { c.WrapperlessPipelineEnabled = true }), true, 1},
		{"endpoint change stops live proxy", base, with(func(c *Config) { c.BuildCacheEndpoint = "grpcs://b" }), true, 1},
		{"compression change stops live proxy", base, with(func(c *Config) { c.RemoteCacheCompression = false }), true, 1},
		{"compression threshold change stops live proxy", base, with(func(c *Config) { c.RemoteCacheCompressionThreshold = 2048 }), true, 1},
		{"debug flip stops live proxy", base, with(func(c *Config) { c.DebugLogging = true }), true, 1},
		{"socket path change stops live proxy", base, with(func(c *Config) { c.ProxySocketPath = "/tmp/b.sock" }), true, 1},
		{"xcode path change stops live proxy", base, with(func(c *Config) { c.OriginalXcodebuildPath = "/Applications/Xcode-27.app/Contents/Developer/usr/bin/xcodebuild" }), true, 1},
		{"non-startup field change is ignored", base, with(func(c *Config) { c.XcodebuildTimestamps = true }), true, 0},
		{"no delta leaves proxy alone", base, base, true, 0},
		{"delta without a live proxy is a no-op", Config{}, base, false, 0},
		{"unreadable previous config stops live proxy", Config{}, base, true, 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stopCalls := fakeProxyStopSeams(t, tt.running, nil)

			stopProxyOnConfigDelta(log.NewLogger(), &utilsMocks.OsProxyMock{}, tt.previous, tt.next)

			assert.Equal(t, tt.wantStops, *stopCalls)
		})
	}
}

func TestStopProxyOnConfigDelta_StopFailureOnlyWarns(t *testing.T) {
	stopCalls := fakeProxyStopSeams(t, true, errors.New("no usable pid"))

	var out bytes.Buffer
	stopProxyOnConfigDelta(log.NewLogger(log.WithOutput(&out)), &utilsMocks.OsProxyMock{}, Config{PushEnabled: true}, Config{PushEnabled: false})

	assert.Equal(t, 1, *stopCalls)
	assert.Contains(t, out.String(), "xcelerate config changed (cache-push); stopping the proxy so the next build starts it with the new config.")
	assert.Contains(t, out.String(), "Failed to stop the xcelerate proxy for config reload: no usable pid")
}
