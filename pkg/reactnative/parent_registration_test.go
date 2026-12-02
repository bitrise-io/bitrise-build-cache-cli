//go:build unit

package reactnative

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
)

func parentRecordPath(home string) string {
	return filepath.Join(paths.FromHome(home).InvocationParentsDir(), strconv.Itoa(os.Getpid())+".json")
}

func TestRunner_RegistersAsParentWhileTheCommandRuns(t *testing.T) {
	cases := map[string]struct {
		exitCode int
		err      error
	}{
		"success":        {0, nil},
		"command fails":  {2, errors.New("exit status 2")},
		"launch failure": {1, errors.New("failed to run: not found")},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			home := activateRNHome(t)
			record := parentRecordPath(home)

			var seen map[string]any
			r := newTestRunner(RunnerParams{ExecFn: func([]string, string, ...string) (int, error) {
				data, err := os.ReadFile(record)
				require.NoError(t, err)
				require.NoError(t, json.Unmarshal(data, &seen))

				return tc.exitCode, tc.err
			}})

			exitCode, err := r.Run(context.Background(), []string{"yarn", "ios"}, "rn-inv", []string{})

			assert.Equal(t, tc.exitCode, exitCode)
			assert.Equal(t, tc.err, err)
			assert.Equal(t, "rn-inv", seen["invocationId"])
			assert.InDelta(t, os.Getpid(), seen["pid"], 0)
			assert.NoFileExists(t, record)
		})
	}
}

func TestRunner_NotActivatedDoesNotRegister(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	r := newTestRunner(RunnerParams{ExecFn: func([]string, string, ...string) (int, error) {
		assert.NoFileExists(t, parentRecordPath(home))

		return 0, nil
	}})

	_, err := r.Run(context.Background(), []string{"yarn", "ios"}, "rn-inv", []string{})

	require.NoError(t, err)
}

func TestUnregisterOnSignal_UnregistersAndReraises(t *testing.T) {
	caught := make(chan os.Signal, 2)
	signal.Notify(caught, syscall.SIGHUP)
	t.Cleanup(func() { signal.Stop(caught) })

	unregistered := make(chan struct{})
	stop := unregisterOnSignal(func() { close(unregistered) })
	t.Cleanup(stop)

	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGHUP))

	select {
	case <-unregistered:
	case <-time.After(5 * time.Second):
		t.Fatal("signal did not unregister")
	}

	for range 2 {
		select {
		case <-caught:
		case <-time.After(5 * time.Second):
			t.Fatal("signal was not re-raised")
		}
	}
}

func TestUnregisterOnSignal_LeavesIgnoredSignalsIgnored(t *testing.T) {
	signal.Ignore(syscall.SIGHUP)
	t.Cleanup(func() {
		// Reset keeps the ignored bit; only Notify clears it.
		restore := make(chan os.Signal, 1)
		signal.Notify(restore, syscall.SIGHUP)
		signal.Stop(restore)
	})

	unregistered := make(chan struct{})
	stop := unregisterOnSignal(func() { close(unregistered) })
	t.Cleanup(stop)

	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGHUP))

	select {
	case <-unregistered:
		t.Fatal("an ignored signal unregistered the parent")
	case <-time.After(200 * time.Millisecond):
	}
}
