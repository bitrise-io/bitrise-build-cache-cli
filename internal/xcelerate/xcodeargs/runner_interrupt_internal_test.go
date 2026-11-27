//go:build unit

package xcodeargs

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const interruptChildEnv = "XCODEARGS_INTERRUPT_CHILD"

// The child stops the interrupt handler and then signals itself: with default
// handling restored it dies from SIGTERM, otherwise the signal is swallowed and
// it exits 0.
func TestStartWithInterruptForwarding_StopRestoresDefaultSignalHandling(t *testing.T) {
	if os.Getenv(interruptChildEnv) == "1" {
		runner := &DefaultRunner{logger: log.NewLogger()}
		cmd := exec.CommandContext(context.Background(), "true")
		stop, err := runner.startWithInterruptForwarding(context.Background(), cmd)
		if err != nil {
			os.Exit(3)
		}
		_ = cmd.Wait()
		stop()

		terminateSelf()
	}

	requireKilledBySIGTERM(t, runInterruptChild(t))
}

// A failed Start must not leave the signals trapped.
func TestStartWithInterruptForwarding_FailedStartRestoresDefaultSignalHandling(t *testing.T) {
	if os.Getenv(interruptChildEnv) == "1" {
		runner := &DefaultRunner{logger: log.NewLogger()}
		cmd := exec.CommandContext(context.Background(), "/nonexistent/xcodebuild")
		if _, err := runner.startWithInterruptForwarding(context.Background(), cmd); err == nil {
			os.Exit(3)
		}

		terminateSelf()
	}

	requireKilledBySIGTERM(t, runInterruptChild(t))
}

// The child signals itself while forwarding, so a broken trap kills the child, not the test binary.
func TestStartWithInterruptForwarding_ForwardsTheSignalToTheCommand(t *testing.T) {
	if os.Getenv(interruptChildEnv) == "1" {
		runner := &DefaultRunner{logger: log.NewLogger()}
		cmd := exec.CommandContext(context.Background(), "sleep", "30")
		stop, err := runner.startWithInterruptForwarding(context.Background(), cmd)
		if err != nil {
			os.Exit(3)
		}

		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		err = cmd.Wait()
		stop()

		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signal() == syscall.SIGTERM {
				os.Exit(0)
			}
		}
		os.Exit(4)
	}

	require.NoError(t, runInterruptChild(t), "the command must die from the forwarded SIGTERM while the wrapper survives it")
}

// runInterruptChild re-executes the calling test in a child process with interruptChildEnv set.
func runInterruptChild(t *testing.T) error {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$") //nolint:gosec // re-executes this test binary
	cmd.Env = append(os.Environ(), interruptChildEnv+"=1")

	return cmd.Run() //nolint:wrapcheck // asserted by the caller
}

// terminateSelf sends this process SIGTERM and exits 0 if it survives.
func terminateSelf() {
	_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
	time.Sleep(5 * time.Second)
	os.Exit(0)
}

func requireKilledBySIGTERM(t *testing.T, err error) {
	t.Helper()

	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, "the child must not exit cleanly")
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	require.True(t, ok)
	assert.True(t, status.Signaled())
	assert.Equal(t, syscall.SIGTERM, status.Signal())
}
