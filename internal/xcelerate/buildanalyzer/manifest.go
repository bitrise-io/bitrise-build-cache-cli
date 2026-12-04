package buildanalyzer

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
)

// Manifest is the decoded `manifest.json` written by Xcode's build system
// alongside build.db in `<build-hex>.xcbuilddata/`.
//
// Deviations from docs/xcode-build-analyzer.md (written before a real sample
// was inspected): the file is **JSON, not YAML**, and the filename is
// `manifest.json`, not `manifest-*.xcbuild`. The structural shape under
// `commands` still matches llbuild's model — each entry carries tool, inputs,
// outputs, description, args, signature — but only shell/linker/compiler
// commands populate every field. Orchestration commands (phony,
// stale-file-removal, create-build-directory, phony aggregation nodes under
// `<target-…>` keys) carry a bare `{tool, inputs?, outputs?}` subset.
type Manifest struct {
	// Commands is keyed by the stable llbuild command name — a string that
	// typically begins with a priority prefix (`P0:::`, `P2:target-<guid>:Debug:`)
	// followed by the same text llbuild emits in `description`. The map value
	// carries the planned-task payload.
	Commands map[string]ManifestCommand `json:"commands"`
}

// ManifestCommand is one planned task inside `commands`. Fields that
// orchestration entries omit (description, args) stay empty on those
// entries; the join only consumes entries that carry a description.
type ManifestCommand struct {
	Tool        string   `json:"tool"`
	Description string   `json:"description,omitempty"`
	Inputs      []string `json:"inputs,omitempty"`
	Outputs     []string `json:"outputs,omitempty"`
	Args        []string `json:"args,omitempty"`
}

// ReadManifest decodes a manifest.json file into a Manifest. Returns a
// wrapped fs.ErrNotExist on missing files so callers can soft-fail.
func ReadManifest(path string) (Manifest, error) {
	f, err := os.Open(path)
	if err != nil {
		return Manifest{}, fmt.Errorf("open manifest: %w", err)
	}
	defer f.Close()

	var m Manifest
	if err := json.NewDecoder(f).Decode(&m); err != nil {
		return Manifest{}, fmt.Errorf("decode manifest %s: %w", path, err)
	}

	return m, nil
}

// LocateManifest returns the newest `manifest.json` by mtime across the
// XCBuildData `<hex>.xcbuilddata` dirs, one per build request, the first by
// name on a tie; "" when there is none.
func LocateManifest(derivedData string) (string, error) {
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
		newest      string
		newestMtime time.Time
	)

	for _, e := range entries {
		if !e.IsDir() || filepath.Ext(e.Name()) != paths.XcodeBuildDataDirSuffix {
			continue
		}

		manifestPath := filepath.Join(root, e.Name(), paths.XcodeBuildManifestFileName)
		info, err := os.Stat(manifestPath)
		if err != nil {
			continue
		}

		if newest == "" || info.ModTime().After(newestMtime) {
			newest, newestMtime = manifestPath, info.ModTime()
		}
	}

	return newest, nil
}
