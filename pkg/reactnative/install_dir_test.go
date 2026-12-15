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

func setupExportEnv(t *testing.T, path, homeName string) exportEnv {
	t.Helper()

	t.Setenv("PATH", path)
	env := exportEnv{
		githubEnv: filepath.Join(t.TempDir(), "github_env"),
		home:      filepath.Join(t.TempDir(), homeName),
	}
	require.NoError(t, os.MkdirAll(env.home, 0o755))
	t.Setenv("GITHUB_ENV", env.githubEnv)
	t.Setenv("HOME", env.home)

	return env
}

func (e exportEnv) fallbackDir() string {
	return filepath.Join(e.home, ".local", "bin")
}

func (e exportEnv) assertShellRC(t *testing.T, wantLine string) {
	t.Helper()

	want := "# [start] Bitrise Build Cache install dir\n" + wantLine + "\n# [end] Bitrise Build Cache install dir\n"
	for _, rc := range []string{".bashrc", ".zshrc"} {
		content, err := os.ReadFile(filepath.Join(e.home, rc))
		require.NoError(t, err, rc)
		assert.Equal(t, want, string(content), rc)
	}
}

func (e exportEnv) assertNoShellRC(t *testing.T) {
	t.Helper()

	assert.NoFileExists(t, filepath.Join(e.home, ".bashrc"))
	assert.NoFileExists(t, filepath.Join(e.home, ".zshrc"))
}

func TestExportInstallDirToPath_PrependsFallbackDir(t *testing.T) {
	env := setupExportEnv(t, "/nonexistent-a:/nonexistent-b", "home")
	dir := env.fallbackDir()

	exportInstallDirToPath(dir, log.NewLogger())

	want := dir + ":/nonexistent-a:/nonexistent-b"
	assert.Equal(t, want, os.Getenv("PATH"))

	content, err := os.ReadFile(env.githubEnv)
	require.NoError(t, err)
	assert.Equal(t, "PATH="+want+"\n", string(content))

	env.assertShellRC(t, "export PATH='"+dir+"':\"$PATH\"")
}

func TestExportInstallDirToPath_ShellQuotesFallbackDir(t *testing.T) {
	env := setupExportEnv(t, "/nonexistent-a", "John O'Doe")

	exportInstallDirToPath(env.fallbackDir(), log.NewLogger())

	env.assertShellRC(t, "export PATH='"+filepath.Dir(env.home)+`/John O'\''Doe/.local/bin':"$PATH"`)
}

func TestExportInstallDirToPath_NonFallbackDirSkipsShellRC(t *testing.T) {
	env := setupExportEnv(t, "/nonexistent-a", "home")
	dir := filepath.Join(t.TempDir(), "bin")

	exportInstallDirToPath(dir, log.NewLogger())

	content, err := os.ReadFile(env.githubEnv)
	require.NoError(t, err)
	assert.Equal(t, "PATH="+dir+":/nonexistent-a\n", string(content))
	env.assertNoShellRC(t)
}

func TestExportInstallDirToPath_SkipsWhenAlreadyOnPath(t *testing.T) {
	env := setupExportEnv(t, "", "home")
	dir := env.fallbackDir()
	t.Setenv("PATH", "/nonexistent-a:"+dir)

	exportInstallDirToPath(dir, log.NewLogger())

	assert.Equal(t, "/nonexistent-a:"+dir, os.Getenv("PATH"))
	assert.NoFileExists(t, env.githubEnv)
	env.assertNoShellRC(t)
}

func TestExportInstallDirToPath_SkipsWhenNothingInstalled(t *testing.T) {
	env := setupExportEnv(t, "/nonexistent-a", "home")

	exportInstallDirToPath("", log.NewLogger())

	assert.Equal(t, "/nonexistent-a", os.Getenv("PATH"))
	assert.NoFileExists(t, env.githubEnv)
	env.assertNoShellRC(t)
}
