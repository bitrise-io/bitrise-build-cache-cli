//go:build unit

package xcode_app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tailscale/hujson"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/utils"
)

func readXcprojFixture(t *testing.T, name string) string {
	t.Helper()

	b, err := os.ReadFile(filepath.Join("testdata", "xcproj", name))
	require.NoError(t, err)

	return string(b)
}

func writeXcprojProject(t *testing.T, dir, name, content string, extraFiles map[string]string) string {
	t.Helper()

	return writeProjectFile(t, dir, name, paths.XcodeProjectXcprojFileName, content, extraFiles)
}

func writeOverride(t *testing.T, dir string) string {
	t.Helper()

	override := filepath.Join(dir, "override.xcconfig")
	require.NoError(t, os.WriteFile(override, []byte("// override\n"), 0o644))

	return override
}

func readXcproj(t *testing.T, projPath string) string {
	t.Helper()

	return readFile(t, filepath.Join(projPath, paths.XcodeProjectXcprojFileName))
}

func readFile(t *testing.T, path string) string {
	t.Helper()

	b, err := os.ReadFile(path)
	require.NoError(t, err)

	return string(b)
}

// decodeXcproj standardizes the JSONC so assertions can walk it as plain JSON.
func decodeXcproj(t *testing.T, content string) map[string]any {
	t.Helper()

	standard, err := hujson.Standardize([]byte(content))
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, json.Unmarshal(standard, &out))

	return out
}

func TestLinkXcproj_roundTripIsByteExact(t *testing.T) {
	tmp := t.TempDir()
	original := readXcprojFixture(t, "bullseye.xcproj")
	targetXCConfig := "BBC_TARGET_LEVEL = from-target-xcconfig\n"
	projPath := writeXcprojProject(t, tmp, "App.xcodeproj", original, map[string]string{
		"Target.xcconfig": targetXCConfig,
	})
	override := writeOverride(t, tmp)
	siblingPath := filepath.Join(tmp, paths.XcodeAppSiblingXCConfigFileName)
	targetPath := filepath.Join(tmp, "Target.xcconfig")

	result, err := Link(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath, OverrideXCConfigPath: override})
	require.NoError(t, err)
	assert.Equal(t, []string{targetPath}, result.ModifiedXCConfigs)
	assert.Equal(t, []string{siblingPath}, result.CreatedSiblings)

	linked := readXcproj(t, projPath)
	assert.Equal(t, readXcprojFixture(t, "bullseye.linked.xcproj"), linked)
	sibling := readFile(t, siblingPath)
	assert.Equal(t, 1, strings.Count(sibling, LinkBlockStart), "project and targets share one marker")
	assert.Contains(t, sibling, `#include? "`+override+`"`)
	assert.Contains(t, readFile(t, targetPath), `#include? "`+override+`"`)

	again, err := Link(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath, OverrideXCConfigPath: override})
	require.NoError(t, err)
	assert.Empty(t, again.ModifiedXCConfigs)
	assert.Empty(t, again.CreatedSiblings)
	assert.Equal(t, linked, readXcproj(t, projPath), "second link must not edit the project file")

	unlinked, err := Unlink(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath})
	require.NoError(t, err)
	assert.Equal(t, []string{siblingPath}, unlinked.RemovedSiblings)
	assert.Equal(t, []string{targetPath}, unlinked.WarnBaseRefs)
	assert.ElementsMatch(t, []string{siblingPath, targetPath}, unlinked.ModifiedXCConfigs)

	assert.Equal(t, original, readXcproj(t, projPath))
	assert.Equal(t, targetXCConfig, readFile(t, targetPath))
	assert.NoFileExists(t, siblingPath)
}

func TestLinkXcproj_layouts(t *testing.T) {
	tests := []struct {
		name    string
		fixture string
		crlf    bool
		files   map[string]string
		check   func(t *testing.T, linked string)
	}{
		{
			name:    "id, array, anchored and folder references",
			fixture: "anchored.xcproj",
			files: map[string]string{
				"Config/Release.xcconfig":     "R = 1\n",
				"Config/Targets/Lib.xcconfig": "L = 1\n",
				"Shared/Base.xcconfig":        "B = 1\n",
				"Shared/Nested/Lib.xcconfig":  "N = 1\n",
			},
			check: func(t *testing.T, linked string) {
				t.Helper()
				assert.Contains(t, linked, `{ "id": "AAAA00000000000000000001", "name": "Debug", "file": ".bitrise-build-cache.xcconfig" }`)
				assert.Contains(t, linked, `{ "id": "DDDD00000000000000000001", "name": "Release", "file": ".bitrise-build-cache.xcconfig" }`)
				assert.Contains(t, linked, `{ "name": "Profile", "file": "Missing.xcconfig" }`, "a configuration the project lacks is left alone")
				assert.NotContains(t, linked, `"name": "Profile", "file": ".bitrise`)
			},
		},
		{
			name:    "untouched Xcode 27.2 app template",
			fixture: "xcode-27.2-app-template.xcproj",
			check: func(t *testing.T, linked string) {
				t.Helper()
				assert.Contains(t, linked, "  \"configurations\": [\n    { \"name\": \"Debug\", \"file\": \".bitrise-build-cache.xcconfig\" },\n    { \"name\": \"Release\", \"file\": \".bitrise-build-cache.xcconfig\" },\n  ],\n")
				assert.Contains(t, linked, "  \"files\": [\n    { \"path\": \".bitrise-build-cache.xcconfig\" },\n    { \"kind\": \"folder\", \"path\": \"MyApp\", \"target-membership\": [ \"MyApp\" ] },\n")
				assert.Contains(t, linked, "      \"product-type\": \"application\",\n      \"specialized-configurations\": [\n        { \"name\": \"Debug\", \"file\": \".bitrise-build-cache.xcconfig\" },\n        { \"name\": \"Release\", \"file\": \".bitrise-build-cache.xcconfig\" },\n      ],\n      \"build-phases\": [\n")
			},
		},
		{
			name:    "aggregate and external build system targets",
			fixture: "target-kinds.xcproj",
			check: func(t *testing.T, linked string) {
				t.Helper()
				doc := decodeXcproj(t, linked)
				for _, target := range doc["targets"].([]any) {
					specialized := target.(map[string]any)[xcprojSpecializedConfigs]
					assert.Len(t, specialized, 2)
				}
				external := linked[strings.Index(linked, `"name": "Make"`):strings.Index(linked, `"build-tool-path"`)]
				assert.Contains(t, external, xcprojSpecializedConfigs, "Xcode writes it before the build tool members")
			},
		},
		{
			name:    "comments and no trailing commas",
			fixture: "comments.xcproj",
			check: func(t *testing.T, linked string) {
				t.Helper()
				assert.Contains(t, linked, "\t\t{ \"name\": \"Release\", \"file\": \".bitrise-build-cache.xcconfig\" } // shipped\n")
				assert.Contains(t, linked, "\t\t\t\t{ \"name\": \"Release\", \"file\": \".bitrise-build-cache.xcconfig\" }\n\t\t\t],\n\t\t\t// phases follow\n")
				assert.NotContains(t, linked, ",\n\t]")
			},
		},
		{
			name:    "CRLF line endings",
			fixture: "comments.xcproj",
			crlf:    true,
			check: func(t *testing.T, linked string) {
				t.Helper()
				assert.Equal(t, strings.Count(linked, "\n"), strings.Count(linked, "\r\n"), "every line break stays CRLF")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			original := readXcprojFixture(t, tc.fixture)
			if tc.crlf {
				original = strings.ReplaceAll(original, "\n", "\r\n")
			}
			projPath := writeXcprojProject(t, tmp, "App.xcodeproj", original, tc.files)
			override := writeOverride(t, tmp)

			_, err := Link(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath, OverrideXCConfigPath: override})
			require.NoError(t, err)
			linked := readXcproj(t, projPath)
			assert.NotEqual(t, original, linked)
			tc.check(t, linked)

			for relPath, body := range tc.files {
				assert.Contains(t, readFile(t, filepath.Join(tmp, relPath)), `#include? "`+override+`"`, relPath)
				assert.True(t, strings.HasPrefix(readFile(t, filepath.Join(tmp, relPath)), body), relPath)
			}

			again, err := Link(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath, OverrideXCConfigPath: override})
			require.NoError(t, err)
			assert.Empty(t, again.ModifiedXCConfigs)
			assert.Empty(t, again.CreatedSiblings)
			assert.Equal(t, linked, readXcproj(t, projPath))

			unlinked, err := Unlink(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath})
			require.NoError(t, err)
			assert.Equal(t, original, readXcproj(t, projPath))
			assert.NoFileExists(t, filepath.Join(tmp, paths.XcodeAppSiblingXCConfigFileName))
			ownXCConfigs := make([]string, 0, len(tc.files))
			for relPath, body := range tc.files {
				assert.Equal(t, body, readFile(t, filepath.Join(tmp, relPath)), relPath)
				ownXCConfigs = append(ownXCConfigs, filepath.Join(tmp, relPath))
			}
			assert.ElementsMatch(t, ownXCConfigs, unlinked.WarnBaseRefs, "an unresolvable entry for a configuration the project lacks is not reported")
			assert.Empty(t, unlinked.UnresolvedRefs)
		})
	}
}

func TestUnlinkXcproj_afterXcodeResave(t *testing.T) {
	tmp := t.TempDir()
	projPath := writeXcprojProject(t, tmp, "App.xcodeproj", readXcprojFixture(t, "bullseye.resaved.xcproj"), map[string]string{
		paths.XcodeAppSiblingXCConfigFileName: LinkBlockStart + "\n#include? \"/override.xcconfig\"\n" + LinkBlockEnd + "\n",
		"Target.xcconfig":                     "T = 1\n" + LinkBlockStart + "\n#include? \"/override.xcconfig\"\n" + LinkBlockEnd + "\n",
	})

	_, err := Unlink(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath})
	require.NoError(t, err)

	unlinked := readXcproj(t, projPath)
	assert.NotContains(t, unlinked, paths.XcodeAppSiblingXCConfigFileName)
	doc := decodeXcproj(t, unlinked)
	assert.Equal(t, []any{"Debug", "Release"}, doc["configurations"])
	targets := doc["targets"].([]any)
	assert.Equal(t, []any{map[string]any{"name": "Debug", "file": "Target.xcconfig"}}, targets[0].(map[string]any)[xcprojSpecializedConfigs])
	assert.NotContains(t, targets[1].(map[string]any), xcprojSpecializedConfigs)
	assert.NoFileExists(t, filepath.Join(tmp, paths.XcodeAppSiblingXCConfigFileName))
	assert.Equal(t, "T = 1\n", readFile(t, filepath.Join(tmp, "Target.xcconfig")))
}

func TestLinkXcproj_siblingFilesEntry(t *testing.T) {
	const preExisting = `{
  "default-configuration": "Debug",
  "configurations": [
    "Debug",
  ],
  "files": [
    { "path": "Other.swift" },
    { "path": ".bitrise-build-cache.xcconfig" },
  ],
}
`
	const dangling = `{
  "default-configuration": "Debug",
  "configurations": [
    { "name": "Debug", "file": ".bitrise-build-cache.xcconfig" },
  ],
  "files": [
    { "path": "Other.swift" },
  ],
}
`

	t.Run("a pre-existing entry is reused, and removed by unlink", func(t *testing.T) {
		tmp := t.TempDir()
		projPath := writeXcprojProject(t, tmp, "App.xcodeproj", preExisting, nil)
		override := writeOverride(t, tmp)

		_, err := Link(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath, OverrideXCConfigPath: override})
		require.NoError(t, err)
		assert.Equal(t, 1, strings.Count(readXcproj(t, projPath), `"path": ".bitrise-build-cache.xcconfig"`))

		_, err = Unlink(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath})
		require.NoError(t, err)
		assert.NotContains(t, readXcproj(t, projPath), paths.XcodeAppSiblingXCConfigFileName)
	})

	t.Run("a dangling sibling reference gets its entry back", func(t *testing.T) {
		tmp := t.TempDir()
		projPath := writeXcprojProject(t, tmp, "App.xcodeproj", dangling, nil)
		override := writeOverride(t, tmp)

		result, err := Link(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath, OverrideXCConfigPath: override})
		require.NoError(t, err)
		assert.Equal(t, []string{filepath.Join(tmp, paths.XcodeAppSiblingXCConfigFileName)}, result.CreatedSiblings)
		assert.Contains(t, readXcproj(t, projPath), "\"files\": [\n    { \"path\": \".bitrise-build-cache.xcconfig\" },\n    { \"path\": \"Other.swift\" },")
	})

	t.Run("unlink removes a nested sibling entry", func(t *testing.T) {
		tmp := t.TempDir()
		const nested = `{
  "default-configuration": "Debug",
  "configurations": [
    { "name": "Debug", "file": "G/.bitrise-build-cache.xcconfig" },
  ],
  "files": [
    { "kind": "group", "name": "G", "children": [ { "path": ".bitrise-build-cache.xcconfig" } ] },
  ],
}
`
		siblingPath := filepath.Join(tmp, paths.XcodeAppSiblingXCConfigFileName)
		projPath := writeXcprojProject(t, tmp, "App.xcodeproj", nested, map[string]string{
			paths.XcodeAppSiblingXCConfigFileName: LinkBlockStart + "\n#include? \"/override.xcconfig\"\n" + LinkBlockEnd + "\n",
		})

		result, err := Unlink(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath})
		require.NoError(t, err)
		assert.Equal(t, []string{siblingPath}, result.RemovedSiblings)

		unlinked := readXcproj(t, projPath)
		assert.NotContains(t, unlinked, paths.XcodeAppSiblingXCConfigFileName)
		doc := decodeXcproj(t, unlinked)
		assert.Equal(t, []any{"Debug"}, doc["configurations"])
		assert.Equal(t, []any{map[string]any{"kind": "group", "name": "G", "children": []any{}}}, doc["files"])
	})

	t.Run("an empty files list", func(t *testing.T) {
		tmp := t.TempDir()
		original := strings.Replace(preExisting, "[\n    { \"path\": \"Other.swift\" },\n    { \"path\": \".bitrise-build-cache.xcconfig\" },\n  ]", "[]", 1)
		projPath := writeXcprojProject(t, tmp, "App.xcodeproj", original, nil)
		override := writeOverride(t, tmp)

		_, err := Link(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath, OverrideXCConfigPath: override})
		require.NoError(t, err)
		assert.Contains(t, readXcproj(t, projPath), "\"files\": [\n    { \"path\": \".bitrise-build-cache.xcconfig\" },\n  ],")

		_, err = Unlink(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath})
		require.NoError(t, err)
		assert.Equal(t, original, readXcproj(t, projPath))
	})
}

func TestLinkXcproj_errorsWriteNothing(t *testing.T) {
	const base = `{
  "default-configuration": "Debug",
  "configurations": [
    %s
  ],
  "files": [
    { "path": "Target.xcconfig" },
    %s
  ],
}
`
	tests := []struct {
		name    string
		content string
		dirs    []string
		links   map[string]string
		wantErr string
	}{
		{
			name:    "required capabilities",
			content: strings.Replace(fillXcprojBase(base, `"Debug",`, ""), "{\n", "{\n  \"required-capabilities\": [ \"future-thing\" ],\n", 1),
			wantErr: `requires capabilities this tool does not support: "future-thing"`,
		},
		{
			name:    "hand-edited JSON5",
			content: readXcprojFixture(t, "hand-edited-json5.xcproj"),
			wantErr: "other JSON5 syntax",
		},
		{
			name:    "unrelated top-level entry named like the sibling",
			content: fillXcprojBase(base, `"Debug",`, `{ "path": "Elsewhere/.bitrise-build-cache.xcconfig" },`),
			wantErr: "already has a top-level entry named .bitrise-build-cache.xcconfig",
		},
		{
			name:    "products-relative xcconfig",
			content: fillXcprojBase(base, `{ "name": "Debug", "file": "Built.xcconfig" },`, `{ "path": "<PRODUCTS>/Built.xcconfig" },`),
			wantErr: "unsupported path base",
		},
		{
			name:    "ambiguous name path",
			content: fillXcprojBase(base, `{ "name": "Debug", "file": "Target.xcconfig" },`, `{ "path": "Other/Target.xcconfig" },`),
			wantErr: "matches more than one entry",
		},
		{
			name:    "dangling reference",
			content: fillXcprojBase(base, `{ "name": "Debug", "file": "Gone.xcconfig" },`, ""),
			wantErr: `project configuration "Debug": xcconfig reference "Gone.xcconfig"`,
		},
		{
			name:    "reference to a group",
			content: fillXcprojBase(base, `{ "name": "Debug", "file": "Grp" },`, `{ "kind": "group", "path": "Grp", "children": [] },`),
			dirs:    []string{"Grp"},
			wantErr: `xcconfig reference "Grp": names a group, not a file`,
		},
		{
			name:    "anchored reference to a folder without a relative path",
			content: fillXcprojBase(base, `{ "name": "Debug", "file": { "anchor": "Config" } },`, `{ "kind": "folder", "path": "Config" },`),
			dirs:    []string{"Config"},
			wantErr: "names a folder, not a file",
		},
		{
			name:    "name path into a folder that ends on a directory",
			content: fillXcprojBase(base, `{ "name": "Debug", "file": "Synced/." },`, `{ "kind": "folder", "path": "Synced" },`),
			dirs:    []string{"Synced"},
			wantErr: "Synced is a directory, not an xcconfig",
		},
		{
			name: "anchored relative path that is a directory",
			content: fillXcprojBase(base, `{ "name": "Debug", "file": { "anchor": "Synced", "relative-path": "Configs" } },`,
				`{ "kind": "folder", "path": "Synced" },`),
			dirs:    []string{"Synced/Configs"},
			wantErr: "Synced/Configs is a directory, not an xcconfig",
		},
		{
			name: "xcconfig in a missing directory",
			content: fillXcprojBase(base, `{ "name": "Debug", "file": "Gen/Env.xcconfig" },`,
				`{ "kind": "group", "path": "Gen", "children": [ { "path": "Env.xcconfig" } ] },`),
			wantErr: "Gen/Env.xcconfig: its directory does not exist",
		},
		{
			name:    "xcconfig that is a dangling symlink",
			content: fillXcprojBase(base, `{ "name": "Debug", "file": "Env.xcconfig" },`, `{ "path": "Env.xcconfig" },`),
			links:   map[string]string{"Env.xcconfig": "Missing/Env.xcconfig"},
			wantErr: "Sub/Env.xcconfig is a symlink to a missing file",
		},
		{
			name:    "xcconfig path through a regular file",
			content: fillXcprojBase(base, `{ "name": "Debug", "file": "Inner.xcconfig" },`, `{ "path": "Target.xcconfig/Inner.xcconfig" },`),
			wantErr: "not a directory",
		},
		{
			name: "ambiguous sibling entries",
			content: fillXcprojBase(base, `{ "name": "Debug", "file": ".bitrise-build-cache.xcconfig" },`,
				`{ "path": ".bitrise-build-cache.xcconfig" }, { "path": ".bitrise-build-cache.xcconfig" },`),
			wantErr: "the files list has more than one top-level entry named .bitrise-build-cache.xcconfig: rename or remove all but one",
		},
		{
			name:    "empty configurations",
			content: fillXcprojBase(base, "", ""),
			wantErr: "no build configurations",
		},
		{
			name:    "no configurations member",
			content: noConfigurations(t, base),
			wantErr: "no build configurations",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			// A healthy project listed first proves the bad one fails the run before any write.
			healthy := writeXcprojProject(t, tmp, "Healthy.xcodeproj", readXcprojFixture(t, "bullseye.xcproj"), map[string]string{
				"Target.xcconfig": "T = 1\n",
			})
			sub := filepath.Join(tmp, "Sub")
			bad := writeXcprojProject(t, sub, "Bad.xcodeproj", tc.content, map[string]string{"Target.xcconfig": "T = 1\n"})
			for _, dir := range tc.dirs {
				require.NoError(t, os.MkdirAll(filepath.Join(sub, dir), 0o755))
			}
			for link, target := range tc.links {
				require.NoError(t, os.Symlink(target, filepath.Join(sub, link)))
			}
			ws := writeWorkspace(t, tmp, "group:Healthy.xcodeproj", "group:Sub/Bad.xcodeproj")
			override := writeOverride(t, tmp)

			_, err := Link(utils.DefaultOsProxy{}, LinkParams{ProjectPath: ws, OverrideXCConfigPath: override})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)

			assert.Equal(t, readXcprojFixture(t, "bullseye.xcproj"), readXcproj(t, healthy))
			assert.Equal(t, tc.content, readXcproj(t, bad))
			assert.Equal(t, "T = 1\n", readFile(t, filepath.Join(tmp, "Target.xcconfig")))
			assert.Equal(t, "T = 1\n", readFile(t, filepath.Join(sub, "Target.xcconfig")))
			assert.NoFileExists(t, filepath.Join(tmp, paths.XcodeAppSiblingXCConfigFileName))
			assert.NoFileExists(t, filepath.Join(sub, paths.XcodeAppSiblingXCConfigFileName))
		})
	}
}

func fillXcprojBase(base, config, file string) string {
	return strings.Replace(strings.Replace(base, "%s", config, 1), "%s", file, 1)
}

func noConfigurations(t *testing.T, base string) string {
	t.Helper()

	content := strings.Replace(fillXcprojBase(base, "", ""), "  \"configurations\": [\n    \n  ],\n", "", 1)
	require.NotContains(t, content, `"configurations"`)

	return content
}

func TestXcprojPrepare_reparseFailureIsAPrepareError(t *testing.T) {
	tmp := t.TempDir()
	projPath := writeXcprojProject(t, tmp, "App.xcodeproj", readXcprojFixture(t, "bullseye.xcproj"), nil)

	corrupt := func(t *testing.T) *xcprojDoc {
		t.Helper()
		doc, err := loadXcproj(utils.DefaultOsProxy{}, projPath)
		require.NoError(t, err)
		memberValue(doc.rootObj, "organization").Value = hujson.Literal("{")

		return doc
	}

	_, err := newXcprojLinker(corrupt(t))
	require.ErrorContains(t, err, "no longer parses")

	_, err = newXcprojUnlinker(utils.DefaultOsProxy{}, corrupt(t))
	require.ErrorContains(t, err, "no longer parses")
}

type failingXcprojWrites struct {
	utils.DefaultOsProxy
}

func (f failingXcprojWrites) WriteFile(name string, data []byte, mode os.FileMode) error {
	if filepath.Base(name) == paths.XcodeProjectXcprojFileName {
		return os.ErrPermission
	}

	return f.DefaultOsProxy.WriteFile(name, data, mode)
}

func TestUnlinkXcproj_failedProjectWriteKeepsSibling(t *testing.T) {
	tmp := t.TempDir()
	projPath := writeXcprojProject(t, tmp, "App.xcodeproj", readXcprojFixture(t, "bullseye.xcproj"), map[string]string{
		"Target.xcconfig": "T = 1\n",
	})
	override := writeOverride(t, tmp)
	siblingPath := filepath.Join(tmp, paths.XcodeAppSiblingXCConfigFileName)

	_, err := Link(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath, OverrideXCConfigPath: override})
	require.NoError(t, err)
	linkedSibling := readFile(t, siblingPath)
	linkedTarget := readFile(t, filepath.Join(tmp, "Target.xcconfig"))

	_, err = Unlink(failingXcprojWrites{}, LinkParams{ProjectPath: projPath})
	require.ErrorIs(t, err, os.ErrPermission)
	require.FileExists(t, siblingPath, "the project still references the sibling")
	assert.Equal(t, linkedSibling, readFile(t, siblingPath))
	assert.Equal(t, linkedTarget, readFile(t, filepath.Join(tmp, "Target.xcconfig")))
}

func TestUnlinkXcproj_reportsUnresolvedReferences(t *testing.T) {
	const content = `{
  "configurations": [
    { "name": "Debug", "file": "Gone.xcconfig" },
    { "name": "Release", "file": "Grp" },
    { "name": "Profile", "file": "Synced/." },
    { "name": "Staging", "file": "Env.xcconfig" },
  ],
  "files": [
    { "path": "Other.swift" },
    { "kind": "group", "path": "Grp", "children": [] },
    { "kind": "folder", "path": "Synced" },
    { "path": "Env.xcconfig" },
  ],
}
`
	tmp := t.TempDir()
	projPath := writeXcprojProject(t, tmp, "App.xcodeproj", content, nil)
	require.NoError(t, os.MkdirAll(filepath.Join(tmp, "Synced"), 0o755))
	require.NoError(t, os.Symlink("Missing/Env.xcconfig", filepath.Join(tmp, "Env.xcconfig")))
	projectFile := filepath.Join(projPath, paths.XcodeProjectXcprojFileName)

	result, err := Unlink(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath})
	require.NoError(t, err)
	assert.Equal(t, []string{
		`"Gone.xcconfig" in ` + projectFile + ` ("Gone.xcconfig": no such entry in the project's files tree)`,
		`"Grp" in ` + projectFile + ` (names a group, not a file)`,
		`"Synced/." in ` + projectFile + ` (` + filepath.Join(tmp, "Synced") + ` is a directory, not an xcconfig)`,
		`"Env.xcconfig" in ` + projectFile + ` (` + filepath.Join(tmp, "Env.xcconfig") + ` is a symlink to a missing file)`,
	}, result.UnresolvedRefs)
	assert.Empty(t, result.WarnBaseRefs)
	assert.Equal(t, content, readXcproj(t, projPath))
}

func TestXcproj_ambiguousSiblingReference(t *testing.T) {
	const content = `{
  "configurations": [
    { "name": "Debug", "file": ".bitrise-build-cache.xcconfig" },
  ],
  "files": [
    { "path": ".bitrise-build-cache.xcconfig" },
    { "path": "Other.swift" },
    { "path": ".bitrise-build-cache.xcconfig" },
  ],
}
`
	tmp := t.TempDir()
	siblingPath := filepath.Join(tmp, paths.XcodeAppSiblingXCConfigFileName)
	linkedSibling := LinkBlockStart + "\n#include? \"/override.xcconfig\"\n" + LinkBlockEnd + "\n"
	projPath := writeXcprojProject(t, tmp, "App.xcodeproj", content, map[string]string{
		paths.XcodeAppSiblingXCConfigFileName: linkedSibling,
	})

	_, err := Link(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath, OverrideXCConfigPath: writeOverride(t, tmp)})
	assert.ErrorContains(t, err, "the files list has more than one top-level entry named .bitrise-build-cache.xcconfig: rename or remove all but one")
	assert.Equal(t, content, readXcproj(t, projPath))
	assert.Equal(t, linkedSibling, readFile(t, siblingPath))

	result, err := Unlink(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath})
	require.NoError(t, err)
	assert.Empty(t, result.UnresolvedRefs)
	assert.Equal(t, []string{siblingPath}, result.RemovedSiblings)
	assert.NoFileExists(t, siblingPath)
	assert.Equal(t, `{
  "configurations": [
    "Debug",
  ],
  "files": [
    { "path": "Other.swift" },
  ],
}
`, readXcproj(t, projPath))
}

func TestXcproj_ambiguousNamesakesNotTheSibling(t *testing.T) {
	const content = `{
  "configurations": [
    { "name": "Debug", "file": ".bitrise-build-cache.xcconfig" },
  ],
  "files": [
    { "path": "A/.bitrise-build-cache.xcconfig" },
    { "path": "B/.bitrise-build-cache.xcconfig" },
  ],
}
`
	tmp := t.TempDir()
	projPath := writeXcprojProject(t, tmp, "App.xcodeproj", content, nil)
	projectFile := filepath.Join(projPath, paths.XcodeProjectXcprojFileName)

	_, err := Link(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath, OverrideXCConfigPath: writeOverride(t, tmp)})
	require.ErrorContains(t, err, `name ".bitrise-build-cache.xcconfig" matches more than one entry`)
	assert.Equal(t, content, readXcproj(t, projPath))
	assert.NoFileExists(t, filepath.Join(tmp, paths.XcodeAppSiblingXCConfigFileName))

	result, err := Unlink(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath})
	require.NoError(t, err)
	assert.Equal(t, []string{
		`".bitrise-build-cache.xcconfig" in ` + projectFile + ` (name ".bitrise-build-cache.xcconfig" matches more than one entry)`,
	}, result.UnresolvedRefs)
	assert.Empty(t, result.RemovedSiblings)
	assert.Equal(t, content, readXcproj(t, projPath))
}

// TestUnlinkXcproj_orphanEntries covers target entries for configurations removed from the project after link.
func TestUnlinkXcproj_orphanEntries(t *testing.T) {
	const content = `{
  "configurations": [
    "Debug",
  ],
  "files": [
    { "path": ".bitrise-build-cache.xcconfig" },
    { "path": "Other.swift" },
    { "path": "Beta.xcconfig" },
  ],
  "targets": [
    {
      "name": "App",
      "specialized-configurations": [
        { "name": "Profile", "file": ".bitrise-build-cache.xcconfig" },
        { "name": "Staging", "file": "Gone.xcconfig" },
        { "name": "Beta", "file": "Beta.xcconfig" },
      ],
    },
  ],
}
`
	tmp := t.TempDir()
	betaPath := filepath.Join(tmp, "Beta.xcconfig")
	projPath := writeXcprojProject(t, tmp, "App.xcodeproj", content, map[string]string{
		"Beta.xcconfig": "B = 1\n" + LinkBlockStart + "\n#include? \"/override.xcconfig\"\n" + LinkBlockEnd + "\n",
	})

	result, err := Unlink(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath})
	require.NoError(t, err)
	assert.Empty(t, result.UnresolvedRefs, "an unresolvable orphan is not reported")
	assert.Equal(t, []string{betaPath}, result.WarnBaseRefs)
	assert.Equal(t, []string{betaPath}, result.ModifiedXCConfigs)
	assert.Equal(t, "B = 1\n", readFile(t, betaPath))
	unlinked := readXcproj(t, projPath)
	assert.NotContains(t, unlinked, paths.XcodeAppSiblingXCConfigFileName, "no reference to the removed files entry is left")
	assert.Equal(t, []any{
		map[string]any{"name": "Staging", "file": "Gone.xcconfig"},
		map[string]any{"name": "Beta", "file": "Beta.xcconfig"},
	}, specializedConfigs(t, unlinked))
}

func TestXcproj_siblingNamedEntryUnderAnotherBase(t *testing.T) {
	const content = `{
  "configurations": [
    { "name": "Debug", "file": ".bitrise-build-cache.xcconfig" },
  ],
  "files": [
    { "path": "<USER:X>/.bitrise-build-cache.xcconfig" },
  ],
}
`
	tmp := t.TempDir()
	siblingPath := filepath.Join(tmp, paths.XcodeAppSiblingXCConfigFileName)
	linkedSibling := LinkBlockStart + "\n#include? \"/override.xcconfig\"\n" + LinkBlockEnd + "\n"
	projPath := writeXcprojProject(t, tmp, "App.xcodeproj", content, map[string]string{
		paths.XcodeAppSiblingXCConfigFileName: linkedSibling,
	})

	_, err := Link(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath, OverrideXCConfigPath: writeOverride(t, tmp)})
	assert.ErrorContains(t, err, `xcconfig reference ".bitrise-build-cache.xcconfig": unsupported path base`)

	result, err := Unlink(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath})
	require.NoError(t, err)
	require.Len(t, result.UnresolvedRefs, 1)
	assert.Contains(t, result.UnresolvedRefs[0], "unsupported path base")
	assert.Empty(t, result.RemovedSiblings)
	assert.Equal(t, content, readXcproj(t, projPath))
	assert.Equal(t, linkedSibling, readFile(t, siblingPath))
}

func TestUnlinkXcproj_noConfigurationsIsANoOp(t *testing.T) {
	const content = `{
  "files": [
    { "path": "Other.swift" },
  ],
}
`
	tmp := t.TempDir()
	projPath := writeXcprojProject(t, tmp, "App.xcodeproj", content, nil)

	result, err := Unlink(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath})
	require.NoError(t, err)
	assert.Equal(t, UnlinkResult{}, result)
	assert.Equal(t, content, readXcproj(t, projPath))
}

func TestLinkXcproj_bareNamesInTargetList(t *testing.T) {
	const content = `{
  "configurations": [
    "Debug",
    "Release",
  ],
  "files": [
    { "path": "Other.swift" },
  ],
  "targets": [
    {
      "name": "App",
      "specialized-configurations": [
        "Debug",
      ],
      "build-phases": [
        "compile-sources",
      ],
    },
  ],
}
`
	tmp := t.TempDir()
	projPath := writeXcprojProject(t, tmp, "App.xcodeproj", content, nil)
	override := writeOverride(t, tmp)

	_, err := Link(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath, OverrideXCConfigPath: override})
	require.NoError(t, err)
	target := decodeXcproj(t, readXcproj(t, projPath))["targets"].([]any)[0].(map[string]any)
	assert.Equal(t, []any{
		map[string]any{"name": "Debug", "file": paths.XcodeAppSiblingXCConfigFileName},
		map[string]any{"name": "Release", "file": paths.XcodeAppSiblingXCConfigFileName},
	}, target[xcprojSpecializedConfigs])

	_, err = Unlink(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath})
	require.NoError(t, err)
	unlinked := readXcproj(t, projPath)
	assert.NotContains(t, unlinked, paths.XcodeAppSiblingXCConfigFileName)
	assert.NotContains(t, decodeXcproj(t, unlinked)["targets"].([]any)[0].(map[string]any), xcprojSpecializedConfigs)
}

func specializedConfigs(t *testing.T, content string) []any {
	t.Helper()

	var out []any
	for _, target := range decodeXcproj(t, content)["targets"].([]any) {
		if list, ok := target.(map[string]any)[xcprojSpecializedConfigs].([]any); ok {
			out = append(out, list...)
		}
	}

	return out
}

func TestLinkXcproj_relinkAfterAddingATarget(t *testing.T) {
	const anchor = "      },\n    },\n  ],\n  \"build-settings\": {"
	const newTarget = "      },\n    }, {\n      \"name\": \"Extra\",\n      \"product-type\": \"tool\",\n" +
		"      \"build-phases\": [\n        \"compile-sources\",\n      ],\n    },\n  ],\n  \"build-settings\": {"
	const newTargetLinked = "      },\n    }, {\n      \"name\": \"Extra\",\n      \"product-type\": \"tool\",\n" +
		"      \"specialized-configurations\": [\n" +
		"        { \"name\": \"Debug\", \"file\": \".bitrise-build-cache.xcconfig\" },\n" +
		"        { \"name\": \"Release\", \"file\": \".bitrise-build-cache.xcconfig\" },\n" +
		"      ],\n" +
		"      \"build-phases\": [\n        \"compile-sources\",\n      ],\n    },\n  ],\n  \"build-settings\": {"

	tmp := t.TempDir()
	projPath := writeXcprojProject(t, tmp, "App.xcodeproj", readXcprojFixture(t, "bullseye.xcproj"), map[string]string{
		"Target.xcconfig": "T = 1\n",
	})
	override := writeOverride(t, tmp)

	_, err := Link(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath, OverrideXCConfigPath: override})
	require.NoError(t, err)
	linked := readXcproj(t, projPath)
	require.Equal(t, 1, strings.Count(linked, anchor))
	require.NoError(t, os.WriteFile(filepath.Join(projPath, paths.XcodeProjectXcprojFileName), []byte(strings.Replace(linked, anchor, newTarget, 1)), 0o644))

	result, err := Link(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath, OverrideXCConfigPath: override})
	require.NoError(t, err)
	assert.Empty(t, result.ModifiedXCConfigs)
	assert.Empty(t, result.CreatedSiblings)
	relinked := readXcproj(t, projPath)
	assert.Equal(t, strings.Replace(linked, anchor, newTargetLinked, 1), relinked)
	assert.Equal(t, 1, strings.Count(relinked, `"path": ".bitrise-build-cache.xcconfig"`))
}

func TestUnlinkXcproj_siblingWithUserContentIsKept(t *testing.T) {
	tmp := t.TempDir()
	original := readXcprojFixture(t, "bullseye.xcproj")
	projPath := writeXcprojProject(t, tmp, "App.xcodeproj", original, map[string]string{
		"Target.xcconfig": "T = 1\n",
	})
	override := writeOverride(t, tmp)
	siblingPath := filepath.Join(tmp, paths.XcodeAppSiblingXCConfigFileName)

	_, err := Link(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath, OverrideXCConfigPath: override})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(siblingPath, []byte(readFile(t, siblingPath)+"USER_SETTING = 1\n"), 0o644))

	result, err := Unlink(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath})
	require.NoError(t, err)
	assert.Empty(t, result.RemovedSiblings)
	sibling := readFile(t, siblingPath)
	assert.Contains(t, sibling, "USER_SETTING = 1\n")
	assert.NotContains(t, sibling, LinkBlockStart)
	assert.Equal(t, original, readXcproj(t, projPath), "references to the kept sibling are removed")
}

func TestUnlinkXcproj_unreferencedSiblingEntry(t *testing.T) {
	const content = `{
  "configurations": [
    "Debug",
  ],
  "files": [
    { "path": "Other.swift" },
    { "path": "User.xcconfig" },
  ],
}
`
	const linkedDebug = `{ "name": "Debug", "file": ".bitrise-build-cache.xcconfig" }`

	t.Run("the sibling file is stripped and removed", func(t *testing.T) {
		tmp := t.TempDir()
		userPath := filepath.Join(tmp, "User.xcconfig")
		siblingPath := filepath.Join(tmp, paths.XcodeAppSiblingXCConfigFileName)
		projPath := writeXcprojProject(t, tmp, "App.xcodeproj", content, map[string]string{"User.xcconfig": "U = 1\n"})

		_, err := Link(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath, OverrideXCConfigPath: writeOverride(t, tmp)})
		require.NoError(t, err)
		linked := readXcproj(t, projPath)
		require.Equal(t, 1, strings.Count(linked, linkedDebug))
		repointed := strings.Replace(linked, linkedDebug, `{ "name": "Debug", "file": "User.xcconfig" }`, 1)
		require.NoError(t, os.WriteFile(filepath.Join(projPath, paths.XcodeProjectXcprojFileName), []byte(repointed), 0o644))

		result, err := Unlink(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath})
		require.NoError(t, err)
		assert.Equal(t, []string{siblingPath}, result.RemovedSiblings)
		assert.Equal(t, []string{userPath}, result.WarnBaseRefs)
		assert.NoFileExists(t, siblingPath)
		assert.Equal(t, "U = 1\n", readFile(t, userPath))
		assert.NotContains(t, readXcproj(t, projPath), paths.XcodeAppSiblingXCConfigFileName)
	})

	t.Run("a directory at the sibling path fails before any write", func(t *testing.T) {
		tmp := t.TempDir()
		siblingPath := filepath.Join(tmp, paths.XcodeAppSiblingXCConfigFileName)
		withEntry := strings.Replace(content, `{ "path": "Other.swift" },`, `{ "path": "Other.swift" },`+"\n    "+`{ "path": ".bitrise-build-cache.xcconfig" },`, 1)
		projPath := writeXcprojProject(t, tmp, "App.xcodeproj", withEntry, nil)
		require.NoError(t, os.Mkdir(siblingPath, 0o755))

		_, err := Unlink(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath})
		require.ErrorContains(t, err, siblingPath+" is a directory, not an xcconfig: remove it and re-run unlink")
		assert.DirExists(t, siblingPath)
		assert.Equal(t, withEntry, readXcproj(t, projPath))
	})
}

func TestUnlinkXcproj_referencedSiblingDirectoryWritesNothing(t *testing.T) {
	const bad = `{
  "configurations": [
    { "name": "Debug", "file": ".bitrise-build-cache.xcconfig" },
  ],
  "files": [
    { "path": ".bitrise-build-cache.xcconfig" },
  ],
}
`
	tmp := t.TempDir()
	healthy := writeXcprojProject(t, tmp, "Healthy.xcodeproj", readXcprojFixture(t, "bullseye.xcproj"), map[string]string{
		"Target.xcconfig": "T = 1\n",
	})
	_, err := Link(utils.DefaultOsProxy{}, LinkParams{ProjectPath: healthy, OverrideXCConfigPath: writeOverride(t, tmp)})
	require.NoError(t, err)
	linkedHealthy := readXcproj(t, healthy)
	linkedSibling := readFile(t, filepath.Join(tmp, paths.XcodeAppSiblingXCConfigFileName))
	linkedTarget := readFile(t, filepath.Join(tmp, "Target.xcconfig"))

	sub := filepath.Join(tmp, "Sub")
	badProj := writeXcprojProject(t, sub, "Bad.xcodeproj", bad, nil)
	badSibling := filepath.Join(sub, paths.XcodeAppSiblingXCConfigFileName)
	require.NoError(t, os.Mkdir(badSibling, 0o755))
	ws := writeWorkspace(t, tmp, "group:Healthy.xcodeproj", "group:Sub/Bad.xcodeproj")

	_, err = Unlink(utils.DefaultOsProxy{}, LinkParams{ProjectPath: ws})
	require.ErrorContains(t, err, badSibling+" is a directory, not an xcconfig: remove it and re-run unlink")
	assert.Equal(t, linkedHealthy, readXcproj(t, healthy))
	assert.Equal(t, linkedSibling, readFile(t, filepath.Join(tmp, paths.XcodeAppSiblingXCConfigFileName)))
	assert.Equal(t, linkedTarget, readFile(t, filepath.Join(tmp, "Target.xcconfig")))
	assert.Equal(t, bad, readXcproj(t, badProj))
	assert.DirExists(t, badSibling)
}

type failingXcprojWriteAt struct {
	utils.DefaultOsProxy
	projPath string
}

func (f failingXcprojWriteAt) WriteFile(name string, data []byte, mode os.FileMode) error {
	if name == filepath.Join(f.projPath, paths.XcodeProjectXcprojFileName) {
		return os.ErrPermission
	}

	return f.DefaultOsProxy.WriteFile(name, data, mode)
}

func TestUnlinkXcproj_sharedSiblingOutlivesAFailedProjectWrite(t *testing.T) {
	tmp := t.TempDir()
	first := writeXcprojProject(t, tmp, "First.xcodeproj", readXcprojFixture(t, "bullseye.xcproj"), map[string]string{
		"Target.xcconfig": "T = 1\n",
	})
	second := writeXcprojProject(t, tmp, "Second.xcodeproj", readXcprojFixture(t, "bullseye.xcproj"), nil)
	ws := writeWorkspace(t, tmp, "group:First.xcodeproj", "group:Second.xcodeproj")
	siblingPath := filepath.Join(tmp, paths.XcodeAppSiblingXCConfigFileName)

	_, err := Link(utils.DefaultOsProxy{}, LinkParams{ProjectPath: ws, OverrideXCConfigPath: writeOverride(t, tmp)})
	require.NoError(t, err)
	require.Contains(t, readXcproj(t, second), paths.XcodeAppSiblingXCConfigFileName)

	_, err = Unlink(failingXcprojWriteAt{projPath: second}, LinkParams{ProjectPath: ws})
	require.ErrorIs(t, err, os.ErrPermission)
	assert.Equal(t, readXcprojFixture(t, "bullseye.xcproj"), readXcproj(t, first))
	require.FileExists(t, siblingPath)

	// Re-preparing proves the second project still parses and every reference it keeps resolves to an existing file.
	unlinker, err := prepareXcprojUnlink(utils.DefaultOsProxy{}, second)
	require.NoError(t, err)
	assert.Empty(t, unlinker.unresolved)
	assert.Contains(t, unlinker.xcconfigs, siblingPath)
	for _, xcconfigPath := range unlinker.xcconfigs {
		assert.FileExists(t, xcconfigPath)
	}
}

func TestUnlinkXcproj_danglingSiblingReference(t *testing.T) {
	const dangling = `{
  "configurations": [
    { "name": "Debug", "file": ".bitrise-build-cache.xcconfig" },
  ],
  "files": [
    { "path": "Other.swift" },
  ],
}
`
	tmp := t.TempDir()
	projPath := writeXcprojProject(t, tmp, "App.xcodeproj", dangling, nil)

	result, err := Unlink(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath})
	require.NoError(t, err)
	assert.Empty(t, result.WarnBaseRefs)
	assert.Empty(t, result.RemovedSiblings, "the sibling never existed")
	assert.Equal(t, strings.Replace(dangling, `{ "name": "Debug", "file": ".bitrise-build-cache.xcconfig" },`, `"Debug",`, 1), readXcproj(t, projPath))
}

func writeWorkspace(t *testing.T, dir string, locations ...string) string {
	t.Helper()

	wsPath := filepath.Join(dir, "App.xcworkspace")
	require.NoError(t, os.MkdirAll(wsPath, 0o755))
	var refs strings.Builder
	for _, loc := range locations {
		refs.WriteString(`  <FileRef location = "` + loc + `"/>` + "\n")
	}
	contents := "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<Workspace version = \"1.0\">\n" + refs.String() + "</Workspace>\n"
	require.NoError(t, os.WriteFile(filepath.Join(wsPath, "contents.xcworkspacedata"), []byte(contents), 0o644))

	return wsPath
}

func TestLink_bothProjectFilesFailBeforeAnyWrite(t *testing.T) {
	tmp := t.TempDir()
	pbxProj := writeProject(t, tmp, "Pbx.xcodeproj", minimalPbxWithBaseRef, map[string]string{
		"Base.xcconfig": "FOO = BAR\n",
	})
	both := writeProject(t, tmp, "Both.xcodeproj", minimalPbxNoBaseRef, nil)
	require.NoError(t, os.WriteFile(filepath.Join(both, paths.XcodeProjectXcprojFileName), []byte(readXcprojFixture(t, "bullseye.xcproj")), 0o644))
	ws := writeWorkspace(t, tmp, "group:Pbx.xcodeproj", "group:Both.xcodeproj")
	override := writeOverride(t, tmp)

	_, err := Link(utils.DefaultOsProxy{}, LinkParams{ProjectPath: ws, OverrideXCConfigPath: override})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "contains both project.pbxproj and project.xcproj")
	assert.Equal(t, "FOO = BAR\n", readFile(t, filepath.Join(tmp, "Base.xcconfig")))
	assert.Equal(t, minimalPbxWithBaseRef, readFile(t, filepath.Join(pbxProj, paths.XcodeProjectPbxprojFileName)))

	_, err = Unlink(utils.DefaultOsProxy{}, LinkParams{ProjectPath: both})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "contains both project.pbxproj and project.xcproj")
}

func TestUnlink_bothProjectFilesInWorkspaceWritesNothing(t *testing.T) {
	tmp := t.TempDir()
	pbxProj := writeProject(t, tmp, "Pbx.xcodeproj", minimalPbxWithBaseRef, map[string]string{
		"Base.xcconfig": "FOO = BAR\n",
	})
	override := writeOverride(t, tmp)
	_, err := Link(utils.DefaultOsProxy{}, LinkParams{ProjectPath: pbxProj, OverrideXCConfigPath: override})
	require.NoError(t, err)
	linkedPbx := readFile(t, filepath.Join(pbxProj, paths.XcodeProjectPbxprojFileName))
	linkedBase := readFile(t, filepath.Join(tmp, "Base.xcconfig"))
	require.Contains(t, linkedBase, LinkBlockStart)

	both := writeProject(t, tmp, "Both.xcodeproj", minimalPbxNoBaseRef, nil)
	require.NoError(t, os.WriteFile(filepath.Join(both, paths.XcodeProjectXcprojFileName), []byte(readXcprojFixture(t, "bullseye.xcproj")), 0o644))
	ws := writeWorkspace(t, tmp, "group:Pbx.xcodeproj", "group:Both.xcodeproj")

	_, err = Unlink(utils.DefaultOsProxy{}, LinkParams{ProjectPath: ws})
	require.ErrorContains(t, err, "contains both project.pbxproj and project.xcproj")
	assert.Equal(t, linkedPbx, readFile(t, filepath.Join(pbxProj, paths.XcodeProjectPbxprojFileName)))
	assert.Equal(t, linkedBase, readFile(t, filepath.Join(tmp, "Base.xcconfig")))
}

func TestLink_workspaceMixesFormats(t *testing.T) {
	tmp := t.TempDir()
	writeProject(t, tmp, "Pbx.xcodeproj", minimalPbxWithBaseRef, map[string]string{
		"Base.xcconfig": "FOO = BAR\n",
	})
	sub := filepath.Join(tmp, "Json")
	original := readXcprojFixture(t, "bullseye.xcproj")
	jsonProj := writeXcprojProject(t, sub, "App.xcodeproj", original, map[string]string{
		"Target.xcconfig": "T = 1\n",
	})
	ws := writeWorkspace(t, tmp, "group:Pbx.xcodeproj", "group:Json/App.xcodeproj")
	override := writeOverride(t, tmp)

	result, err := Link(utils.DefaultOsProxy{}, LinkParams{ProjectPath: ws, OverrideXCConfigPath: override})
	require.NoError(t, err)
	assert.Equal(t, []string{filepath.Join(tmp, "Base.xcconfig"), filepath.Join(sub, "Target.xcconfig")}, result.ModifiedXCConfigs)
	assert.Equal(t, []string{filepath.Join(sub, paths.XcodeAppSiblingXCConfigFileName)}, result.CreatedSiblings)

	_, err = Unlink(utils.DefaultOsProxy{}, LinkParams{ProjectPath: ws})
	require.NoError(t, err)
	assert.Equal(t, original, readXcproj(t, jsonProj))
	assert.Equal(t, "FOO = BAR\n", readFile(t, filepath.Join(tmp, "Base.xcconfig")))
}

func TestLineBreakAndIndent(t *testing.T) {
	tests := map[string]string{
		"\n    ":             "\n    ",
		"\r\n\t\t":           "\r\n\t\t",
		" // c\n    ":        "\n    ",
		"\n  /* c */ ":       "\n  ",
		"\n  // c\n  ":       "\n  ",
		" ":                  " ",
		" /* same line */ ": " ",
	}
	for extra, want := range tests {
		assert.Equal(t, want, string(lineBreakAndIndent(hujson.Extra(extra))), "%q", extra)
	}
}

func TestXcprojResolveRef(t *testing.T) {
	const tree = `{
  "files": [
    { "path": "Top.xcconfig", "id": "ID01" },
    { "path": "Dup.xcconfig", "id": "ID02" },
    { "path": "Sub/Dup.xcconfig", "id": "ID02" },
    { "path": "<PROJECT>/Configs/Project.xcconfig" },
    { "path": "/abs/Absolute.xcconfig" },
    { "path": "<PRODUCTS>/Products.xcconfig" },
    { "path": "<SDK>/Sdk.xcconfig" },
    { "path": "<DEVELOPER>/Developer.xcconfig" },
    { "path": "<USER:MY_ROOT>/User.xcconfig" },
    { "path": "~/Home.xcconfig" },
    { "path": "Odd\\<Name.xcconfig" },
    { "path": "/abs/Odd\\\\Dir/\\<Lt.xcconfig" },
    { "path": "Real.xcconfig", "name": "Alias" },
    { "kind": "group", "path": "<PROJECT>/", "children": [ { "path": "InProject.xcconfig" } ] },
    { "kind": "folder", "path": "Synced" },
    {
      "kind": "group",
      "id": "ID03",
      "name": "Display Name",
      "path": "OnDisk",
      "children": [
        { "path": "Grouped.xcconfig" },
        { "kind": "group", "children": [ { "path": "Pathless.xcconfig" } ] },
        { "kind": "group", "name": "a/b", "path": "Slashed", "children": [ { "path": "Deep.xcconfig" } ] },
      ],
    },
  ],
}`
	const projDir = "/proj"

	root, err := hujson.Parse([]byte(tree))
	require.NoError(t, err)
	rootObj, ok := root.Value.(*hujson.Object)
	require.True(t, ok)
	files, ok := arrayOf(memberValue(rootObj, "files"))
	require.True(t, ok)
	doc := &xcprojDoc{root: root, rootObj: rootObj, files: files, projDir: projDir, byID: map[string][]*fileNode{}}
	doc.topLevel = doc.indexNodes(files, nil)

	tests := []struct {
		name    string
		ref     string
		want    string
		wantErr string
	}{
		{name: "bare name", ref: `"Top.xcconfig"`, want: "/proj/Top.xcconfig"},
		{name: "object id", ref: `"id:ID01"`, want: "/proj/Top.xcconfig"},
		{name: "duplicate object id", ref: `"id:ID02"`, wantErr: "more than one entry"},
		{name: "unknown object id", ref: `"id:NOPE"`, wantErr: errXcprojRefNotFound.Error()},
		{name: "group name differs from its path", ref: `"Display Name/Grouped.xcconfig"`, want: "/proj/OnDisk/Grouped.xcconfig"},
		{name: "group without path", ref: `[ "Display Name", "", "Pathless.xcconfig" ]`, want: "/proj/OnDisk/Pathless.xcconfig"},
		{name: "name component with a slash", ref: `[ "Display Name", { "name": "a/b" }, "Deep.xcconfig" ]`, want: "/proj/OnDisk/Slashed/Deep.xcconfig"},
		{name: "current and parent components", ref: `"Display Name/./../Display Name/Grouped.xcconfig"`, want: "/proj/OnDisk/Grouped.xcconfig"},
		{name: "parent component", ref: `[ "Display Name", "..", "Top.xcconfig" ]`, want: "/proj/Top.xcconfig"},
		{name: "climbing above the tree", ref: `"../Top.xcconfig"`, wantErr: "climbs above"},
		{name: "project base", ref: `"Project.xcconfig"`, want: "/proj/Configs/Project.xcconfig"},
		{name: "absolute path", ref: `"Absolute.xcconfig"`, want: "/abs/Absolute.xcconfig"},
		{name: "escaped path", ref: `"Odd<Name.xcconfig"`, want: "/proj/Odd<Name.xcconfig"},
		{name: "escaped absolute path", ref: `"<Lt.xcconfig"`, want: `/abs/Odd\Dir/<Lt.xcconfig`},
		{name: "file reference named by its path", ref: `"Real.xcconfig"`, want: "/proj/Real.xcconfig"},
		{name: "file reference name member is ignored", ref: `"Alias"`, wantErr: errXcprojRefNotFound.Error()},
		{name: "bare project base names nothing", ref: `[ "", "InProject.xcconfig" ]`, want: "/proj/InProject.xcconfig"},
		{name: "products base", ref: `"Products.xcconfig"`, wantErr: "unsupported path base"},
		{name: "sdk base", ref: `"Sdk.xcconfig"`, wantErr: "unsupported path base"},
		{name: "developer base", ref: `"Developer.xcconfig"`, wantErr: "unsupported path base"},
		{name: "build setting base", ref: `"User.xcconfig"`, wantErr: "unsupported path base"},
		{name: "home-relative path", ref: `"Home.xcconfig"`, wantErr: "unsupported path base"},
		{name: "into a synced folder", ref: `"Synced/Configs/Folder.xcconfig"`, want: "/proj/Synced/Configs/Folder.xcconfig"},
		{name: "a group", ref: `"Display Name"`, wantErr: "names a group, not a file"},
		{name: "a folder", ref: `"Synced"`, wantErr: "names a folder, not a file"},
		{name: "a group by id", ref: `"id:ID03"`, wantErr: "names a group, not a file"},
		{name: "anchored folder without relative path", ref: `{ "anchor": "Synced" }`, wantErr: "names a folder, not a file"},
		{name: "anchored file without relative path", ref: `{ "anchor": "id:ID01" }`, want: "/proj/Top.xcconfig"},
		{name: "anchored", ref: `{ "anchor": "Synced", "relative-path": "Configs/Anchored.xcconfig" }`, want: "/proj/Synced/Configs/Anchored.xcconfig"},
		{name: "anchored by id", ref: `{ "anchor": "id:ID01", "relative-path": [ "..", "Next.xcconfig" ] }`, want: "/proj/Next.xcconfig"},
		{name: "ambiguous", ref: `"Dup.xcconfig"`, wantErr: "matches more than one entry"},
		{name: "dangling", ref: `"Gone.xcconfig"`, wantErr: errXcprojRefNotFound.Error()},
		{name: "not a reference", ref: `42`, wantErr: "unsupported reference"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ref, err := hujson.Parse([]byte(tc.ref))
			require.NoError(t, err)

			got, err := doc.resolveRef(ref.Value)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)

				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
