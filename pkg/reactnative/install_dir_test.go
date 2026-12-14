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

type exportEnv struct {
	githubEnv string
	home      string
}

func setupExportEnv(t *testing.T, path string) exportEnv {
	t.Helper()

	t.Setenv("PATH", path)
	env := exportEnv{
		githubEnv: filepath.Join(t.TempDir(), "github_env"),
		home:      t.TempDir(),
	}
	t.Setenv("GITHUB_ENV", env.githubEnv)
	t.Setenv("HOME", env.home)

	return env
}

func (e exportEnv) assertNoShellRC(t *testing.T) {
	t.Helper()

	assert.NoFileExists(t, filepath.Join(e.home, ".bashrc"))
	assert.NoFileExists(t, filepath.Join(e.home, ".zshrc"))
}

func TestExportInstallDirToPath_PrependsDir(t *testing.T) {
	env := setupExportEnv(t, "/nonexistent-a:/nonexistent-b")
	dir := filepath.Join(t.TempDir(), ".local", "bin")

	exportInstallDirToPath(dir, log.NewLogger())

	want := dir + ":/nonexistent-a:/nonexistent-b"
	assert.Equal(t, want, os.Getenv("PATH"))

	content, err := os.ReadFile(env.githubEnv)
	require.NoError(t, err)
	assert.Equal(t, "PATH="+want+"\n", string(content))

	wantRC := "# [start] Bitrise Build Cache install dir\nexport PATH=" + dir + ":$PATH\n# [end] Bitrise Build Cache install dir\n"
	for _, rc := range []string{".bashrc", ".zshrc"} {
		content, err := os.ReadFile(filepath.Join(env.home, rc))
		require.NoError(t, err, rc)
		assert.Equal(t, wantRC, string(content), rc)
	}
}

func TestExportInstallDirToPath_SkipsWhenAlreadyOnPath(t *testing.T) {
	dir := t.TempDir()
	env := setupExportEnv(t, "/nonexistent-a:"+dir)

	exportInstallDirToPath(dir, log.NewLogger())

	assert.Equal(t, "/nonexistent-a:"+dir, os.Getenv("PATH"))
	assert.NoFileExists(t, env.githubEnv)
	env.assertNoShellRC(t)
}

func TestExportInstallDirToPath_SkipsWhenNothingInstalled(t *testing.T) {
	env := setupExportEnv(t, "/nonexistent-a")

	exportInstallDirToPath("", log.NewLogger())

	assert.Equal(t, "/nonexistent-a", os.Getenv("PATH"))
	assert.NoFileExists(t, env.githubEnv)
	env.assertNoShellRC(t)
}
