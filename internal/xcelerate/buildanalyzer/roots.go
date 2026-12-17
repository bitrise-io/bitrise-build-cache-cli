package buildanalyzer

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/gitroot"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/buildplan"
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
		container := buildplan.Container(manifestPath)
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
