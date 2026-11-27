//go:build unit && darwin

package xcodeargs

import (
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWatchExit_SendsWhenTheProcessExits(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "sleep", "0.3")
	require.NoError(t, cmd.Start())
	started := time.Now()

	exited := watchExit(cmd.Process.Pid)
	require.NoError(t, cmd.Wait())

	exitedAt, ok := <-exited
	require.True(t, ok)
	assert.GreaterOrEqual(t, exitedAt.Sub(started), 250*time.Millisecond)
	assert.False(t, exitedAt.After(time.Now()))
}

func TestWatchExit_ClosesForAnExitedProcess(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "true")
	require.NoError(t, cmd.Run())

	_, ok := <-watchExit(cmd.Process.Pid)
	assert.False(t, ok)
}
