//go:build unit

package wrapperless

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildrequest"
)

func TestClassifyPrimary_RealXcodeRequests(t *testing.T) {
	for _, tc := range []struct {
		fixture string
		want    PrimaryAction
		ok      bool
	}{
		{"build", PrimaryActionBuild, true},
		{"ide-dark-build", "", false},
		{"indexbuild", "", false},
		{"archive", PrimaryActionArchive, true},
		{"archive-pkg", PrimaryActionArchive, true},
		{"analyze", PrimaryActionAnalyze, true},
		{"test", PrimaryActionBuild, true},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			info, err := buildrequest.Load(filepath.Join(buildRequestFixtures, tc.fixture))
			require.NoError(t, err)

			got, ok := classifyPrimary(info)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestClassifyPrimary_Synthetic(t *testing.T) {
	for _, tc := range []struct {
		name string
		info buildrequest.Info
		want PrimaryAction
		ok   bool
	}{
		{"archive with qos is not primary", buildrequest.Info{Action: "install", SchemeCommand: "archive", QoS: "default"}, "", false},
		{"analyzer override on dark build is not primary", buildrequest.Info{Action: "build", QoS: "default", RunStaticAnalyzer: "YES"}, "", false},
		{"analyzer override disabled stays build", buildrequest.Info{Action: "build", RunStaticAnalyzer: "NO"}, PrimaryActionBuild, true},
		{"non-install under archive is not primary", buildrequest.Info{Action: "clean", SchemeCommand: "archive"}, "", false},
		{"install outside archive is not primary", buildrequest.Info{Action: "install", SchemeCommand: "launch"}, "", false},
		{"legacy archive action", buildrequest.Info{Action: "archive"}, PrimaryActionArchive, true},
		{"legacy test action", buildrequest.Info{Action: "test"}, PrimaryActionTest, true},
		{"legacy analyze action", buildrequest.Info{Action: "analyze"}, PrimaryActionAnalyze, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := classifyPrimary(tc.info)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestRootForXCBuildDataPath(t *testing.T) {
	const (
		root = "/Users/dev/Library/Developer/Xcode/DerivedData/Nuke-abc"
		hex  = "73914a4f8b2ea36cdcca0fda44f2df78"
	)

	for _, tc := range []struct {
		name, dir, wantRoot, wantScheme string
		wantOK                          bool
	}{
		{"build", standardXCBuildDataDir(root, hex), root, "", true},
		{"index", filepath.Join(root, "Index.noindex", "Build", "Intermediates.noindex", "XCBuildData", hex+".xcbuilddata"), root, "", true},
		{"archive", archiveXCBuildDataDir(root, "PkgProbe", hex), root, "PkgProbe", true},
		{"archive scheme named like the build-files dir", archiveXCBuildDataDir(root, "IntermediateBuildFilesPath", hex), root, "IntermediateBuildFilesPath", true},
		{"stray build-request dir", filepath.Join(root, "SourcePackages", "checkouts", "foo", "testdata", "build"), "", "", false},
		{"unknown xcbuilddata layout", filepath.Join(root, "Previews", "XCBuildData", hex+".xcbuilddata"), "", "", false},
		{"xcbuilddata at fs root", "/x.xcbuilddata", "", "", false},
		{"intermediates not under Build", filepath.Join(root, "Build", "Intermediates.noindex", "Previews", "App", "Intermediates.noindex", "XCBuildData", hex+".xcbuilddata"), "", "", false},
		{"non-xcbuilddata dir under XCBuildData", filepath.Join(root, "Build", "Intermediates.noindex", "XCBuildData", "PIFCache"), "", "", false},
		{"archive under index", filepath.Join(root, "Index.noindex", "Build", "Intermediates.noindex", "ArchiveIntermediates", "Nuke", "IntermediateBuildFilesPath", "XCBuildData", hex+".xcbuilddata"), "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotRoot, gotScheme, gotOK := rootForXCBuildDataPath(tc.dir)
			assert.Equal(t, tc.wantOK, gotOK)
			assert.Equal(t, tc.wantRoot, gotRoot)
			assert.Equal(t, tc.wantScheme, gotScheme)
		})
	}
}

func TestDDWatcher_End_RealArchiveAndAnalyzeManifests(t *testing.T) {
	for _, tc := range []struct {
		fixture, wantUID, wantScheme string
		want                         PrimaryAction
	}{
		{"archive", "05A68062-2088-48DA-B8C4-B48978DA2F9A", "Nuke", PrimaryActionArchive},
		{"archive-pkg", "38D450F6-8E44-4C4A-AB4F-38C1A26D848F", "PkgProbe", PrimaryActionArchive},
		{"analyze", "BCCDADFA-3CA0-4502-BFC6-B155DF96A839", "Nuke", PrimaryActionAnalyze},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			body, err := os.ReadFile(filepath.Join("testdata", "manifests", tc.fixture+".plist"))
			require.NoError(t, err)

			fakeHome := t.TempDir()
			root := filepath.Join(fakeHome, "Library", "Developer", "Xcode", "DerivedData", "Nuke-abc")

			src := newFakeEventSource()
			ends := make(chan End, 4)

			w := &DDWatcher{
				HomeDir:   fakeHome,
				OnEnd:     func(e End) { ends <- e },
				NewSource: func() (DirEventSource, error) { return src, nil },
				Now:       func() time.Time { return cfEpoch },
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			require.NoError(t, w.Start(ctx))

			path := writeManifest(t, root, string(body))
			src.events <- Event{Path: path, Op: EventWrite}

			got := waitForEnd(t, ends)
			assert.Equal(t, tc.wantUID, got.UniqueIdentifier)
			assert.Equal(t, tc.want, got.Action)
			assert.Equal(t, tc.wantScheme, got.Scheme)
			assert.True(t, got.Success)

			w.Close()
		})
	}
}
