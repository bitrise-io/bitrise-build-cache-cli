//go:build unit

package reactnative

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeactivator_DryRun_LeavesMarkerUntouched(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	marker := filepath.Join(tmpHome, ".bitrise", "cache", "reactnative", "config.json")
	seed := `{"enabled":true}`
	require.NoError(t, os.MkdirAll(filepath.Dir(marker), 0o755))
	require.NoError(t, os.WriteFile(marker, []byte(seed), 0o644))

	d := NewDeactivator(DeactivatorParams{
		DryRun: true,
		Logger: log.NewLogger(),
	})
	require.NoError(t, d.Deactivate(context.Background()))

	got, err := os.ReadFile(marker) //nolint:gosec // seeded tmp path
	require.NoError(t, err)
	assert.Equal(t, seed, string(got))
}

func seedInstallDirShellRC(t *testing.T) (home, rcContent string) {
	t.Helper()

	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", "/nonexistent-a")
	exportInstallDirToPath("/opt/x/bin", log.NewLogger())

	content, err := os.ReadFile(filepath.Join(home, ".zshrc"))
	require.NoError(t, err)
	require.Contains(t, string(content), "export PATH=/opt/x/bin:$PATH")

	return home, string(content)
}

func TestDeactivator_StripsInstallDirShellRCBlock(t *testing.T) {
	home, _ := seedInstallDirShellRC(t)

	require.NoError(t, NewDeactivator(DeactivatorParams{Logger: log.NewLogger()}).Deactivate(context.Background()))

	for _, rc := range []string{".bashrc", ".zshrc"} {
		content, err := os.ReadFile(filepath.Join(home, rc)) //nolint:gosec // seeded tmp path
		require.NoError(t, err, rc)
		assert.NotContains(t, string(content), installDirShellRCBlockName, rc)
	}
}

func TestDeactivator_DryRun_KeepsInstallDirShellRCBlock(t *testing.T) {
	home, seeded := seedInstallDirShellRC(t)

	require.NoError(t, NewDeactivator(DeactivatorParams{DryRun: true, Logger: log.NewLogger()}).Deactivate(context.Background()))

	content, err := os.ReadFile(filepath.Join(home, ".zshrc")) //nolint:gosec // seeded tmp path
	require.NoError(t, err)
	assert.Equal(t, seeded, string(content))
}
