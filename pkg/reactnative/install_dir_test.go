//go:build unit

package reactnative

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupGitHubEnv(t *testing.T, path string) string {
	t.Helper()

	t.Setenv("PATH", path)
	githubEnv := filepath.Join(t.TempDir(), "github_env")
	t.Setenv("GITHUB_ENV", githubEnv)

	return githubEnv
}

func TestExportInstallDirToPath_PrependsDir(t *testing.T) {
	githubEnv := setupGitHubEnv(t, "/nonexistent-a:/nonexistent-b")
	dir := filepath.Join(t.TempDir(), ".local", "bin")

	exportInstallDirToPath(dir, log.NewLogger())

	want := dir + ":/nonexistent-a:/nonexistent-b"
	assert.Equal(t, want, os.Getenv("PATH"))

	content, err := os.ReadFile(githubEnv)
	require.NoError(t, err)
	assert.Equal(t, "PATH="+want+"\n", string(content))
}

func TestExportInstallDirToPath_SkipsWhenAlreadyOnPath(t *testing.T) {
	dir := t.TempDir()
	githubEnv := setupGitHubEnv(t, "/nonexistent-a:"+dir)

	exportInstallDirToPath(dir, log.NewLogger())

	assert.Equal(t, "/nonexistent-a:"+dir, os.Getenv("PATH"))
	assert.NoFileExists(t, githubEnv)
}

func TestExportInstallDirToPath_SkipsWhenNothingInstalled(t *testing.T) {
	githubEnv := setupGitHubEnv(t, "/nonexistent-a")

	exportInstallDirToPath("", log.NewLogger())

	assert.Equal(t, "/nonexistent-a", os.Getenv("PATH"))
	assert.NoFileExists(t, githubEnv)
}
