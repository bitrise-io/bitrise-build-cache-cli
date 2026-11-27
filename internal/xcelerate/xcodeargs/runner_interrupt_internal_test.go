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

const interruptChildEnv = "XCODEARGS_INTERRUPT_CHILD"

// The child process stops the interrupt handler and then signals itself: with
// default handling restored it dies from SIGTERM, otherwise the signal is
// swallowed and it exits 0.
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

		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		time.Sleep(5 * time.Second)
		os.Exit(0)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStartWithInterruptForwarding_StopRestoresDefaultSignalHandling$") //nolint:gosec // re-executes this test binary
	cmd.Env = append(os.Environ(), interruptChildEnv+"=1")
	err := cmd.Run()

	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, "the child must not exit cleanly")
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	require.True(t, ok)
	assert.True(t, status.Signaled())
	assert.Equal(t, syscall.SIGTERM, status.Signal())
}

func TestStartWithInterruptForwarding_ForwardsTheSignalToTheCommand(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	runner := &DefaultRunner{logger: log.NewLogger()}
	cmd := exec.CommandContext(ctx, "sleep", "30")
	stop, err := runner.startWithInterruptForwarding(ctx, cmd)
	require.NoError(t, err)

	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))
	err = cmd.Wait()
	stop()

	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	require.True(t, ok)
	assert.Equal(t, syscall.SIGTERM, status.Signal(), "the command dies from the forwarded signal, not the timeout kill")
}
