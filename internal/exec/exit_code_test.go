//go:build unit

package exec

import (
	osexec "os/exec"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestShellExitCode(t *testing.T) {
	for script, want := range map[string]int{
		"exit 0":        0,
		"exit 65":       65,
		"kill -TERM $$": 143,
	} {
		t.Run(script, func(t *testing.T) {
			cmd := osexec.CommandContext(t.Context(), "sh", "-c", script) //nolint:gosec // the table's own scripts
			_ = cmd.Run()

			require.NotNil(t, cmd.ProcessState)
			assert.Equal(t, want, ShellExitCode(cmd.ProcessState))
		})
	}
}

func TestExitHelpers_TreatANilProcessStateAsNeverStarted(t *testing.T) {
	assert.Zero(t, TermSignal(nil))
	assert.Equal(t, -1, ShellExitCode(nil))
}

// Killing itself by SIGQUIT would end the test binary with Go's goroutine dump.
func TestDieBy_LeavesSIGQUITToTheCallersExit(t *testing.T) {
	DieBy(syscall.SIGQUIT)
}
