//go:build unit

package xcodeargs

import (
	"context"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	interruptChildEnv = "XCODEARGS_INTERRUPT_CHILD"
	unstartedChildEnv = "XCODEARGS_UNSTARTED_CHILD"
)

// The child process stops the interrupt handler and then signals itself: with
// default handling restored it dies from SIGTERM, otherwise the signal is
// swallowed and it exits 0.
func TestHandleInterrupt_StopRestoresDefaultSignalHandling(t *testing.T) {
	if os.Getenv(interruptChildEnv) == "1" {
		runner := &DefaultRunner{logger: log.NewLogger()}
		stop := runner.handleInterrupt(context.Background(), exec.CommandContext(context.Background(), "true"))
		stop()

		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		time.Sleep(5 * time.Second)
		os.Exit(0)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHandleInterrupt_StopRestoresDefaultSignalHandling$") //nolint:gosec // re-executes this test binary
	cmd.Env = append(os.Environ(), interruptChildEnv+"=1")
	err := cmd.Run()

	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, "the child must not exit cleanly")
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	require.True(t, ok)
	assert.True(t, status.Signaled())
	assert.Equal(t, syscall.SIGTERM, status.Signal())
}

// A signal for a command that never started (xcodebuild failed to launch) must not touch its nil Process.
func TestHandleInterrupt_SignalForUnstartedCommandIsDropped(t *testing.T) {
	if os.Getenv(unstartedChildEnv) == "1" {
		runner := &DefaultRunner{logger: log.NewLogger()}
		stop := runner.handleInterrupt(context.Background(), exec.CommandContext(context.Background(), "true"))

		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		time.Sleep(500 * time.Millisecond)
		stop()
		os.Exit(0)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHandleInterrupt_SignalForUnstartedCommandIsDropped$") //nolint:gosec // re-executes this test binary
	cmd.Env = append(os.Environ(), unstartedChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
}
