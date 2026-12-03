//go:build unit

package reactnative

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const exitAsChildEnv = "REACTNATIVE_EXIT_AS_CHILD"

func TestExitAsChild_DiesByTheSignalThatKilledTheChild(t *testing.T) {
	if os.Getenv(exitAsChildEnv) == "1" {
		code, err := defaultExecFn(os.Environ(), "sh", "-c", "kill -TERM $$")
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			os.Exit(3)
		}
		exitAsChild(exitErr.ProcessState, code)
	}

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$") //nolint:gosec // re-executes this test binary
	cmd.Env = append(os.Environ(), exitAsChildEnv+"=1")

	var exitErr *exec.ExitError
	require.ErrorAs(t, cmd.Run(), &exitErr)
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	require.True(t, ok)
	require.True(t, status.Signaled(), "the wrapper must die by the signal, not exit %d", status.ExitStatus())
	assert.Equal(t, syscall.SIGTERM, status.Signal())
}
