package doctor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/toolconfig"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/utils"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcactivitylog"
)

const xcodeRecentBuildWindow = 1 * time.Hour

func (d *Doctor) xcodeRecentBuildCheck() Check {
	return Check{
		Name: "xcode-recent-build",
		Diagnose: func(_ context.Context) Result {
			if !d.toolActivated(toolconfig.Xcelerate) {
				return Result{State: StateOK, Detail: "skipped (xcode not activated)"}
			}

			if runtime.GOOS != utils.DarwinGOOS {
				return Result{State: StateOK, Detail: "skipped (macOS only)"}
			}

			home, err := os.UserHomeDir()
			if err != nil {
				return Result{State: StateError, Detail: "resolve home dir: " + err.Error()}
			}

			roots := []string{filepath.Join(home, "Library", "Developer", "Xcode", "DerivedData")}
			if override := os.Getenv("BITRISE_XCODE_DERIVED_DATA_PATH"); override != "" {
				roots = append(roots, override)
			}
			if cacheDir := filepath.Join(home, ".bitrise", "cache", "xcode-dd"); cacheDir != "" {
				roots = append(roots, cacheDir)
			}

			return diagnoseXcodeRecentBuild(roots, d.now())
		},
	}
}

func diagnoseXcodeRecentBuild(derivedDataRoots []string, now time.Time) Result {
	cutoff := now.Add(-xcodeRecentBuildWindow)

	var (
		newest  string
		project string
		newestT time.Time
		errs    []string
	)
	for _, root := range derivedDataRoots {
		path, proj, err := findNewestRecentActivityLog(root, cutoff)
		if err != nil {
			errs = append(errs, err.Error())

			continue
		}
		if path == "" {
			continue
		}
		info, statErr := os.Stat(path)
		if statErr != nil {
			continue
		}
		if newest == "" || info.ModTime().After(newestT) {
			newest, project, newestT = path, proj, info.ModTime()
		}
	}
	if newest == "" {
		if len(errs) > 0 {
			return Result{State: StateOK, Detail: "no recent Xcode build found (" + strings.Join(errs, "; ") + ")"}
		}

		return Result{State: StateOK, Detail: "no recent Xcode build found"}
	}

	info, statErr := os.Stat(newest)
	if statErr != nil {
		return Result{State: StateOK, Detail: fmt.Sprintf("stat %s: %s", newest, statErr)}
	}

	metrics, err := xcactivitylog.ReadCompilationCacheMetrics(newest)
	if err != nil {
		return Result{State: StateOK, Detail: fmt.Sprintf("read xcactivitylog %s: %s", newest, err)}
	}

	switch metrics.Outcome {
	case xcactivitylog.OutcomeOK:
		pct := 0
		if metrics.Total > 0 {
			pct = int(100.0 * float64(metrics.Hits) / float64(metrics.Total))
		}

		return Result{
			State: StateOK,
			Detail: fmt.Sprintf("recent xcode build: %d/%d hits (%d%%) at %s, project %s, path %s",
				metrics.Hits, metrics.Total, pct, info.ModTime().UTC().Format(time.RFC3339), project, newest),
		}
	case xcactivitylog.OutcomeEmpty:
		return Result{State: StateOK, Detail: fmt.Sprintf("recent xcode build at %s (project %s): activity log empty", info.ModTime().UTC().Format(time.RFC3339), project)}
	case xcactivitylog.OutcomeUnparsed:
		return Result{State: StateOK, Detail: fmt.Sprintf("recent xcode build at %s (project %s): no CompilationCacheMetrics line (regex drift?)", info.ModTime().UTC().Format(time.RFC3339), project)}
	case xcactivitylog.OutcomeFileMissing, xcactivitylog.OutcomeReadError:
		return Result{State: StateOK, Detail: fmt.Sprintf("recent xcode build at %s (project %s): activity log unreadable", info.ModTime().UTC().Format(time.RFC3339), project)}
	default:
		return Result{State: StateOK, Detail: fmt.Sprintf("recent xcode build at %s (project %s): unknown reader outcome", info.ModTime().UTC().Format(time.RFC3339), project)}
	}
}

// findNewestRecentActivityLog returns the newest xcactivitylog modified after
// cutoff plus its enclosing project dir name; "" + nil means no match.
func findNewestRecentActivityLog(derivedDataRoot string, cutoff time.Time) (string, string, error) {
	entries, err := os.ReadDir(derivedDataRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", "", fmt.Errorf("DerivedData missing at %s", derivedDataRoot)
		}

		return "", "", fmt.Errorf("read %s: %w", derivedDataRoot, err)
	}

	var (
		newestPath string
		newestMod  time.Time
		project    string
	)

	for _, projDir := range entries {
		if !projDir.IsDir() {
			continue
		}

		buildLogsDir := paths.XcodeBuildLogsDir(filepath.Join(derivedDataRoot, projDir.Name()))
		logs, err := os.ReadDir(buildLogsDir)
		if err != nil {
			continue
		}

		for _, log := range logs {
			if log.IsDir() || !strings.HasSuffix(log.Name(), ".xcactivitylog") {
				continue
			}

			info, err := log.Info()
			if err != nil {
				continue
			}
			if info.ModTime().Before(cutoff) {
				continue
			}
			if info.ModTime().After(newestMod) {
				newestMod = info.ModTime()
				newestPath = filepath.Join(buildLogsDir, log.Name())
				project = projDir.Name()
			}
		}
	}

	return newestPath, project, nil
}
