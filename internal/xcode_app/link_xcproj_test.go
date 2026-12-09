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

			_, err = Unlink(utils.DefaultOsProxy{}, LinkParams{ProjectPath: projPath})
			require.NoError(t, err)
			assert.Equal(t, original, readXcproj(t, projPath))
			assert.NoFileExists(t, filepath.Join(tmp, paths.XcodeAppSiblingXCConfigFileName))
			for relPath, body := range tc.files {
				assert.Equal(t, body, readFile(t, filepath.Join(tmp, relPath)), relPath)
			}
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
    { "kind": "folder", "path": "Synced" },
    {
      "kind": "group",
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
		{name: "products base", ref: `"Products.xcconfig"`, wantErr: "unsupported path base"},
		{name: "sdk base", ref: `"Sdk.xcconfig"`, wantErr: "unsupported path base"},
		{name: "developer base", ref: `"Developer.xcconfig"`, wantErr: "unsupported path base"},
		{name: "build setting base", ref: `"User.xcconfig"`, wantErr: "unsupported path base"},
		{name: "home-relative path", ref: `"Home.xcconfig"`, wantErr: "unsupported path base"},
		{name: "into a synced folder", ref: `"Synced/Configs/Folder.xcconfig"`, want: "/proj/Synced/Configs/Folder.xcconfig"},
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
