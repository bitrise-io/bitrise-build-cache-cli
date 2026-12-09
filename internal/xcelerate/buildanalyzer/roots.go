package buildanalyzer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/gitroot"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/prefixmap"
)

// PlanRoots returns host with the roots it lacks filled in: ProjectDir from the `containerPath` in
// the build-request.json beside the plan's manifestPath, the dir holding a project or workspace or a
// Swift package dir itself, and Home from the OS. ProjectDir is then the git root containing it, so
// its /^src can be wider than the compilation-cache keys'. A container dir or git root that holds
// Home is not taken.
func PlanRoots(manifestPath string, host prefixmap.Roots) prefixmap.Roots {
	roots := host
	if roots.Home == "" {
		if home, err := os.UserHomeDir(); err == nil {
			roots.Home = home
		}
	}

	start := roots.ProjectDir
	if start == "" {
		container := PlanContainer(manifestPath)
		if container == "" {
			return roots
		}

		if start = containerDir(container); !isWithin(roots.Home, start) {
			roots.ProjectDir = start
		}
	}

	if root, err := gitroot.Find(start, nil); err == nil && !isWithin(roots.Home, root) {
		roots.ProjectDir = root
	}

	return roots
}

// PlanContainer returns the absolute project, workspace or Swift package path the plan builds, from
// the build-request.json beside manifestPath; "" when unknown.
func PlanContainer(manifestPath string) string {
	if manifestPath == "" {
		return ""
	}

	body, err := os.ReadFile(filepath.Join(filepath.Dir(manifestPath), paths.XcodeBuildRequestFileName))
	if err != nil {
		return ""
	}

	var request struct {
		ContainerPath string `json:"containerPath"`
	}
	if json.Unmarshal(body, &request) != nil || !filepath.IsAbs(request.ContainerPath) {
		return ""
	}

	return filepath.Clean(request.ContainerPath)
}

// Private — plan roots

func containerDir(container string) string {
	if ext := filepath.Ext(container); ext == paths.XcodeProjectSuffix || ext == paths.XcodeWorkspaceSuffix {
		return filepath.Dir(container)
	}

	return container
}

// isWithin reports whether path is dir or under it.
func isWithin(path, dir string) bool {
	if path == "" {
		return false
	}

	rel, err := filepath.Rel(dir, path)

	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}
