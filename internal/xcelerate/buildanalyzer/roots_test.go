//go:build unit

package buildanalyzer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/prefixmap"
)

// planDir writes a plan dir whose build-request.json holds body; it returns its manifest's path.
func planDir(t *testing.T, body string) string {
	t.Helper()

	dir := filepath.Join(t.TempDir(), "XCBuildData", "abc.xcbuilddata")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "build-request.json"), []byte(body), 0o600))

	return filepath.Join(dir, "manifest.json")
}

func mkdirs(t *testing.T, dirs ...string) {
	t.Helper()

	for _, dir := range dirs {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
}

func TestPlanRoots_TheProjectIsTheGitRootHoldingTheContainer(t *testing.T) {
	repo := t.TempDir()
	container := filepath.Join(repo, "ios", "App.xcworkspace")
	mkdirs(t, filepath.Join(repo, ".git"), container)

	roots := PlanRoots(planDir(t, `{"containerPath":"`+container+`"}`), prefixmap.Roots{Home: "/Users/x"})

	assert.Equal(t, prefixmap.Roots{Home: "/Users/x", ProjectDir: repo}, roots)
}

func TestPlanRoots_TheContainersDirOutsideARepo(t *testing.T) {
	dir := t.TempDir()
	container := filepath.Join(dir, "App.xcodeproj")
	mkdirs(t, container)

	roots := PlanRoots(planDir(t, `{"containerPath":"`+container+`"}`), prefixmap.Roots{Home: "/Users/x"})

	assert.Equal(t, dir, roots.ProjectDir)
}

func TestPlanRoots_ASwiftPackageIsItsOwnDir(t *testing.T) {
	container := filepath.Join(t.TempDir(), "pkgprobe")
	mkdirs(t, container)

	roots := PlanRoots(planDir(t, `{"containerPath":"`+container+`"}`), prefixmap.Roots{Home: "/Users/x"})

	assert.Equal(t, container, roots.ProjectDir)
}

func TestPlanRoots_NoContainerDirThatHoldsHome(t *testing.T) {
	home := t.TempDir()
	mkdirs(t, filepath.Join(home, "App.xcodeproj"), filepath.Join(home, "pkg"))

	for container, want := range map[string]string{
		filepath.Join(home, "App.xcodeproj"): "",
		filepath.Join(home, "pkg"):           filepath.Join(home, "pkg"),
	} {
		t.Run(filepath.Base(container), func(t *testing.T) {
			roots := PlanRoots(planDir(t, `{"containerPath":"`+container+`"}`), prefixmap.Roots{Home: home})

			assert.Equal(t, want, roots.ProjectDir)
		})
	}
}

func TestPlanRoots_NoManifestPathReadsNoBuildRequest(t *testing.T) {
	cwd := t.TempDir()
	container := filepath.Join(cwd, "App.xcodeproj")
	mkdirs(t, container)
	require.NoError(t, os.WriteFile(filepath.Join(cwd, "build-request.json"), []byte(`{"containerPath":"`+container+`"}`), 0o600))
	t.Chdir(cwd)

	assert.Empty(t, PlanRoots("", prefixmap.Roots{Home: "/Users/x"}).ProjectDir)
}

func TestPlanRoots_TheHostsRootsWin(t *testing.T) {
	repo := t.TempDir()
	projectDir := filepath.Join(repo, "ios")
	mkdirs(t, filepath.Join(repo, ".git"), projectDir)
	host := prefixmap.Roots{Home: "/Users/x", ProjectDir: projectDir, DerivedDataPath: "/dd", ProjectTempDir: "/ptd"}

	roots := PlanRoots(planDir(t, `{"containerPath":"/elsewhere/App.xcodeproj"}`), host)

	assert.Equal(t, prefixmap.Roots{Home: "/Users/x", ProjectDir: repo, DerivedDataPath: "/dd", ProjectTempDir: "/ptd"}, roots)
}

func TestPlanRoots_NoGitRootThatHoldsHome(t *testing.T) {
	home := t.TempDir()
	container := filepath.Join(home, "dev", "app", "App.xcodeproj")
	mkdirs(t, filepath.Join(home, ".git"), container)

	roots := PlanRoots(planDir(t, `{"containerPath":"`+container+`"}`), prefixmap.Roots{Home: home})

	assert.Equal(t, filepath.Join(home, "dev", "app"), roots.ProjectDir)
}

func TestPlanRoots_HomeFromTheOS(t *testing.T) {
	t.Setenv("HOME", "/Users/from-env")

	roots := PlanRoots(filepath.Join(t.TempDir(), "manifest.json"), prefixmap.Roots{})

	assert.Equal(t, prefixmap.Roots{Home: "/Users/from-env"}, roots)
}

func TestPlanRoots_NoProjectWithoutAUsableBuildRequest(t *testing.T) {
	for name, body := range map[string]string{
		"a relative container": `{"containerPath":"App.xcodeproj"}`,
		"no container":         `{"qos":"default"}`,
		"not JSON":             `{`,
	} {
		t.Run(name, func(t *testing.T) {
			assert.Empty(t, PlanRoots(planDir(t, body), prefixmap.Roots{Home: "/Users/x"}).ProjectDir)
		})
	}
}
