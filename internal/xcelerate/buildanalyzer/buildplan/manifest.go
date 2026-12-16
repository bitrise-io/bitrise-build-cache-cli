// Package buildplan reads the llbuild manifest and build request of an Xcode build plan, a `<hash>.xcbuilddata` dir under XCBuildData.
package buildplan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/internal/ctxio"
)

// Manifest is the decoded llbuild `manifest.json` Xcode writes in each
// `<build-hex>.xcbuilddata/`. Only `shell` commands carry args and a
// signature; orchestration commands (phony, Gate nodes included, and
// stale-file-removal) carry no description either.
type Manifest struct {
	// Commands is keyed by the llbuild command name,
	// `P<priority>:<configured target>:<configuration>:` then, on a described
	// command, its description.
	Commands map[string]Command `json:"commands"`
}

// Command is one planned task inside `commands`.
type Command struct {
	Tool        string   `json:"tool"`
	Description string   `json:"description,omitempty"`
	Inputs      []string `json:"inputs,omitempty"`
	Outputs     []string `json:"outputs,omitempty"`
	Args        []string `json:"args,omitempty"`
}

// ReadManifest decodes a manifest.json file into a Manifest, reading until ctx
// ends. Returns a wrapped fs.ErrNotExist on missing files so callers can soft-fail.
func ReadManifest(ctx context.Context, path string) (Manifest, error) {
	f, err := os.Open(path)
	if err != nil {
		return Manifest{}, fmt.Errorf("open manifest: %w", err)
	}
	defer f.Close()

	var m Manifest
	if err := json.NewDecoder(ctxio.Reader(ctx, f)).Decode(&m); err != nil {
		return Manifest{}, fmt.Errorf("decode manifest %s: %w", path, err)
	}

	return m, nil
}

// Locate returns the `manifest.json` of the build plan derivedData's
// last build used: the `<32-hex>.xcbuilddata` dir with the newest mtime,
// which Xcode bumps when a build reuses the plan, the first by name on a tie;
// one dated in the future only when no other is; "" when there is none.
func Locate(derivedData string) (string, error) {
	return locate(derivedData, time.Now())
}

// ManifestFor returns the manifest.json of the plan hash names, "" when derivedData has none.
func ManifestFor(derivedData, hash string) (string, error) {
	path := filepath.Join(paths.XcodeBuildDataDir(derivedData), hash+paths.XcodeBuildDataDirSuffix, paths.XcodeBuildManifestFileName)

	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("stat %s: %w", path, err)
	case !info.Mode().IsRegular():
		return "", nil
	}

	return path, nil
}

// manifestKeyRegexp reads the priority and, when target-scoped, the target
// name off `P<N>:target-<name>-<guid>-…`; guid is 64 hex, or
// `PACKAGE-<KIND>:<name>` on a Swift package's target.
//
//nolint:gochecknoglobals // compiled once, read-only
var manifestKeyRegexp = regexp.MustCompile(`^P(\d+):(?:target-(.+?)-(?:[0-9a-f]{64}|PACKAGE-[A-Z]+:))?`)

// ParseKey returns the priority and target a manifest key encodes; 0 and ""
// where it encodes none.
func ParseKey(key string) (int, string) {
	m := manifestKeyRegexp.FindStringSubmatch(key)
	if m == nil {
		return 0, ""
	}

	priority, err := strconv.Atoi(m[1])
	if err != nil {
		priority = 0
	}

	return priority, m[2]
}

// priorityPrefixRegexp matches a manifest key's `P<N>:`.
//
//nolint:gochecknoglobals // compiled once, read-only
var priorityPrefixRegexp = regexp.MustCompile(`^P\d+:`)

// KeyScope returns what key holds between its `P<N>:` and description, its last `:` included: the
// configured target and configuration, `::` on an untargeted key; "" when key does not end in `:`
// and description.
func KeyScope(key, description string) string {
	prefix := priorityPrefixRegexp.FindString(key)
	scope, ok := strings.CutSuffix(key[len(prefix):], description)
	if prefix == "" || description == "" || !ok || !strings.HasSuffix(scope, ":") {
		return ""
	}

	return scope
}

// Container returns the absolute project, workspace or Swift package path the plan builds, from
// the build-request.json beside manifestPath; "" when unknown.
func Container(manifestPath string) string {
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

// Private — manifest location

func locate(derivedData string, now time.Time) (string, error) {
	root := paths.XcodeBuildDataDir(derivedData)

	// ReadDir sorts by name, so keeping only a strictly newer entry breaks ties by name.
	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}

		return "", fmt.Errorf("read %s: %w", root, err)
	}

	var (
		newest, future string
		newestMtime    time.Time
	)

	for _, e := range entries {
		hash, ok := strings.CutSuffix(e.Name(), paths.XcodeBuildDataDirSuffix)
		if !ok || !e.IsDir() || !paths.IsXcodeBuildDataHash(hash) {
			continue
		}

		info, err := e.Info()
		if err != nil {
			continue
		}

		manifestPath := filepath.Join(root, e.Name(), paths.XcodeBuildManifestFileName)
		if _, err := os.Stat(manifestPath); err != nil {
			continue
		}

		// A future mtime (clock skew, an imaged disk) can't be ranked against now, so such plans come last, by name.
		mtime := info.ModTime()
		if mtime.After(now) {
			if future == "" {
				future = manifestPath
			}

			continue
		}

		if newest == "" || mtime.After(newestMtime) {
			newest, newestMtime = manifestPath, mtime
		}
	}

	if newest == "" {
		return future, nil
	}

	return newest, nil
}
