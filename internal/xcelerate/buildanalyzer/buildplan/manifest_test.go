//go:build unit

package buildplan_test

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/buildplan"
)

// synthManifest is a minimal manifest.json in the shape Xcode 26 writes.
const synthManifest = `{
  "client": {"name":"basic","version":0},
  "targets": {"": ["<all>"]},
  "nodes": {},
  "commands": {
    "<all>": {"tool":"phony","inputs":["x"],"outputs":["<all>"]},
    "P0:::ClangStatCache /usr/bin/clang-stat-cache /sdk /dd/sdk.sdkstatcache": {
      "tool":"shell",
      "description":"ClangStatCache /usr/bin/clang-stat-cache /sdk /dd/sdk.sdkstatcache",
      "signature":"7e9cb864660ca9fc5927a8824e2c1f3d",
      "inputs":["/usr/bin/clang-stat-cache","/sdk"],
      "outputs":["/dd/sdk.sdkstatcache"],
      "args":["/usr/bin/clang-stat-cache","/sdk","-o","/dd/sdk.sdkstatcache"]
    },
    "P2:target-Nuke-3bebe025f6553e4f4763e06c2b1fbff0a44a791fbff50acbc3175a13e3689a81-SDKROOT:macosx27.2:SDK_VARIANT:macos:Debug:Ld /dd/Nuke normal": {
      "tool":"linker",
      "description":"Ld /dd/Nuke normal",
      "inputs":["/dd/Nuke.LinkFileList"],
      "outputs":["/dd/Nuke"]
    }
  }
}`

func TestReadManifest_DecodesCommands(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "manifest.json")
	require.NoError(t, os.WriteFile(path, []byte(synthManifest), 0o600))

	m, err := buildplan.ReadManifest(t.Context(), path)
	require.NoError(t, err)
	require.Len(t, m.Commands, 3)

	cs := m.Commands["P0:::ClangStatCache /usr/bin/clang-stat-cache /sdk /dd/sdk.sdkstatcache"]
	assert.Equal(t, "shell", cs.Tool)
	assert.Equal(t, "ClangStatCache /usr/bin/clang-stat-cache /sdk /dd/sdk.sdkstatcache", cs.Description)
	assert.Equal(t, []string{"/usr/bin/clang-stat-cache", "/sdk"}, cs.Inputs)
	assert.Equal(t, []string{"/dd/sdk.sdkstatcache"}, cs.Outputs)
	assert.Equal(t, []string{"/usr/bin/clang-stat-cache", "/sdk", "-o", "/dd/sdk.sdkstatcache"}, cs.Args)

	phony := m.Commands["<all>"]
	assert.Equal(t, "phony", phony.Tool)
	assert.Empty(t, phony.Description, "phony orchestration commands omit description")
}

func TestReadManifest_MissingFile(t *testing.T) {
	_, err := buildplan.ReadManifest(t.Context(), filepath.Join(t.TempDir(), "nope.json"))
	require.ErrorIs(t, err, fs.ErrNotExist)
}

func TestReadManifest_BadJSON(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "manifest.json")
	require.NoError(t, os.WriteFile(path, []byte("{not json"), 0o600))

	_, err := buildplan.ReadManifest(t.Context(), path)
	require.Error(t, err)
}

func TestParseKey(t *testing.T) {
	const guid = "3bebe025f6553e4f4763e06c2b1fbff0a44a791fbff50acbc3175a13e3689a81"
	type parsed struct {
		priority int
		target   string
	}
	for key, want := range map[string]parsed{
		"P2:target-Nuke-" + guid + "-SDKROOT:macosx27.2:SDK_VARIANT:macos:Debug:Ld /dd/Nuke normal": {2, "Nuke"},
		"P0:target-Notification Service Extension-" + guid + "-:Debug:ExtractAppIntentsMetadata":    {0, "Notification Service Extension"},
		"P0:target-cmark-gfm-PACKAGE-TARGET:cmark-gfm-SDKROOT:iphonesimulator27.2:Debug:Ld /dd/x":   {0, "cmark-gfm"},
		"P0:::CreateBuildDirectory /dd/Build/Products":                                              {0, ""},
		"<all>": {0, ""},
	} {
		priority, target := buildplan.ParseKey(key)
		assert.Equal(t, want, parsed{priority, target}, key)
	}
}

func TestKeyScope(t *testing.T) {
	const (
		guid   = "3bebe025f6553e4f4763e06c2b1fbff0a44a791fbff50acbc3175a13e3689a81"
		ld     = "Ld /dd/Nuke normal"
		shared = "target-Shared-PACKAGE-TARGET:Shared-SDKROOT:iphonesimulator27.0:SDK_VARIANT:iphonesimulator:Debug:"
	)
	for name, tc := range map[string]struct{ key, description, want string }{
		"a target's guid":           {"P2:target-Nuke-" + guid + "-SDKROOT:macosx27.2:SDK_VARIANT:macos:Debug:" + ld, ld, "target-Nuke-" + guid + "-SDKROOT:macosx27.2:SDK_VARIANT:macos:Debug:"},
		"a package target":          {"P2:" + shared + "SwiftEmitModule normal arm64 Emitting module for Shared", "SwiftEmitModule normal arm64 Emitting module for Shared", shared},
		"another priority":          {"P0:" + shared + ld, ld, shared},
		"untargeted":                {"P0:::CreateBuildDirectory /dd/Build/Products", "CreateBuildDirectory /dd/Build/Products", "::"},
		"another description":       {"P0:" + shared + ld, "Ld /dd/Other normal", ""},
		"a description's tail only": {"P0:" + shared + ld, "Nuke normal", ""},
		"no priority":               {shared + ld, ld, ""},
		"no description":            {"P0:" + shared, "", ""},
	} {
		assert.Equal(t, tc.want, buildplan.KeyScope(tc.key, tc.description), name)
	}
}

// planHash is the i-th 32-hex build plan name, ordered by name as i is.
func planHash(i int) string { return fmt.Sprintf("%032x", i) }

// writeBuildDataManifest writes `<name>.xcbuilddata/manifest.json` and dates the dir dirMtime.
func writeBuildDataManifest(t *testing.T, derivedData, name string, dirMtime time.Time) string {
	t.Helper()

	dir := filepath.Join(paths.XcodeBuildDataDir(derivedData), name+paths.XcodeBuildDataDirSuffix)
	require.NoError(t, os.MkdirAll(dir, 0o755))

	path := filepath.Join(dir, paths.XcodeBuildManifestFileName)
	require.NoError(t, os.WriteFile(path, []byte("{}"), 0o600))
	require.NoError(t, os.Chtimes(dir, dirMtime, dirMtime))

	return path
}

func TestLocate_PicksNewestXCBuildData(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

	newer := writeBuildDataManifest(t, dir, planHash(1), base.Add(time.Minute))
	writeBuildDataManifest(t, dir, planHash(2), base)

	path, err := buildplan.Locate(dir)
	require.NoError(t, err)
	assert.Equal(t, newer, path)
}

func TestLocate_AReusedPlanOutranksANewerManifest(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

	// Plan 1 built first, plan 2 next, then a build reused plan 1.
	reused := writeBuildDataManifest(t, dir, planHash(1), base.Add(2*time.Minute))
	require.NoError(t, os.Chtimes(reused, base, base))
	other := writeBuildDataManifest(t, dir, planHash(2), base.Add(time.Minute))
	require.NoError(t, os.Chtimes(other, base.Add(time.Minute), base.Add(time.Minute)))

	path, err := buildplan.Locate(dir)
	require.NoError(t, err)
	assert.Equal(t, reused, path)
}

func TestLocate_AFutureDatedPlanRanksBelowEveryOther(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

	for name, currentMtime := range map[string]time.Time{
		"older than now": now.Add(-time.Minute),
		"exactly now":    now,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeBuildDataManifest(t, dir, planHash(1), now.Add(time.Hour))
			current := writeBuildDataManifest(t, dir, planHash(2), currentMtime)

			path, err := buildplan.LocateAt(dir, now)
			require.NoError(t, err)
			assert.Equal(t, current, path)
		})
	}
}

func TestLocate_FutureDatedPlansAloneFallToNameOrder(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

	first := writeBuildDataManifest(t, dir, planHash(1), now.Add(time.Hour))
	writeBuildDataManifest(t, dir, planHash(2), now.Add(2*time.Hour))

	path, err := buildplan.LocateAt(dir, now)
	require.NoError(t, err)
	assert.Equal(t, first, path)
}

func TestLocate_SkipsWhatIsNoBuildPlan(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

	plan := writeBuildDataManifest(t, dir, planHash(1), base)
	writeBuildDataManifest(t, dir, "Script-ABCD", base.Add(time.Minute))
	writeBuildDataManifest(t, dir, strings.ToUpper(planHash(0xabc)), base.Add(time.Minute))

	noManifest := filepath.Join(paths.XcodeBuildDataDir(dir), planHash(2)+paths.XcodeBuildDataDirSuffix)
	require.NoError(t, os.Mkdir(noManifest, 0o755))
	require.NoError(t, os.Chtimes(noManifest, base.Add(time.Minute), base.Add(time.Minute)))

	path, err := buildplan.Locate(dir)
	require.NoError(t, err)
	assert.Equal(t, plan, path)
}

func TestLocate_TieKeepsFirstByName(t *testing.T) {
	dir := t.TempDir()
	newest := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

	// Over 12 dirs: below that sort.Slice is an insertion sort and keeps a tie's order.
	var first string
	for i := range 16 {
		mtime := newest.Add(-time.Duration(i+1) * time.Minute)
		if i%4 == 1 {
			mtime = newest
		}

		path := writeBuildDataManifest(t, dir, planHash(i), mtime)
		if i == 1 {
			first = path
		}
	}

	path, err := buildplan.Locate(dir)
	require.NoError(t, err)
	assert.Equal(t, first, path)
}

func TestLocate_NoXCBuildDataDir(t *testing.T) {
	path, err := buildplan.Locate(t.TempDir())
	require.NoError(t, err)
	assert.Empty(t, path)
}

func TestLocate_EmptyXCBuildDataDir(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(paths.XcodeBuildDataDir(dir), 0o755))

	path, err := buildplan.Locate(dir)
	require.NoError(t, err)
	assert.Empty(t, path)
}

func TestManifestFor_NamesOnlyAPlanWithAManifest(t *testing.T) {
	dir := t.TempDir()
	want := writeBuildDataManifest(t, dir, planHash(1), time.Now())
	require.NoError(t, os.MkdirAll(filepath.Join(paths.XcodeBuildDataDir(dir), planHash(2)+paths.XcodeBuildDataDirSuffix, paths.XcodeBuildManifestFileName), 0o755))

	path, err := buildplan.ManifestFor(dir, planHash(1))
	require.NoError(t, err)
	assert.Equal(t, want, path)

	for _, hash := range []string{planHash(2), planHash(3)} {
		path, err = buildplan.ManifestFor(dir, hash)
		require.NoError(t, err)
		assert.Empty(t, path, "a manifest that is no file, or none")
	}

	// A plan path running through a file fails its stat for another reason than its absence.
	require.NoError(t, os.WriteFile(filepath.Join(paths.XcodeBuildDataDir(dir), planHash(4)+paths.XcodeBuildDataDirSuffix), nil, 0o600))
	_, err = buildplan.ManifestFor(dir, planHash(4))
	require.Error(t, err)
}

// requestDir writes a plan dir whose build-request.json holds body; it returns its manifest's path.
func requestDir(t *testing.T, body string) string {
	t.Helper()

	dir := filepath.Join(t.TempDir(), "XCBuildData", "abc.xcbuilddata")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "build-request.json"), []byte(body), 0o600))

	return filepath.Join(dir, "manifest.json")
}

func TestContainer_ReadsTheBuildRequestsContainerPath(t *testing.T) {
	assert.Equal(t, "/repo/ios/App.xcworkspace", buildplan.Container(requestDir(t, `{"containerPath":"/repo/ios/../ios/App.xcworkspace"}`)))
}

func TestContainer_NoManifestPathReadsNoBuildRequest(t *testing.T) {
	cwd := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(cwd, "build-request.json"), []byte(`{"containerPath":"/repo/App.xcodeproj"}`), 0o600))
	t.Chdir(cwd)

	assert.Empty(t, buildplan.Container(""))
}

func TestContainer_NoneWithoutAUsableBuildRequest(t *testing.T) {
	for name, body := range map[string]string{
		"a relative container": `{"containerPath":"App.xcodeproj"}`,
		"no container":         `{"qos":"default"}`,
		"not JSON":             `{`,
	} {
		t.Run(name, func(t *testing.T) {
			assert.Empty(t, buildplan.Container(requestDir(t, body)))
		})
	}

	assert.Empty(t, buildplan.Container(filepath.Join(t.TempDir(), "manifest.json")), "no build request")
}
