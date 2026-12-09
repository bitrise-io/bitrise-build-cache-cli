//go:build unit

package buildanalyzer

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/builddb"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/buildplan"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/prefixmap"
)

const (
	regularMode = 0o100644
	dirMode     = 0o040755
)

var buildTime = time.Date(2026, 12, 7, 10, 0, 0, 123456789, time.UTC) //nolint:gochecknoglobals // a fixture

// fileValue is llbuild's ExistingInput value for a stat: kind 2, one FileInfo, 85 bytes.
func fileValue(mode, size uint64, modTime time.Time) []byte {
	value := make([]byte, 85)
	value[0] = 2
	binary.LittleEndian.PutUint32(value[1:], 1)

	for i, field := range []uint64{0, 0, mode, size, uint64(modTime.Unix()), uint64(modTime.Nanosecond())} { //nolint:gosec // a test time
		binary.LittleEndian.PutUint64(value[5+8*i:], field)
	}

	return value
}

// missingValue is llbuild's MissingInput value, its kind byte alone.
func missingValue() []byte { return []byte{3} }

// inputSnap is a build.db of the given rule values and dependencies.
func inputSnap(values map[string][]byte, deps map[string][]string) builddb.Snapshot {
	snap := builddb.Snapshot{Iteration: 2, Rules: map[string]builddb.RuleResult{}, Deps: deps}
	for key, value := range values {
		snap.Rules[key] = builddb.RuleResult{Key: key, Iteration: 2, ComputedAt: 1, Value: value}
	}

	return snap
}

func plan(manifestKeys ...string) buildplan.Manifest {
	manifest := buildplan.Manifest{Commands: map[string]buildplan.Command{}}
	for _, key := range manifestKeys {
		manifest.Commands[key] = buildplan.Command{Tool: "shell"}
	}

	return manifest
}

type statInfo struct {
	size    int64
	mode    fs.FileMode
	modTime time.Time
}

func (s statInfo) Name() string       { return "" }
func (s statInfo) Size() int64        { return s.size }
func (s statInfo) Mode() fs.FileMode  { return s.mode }
func (s statInfo) ModTime() time.Time { return s.modTime }
func (s statInfo) IsDir() bool        { return s.mode.IsDir() }
func (s statInfo) Sys() any           { return nil }

// fakeFiles serves every path as a regular file with stat and content.
func fakeFiles(stat statInfo, content string) *fileSystemMock {
	return fakeFilesChangingTo(stat, stat, content)
}

// fakeFilesChangingTo serves files whose stat reads after once read from.
func fakeFilesChangingTo(stat, after statInfo, content string) *fileSystemMock {
	return &fileSystemMock{
		StatFunc: func(string) (fs.FileInfo, error) { return stat, nil },
		OpenFunc: func(string) (statReader, error) {
			read, r := false, strings.NewReader(content)

			return &statReaderMock{
				ReadFunc: func(p []byte) (int, error) {
					read = true

					return r.Read(p)
				},
				StatFunc: func() (fs.FileInfo, error) {
					if read {
						return after, nil
					}

					return stat, nil
				},
			}, nil
		},
	}
}

func noFiles() *fileSystemMock {
	return &fileSystemMock{StatFunc: func(string) (fs.FileInfo, error) { return nil, fs.ErrNotExist }}
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))

	return hex.EncodeToString(sum[:])
}

func TestListInputFiles_ListsTheFilesThePlanRead(t *testing.T) {
	snap := inputSnap(map[string][]byte{
		"N/src/a.swift":                   fileValue(regularMode, 10, buildTime),
		"N/src/gone.h":                    missingValue(),
		"N/src/other.swift":               fileValue(regularMode, 1, buildTime),
		"N<target-A-begin>":               {1},
		"N/dd/a.o":                        fileValue(regularMode, 5, buildTime),
		"N/src/Assets.xcassets/":          {5},
		"S\x00/src/Assets.xcassets":       {5},
		"D/src/Assets.xcassets":           {4},
		"N/src/Assets.xcassets":           fileValue(dirMode, 96, buildTime),
		"N/src/Assets.xcassets/a.png":     fileValue(regularMode, 7, buildTime),
		"N/src/Assets.xcassets/Sub":       fileValue(dirMode, 64, buildTime),
		"S\x00/src/Assets.xcassets/Sub":   {5},
		"N/src/Assets.xcassets/Sub/b.png": fileValue(regularMode, 8, buildTime),
	}, map[string][]string{
		"CA":                            {"N/src/a.swift", "N/src/gone.h", "N<target-A-begin>", "N/dd/a.o"},
		"N/dd/a.o":                      {"CA"},
		"CB":                            {"N/src/a.swift", "N/src/Assets.xcassets/", "N/src/Assets.xcassets/a.png"},
		"N/src/Assets.xcassets/":        {"S\x00/src/Assets.xcassets"},
		"S\x00/src/Assets.xcassets":     {"D/src/Assets.xcassets", "N/src/Assets.xcassets/a.png", "N/src/Assets.xcassets/Sub", "S\x00/src/Assets.xcassets/Sub"},
		"D/src/Assets.xcassets":         {"N/src/Assets.xcassets"},
		"S\x00/src/Assets.xcassets/Sub": {"N/src/Assets.xcassets/Sub/b.png"},
		"COtherPlan":                    {"N/src/other.swift"},
	})
	report := &Report{}
	files := noFiles()

	err := ListInputFiles(t.Context(), report, snap, plan("A", "B"), InputFileOptions{
		Roots: prefixmap.Roots{ProjectDir: "/src", DerivedDataPath: "/dd"},
		files: files,
	})

	require.NoError(t, err)
	assert.Equal(t, []InputFile{
		{Path: "/src/Assets.xcassets", Mode: dirMode, Size: 96, ModTime: buildTime, Readers: 1},
		{Path: "/src/Assets.xcassets/Sub", Mode: dirMode, Size: 64, ModTime: buildTime, Readers: 1},
		{Path: "/src/Assets.xcassets/Sub/b.png", Mode: regularMode, Size: 8, ModTime: buildTime, Readers: 1},
		{Path: "/src/Assets.xcassets/a.png", Mode: regularMode, Size: 7, ModTime: buildTime, Readers: 1},
		{Path: "/src/a.swift", Mode: regularMode, Size: 10, ModTime: buildTime, Readers: 2},
		{Path: "/src/gone.h", Readers: 1, Missing: true},
	}, report.InputFiles, "a.png counts B once, read directly and through the tree")
	assert.False(t, report.InputFilesTruncated)
	assert.False(t, report.InputFileHashesIncomplete)
	assert.Len(t, files.StatCalls(), 3, "only the regular files are hashed")
}

func TestListInputFiles_SkipsAnEmptyKeyInATree(t *testing.T) {
	snap := inputSnap(map[string][]byte{"N/src/d/a": fileValue(regularMode, 1, buildTime)}, map[string][]string{
		"CA":          {"N/src/d/"},
		"N/src/d/":    {"S\x00/src/d"},
		"S\x00/src/d": {"", "N/src/d/a"},
	})
	report := &Report{}

	err := ListInputFiles(t.Context(), report, snap, plan("A"), InputFileOptions{files: noFiles()})

	require.NoError(t, err)
	assert.Equal(t, []InputFile{{Path: "/src/d/a", Mode: regularMode, Size: 1, ModTime: buildTime, Readers: 1}}, report.InputFiles)
}

func TestListInputFiles_LeavesOutXcodeAndToolchainFiles(t *testing.T) {
	paths := []string{
		"/Applications/Xcode-26.2.app/Contents/Developer/Platforms/MacOSX.platform/Developer/SDKs/MacOSX.sdk/usr/include/stdio.h",
		"/Users/x/Library/Developer/Toolchains/io.bitrise.cas.xctoolchain/usr/lib/swift/a.swiftmodule",
		"/Library/Developer/Toolchains/swift-6.2.xctoolchain/usr/bin/swiftc",
		"/Users/x/app/DerivedData/SourcePackages/checkouts/pkg/Package.swift",
		"/Users/x/app/Sources/App.swift",
		"/Users/x/Library/Developer/Xcode/DerivedData/ModuleCache.noindex/a.pcm",
		"/Users/x/app/Vendor/fake.xctoolchainx/a.h",
	}
	values := map[string][]byte{}
	for _, path := range paths {
		values["N"+path] = fileValue(regularMode, 1, buildTime)
	}
	deps := map[string][]string{}
	for key := range values {
		deps["CA"] = append(deps["CA"], key)
	}
	report := &Report{}

	err := ListInputFiles(t.Context(), report, inputSnap(values, deps), plan("A"), InputFileOptions{
		Roots: prefixmap.Roots{Home: "/Users/x", ProjectDir: "/Users/x/app", DerivedDataPath: "/Users/x/app/DerivedData"},
		files: noFiles(),
	})

	require.NoError(t, err)
	listed := make([]string, 0, len(report.InputFiles))
	for _, file := range report.InputFiles {
		listed = append(listed, file.Path)
	}
	assert.Equal(t, []string{
		"/Users/x/Library/Developer/Xcode/DerivedData/ModuleCache.noindex/a.pcm",
		"/Users/x/app/DerivedData/SourcePackages/checkouts/pkg/Package.swift",
		"/Users/x/app/Sources/App.swift",
		"/Users/x/app/Vendor/fake.xctoolchainx/a.h",
	}, listed)
}

func TestListInputFiles_AddsTheContainersPackageResolved(t *testing.T) {
	for name, tc := range map[string]struct{ container, resolved string }{
		"a project":       {"App.xcodeproj", "App.xcodeproj/project.xcworkspace/xcshareddata/swiftpm/Package.resolved"},
		"a workspace":     {"App.xcworkspace", "App.xcworkspace/xcshareddata/swiftpm/Package.resolved"},
		"a Swift package": {"pkg", "pkg/Package.resolved"},
	} {
		t.Run(name, func(t *testing.T) {
			project := t.TempDir()
			resolved := filepath.Join(project, tc.resolved)
			require.NoError(t, os.MkdirAll(filepath.Dir(resolved), 0o755))
			require.NoError(t, os.WriteFile(resolved, []byte("pins"), 0o600))
			info, err := os.Stat(resolved)
			require.NoError(t, err)
			source := filepath.Join(project, "z.swift")
			snap := inputSnap(map[string][]byte{"N" + source: missingValue()}, map[string][]string{"CA": {"N" + source}})
			roots := prefixmap.Roots{ProjectDir: project}
			report := &Report{Build: BuildMeta{FinishedAt: info.ModTime()}}

			err = ListInputFiles(t.Context(), report, snap, plan("A"), InputFileOptions{
				Roots:     roots,
				Container: filepath.Join(project, tc.container),
			})

			require.NoError(t, err)
			report.NormalizePaths(roots)
			assert.Equal(t, []InputFile{
				{Path: "/^src/" + tc.resolved, Size: 4, ModTime: info.ModTime().UTC(), Mode: 0o100600, SHA256: sha256Hex("pins")},
				{Path: "/^src/z.swift", Readers: 1, Missing: true},
			}, report.InputFiles)
			body, err := json.Marshal(report.InputFiles[0])
			require.NoError(t, err)
			assert.Contains(t, string(body), `"readers":0`, "no readers marks it")
		})
	}
}

func TestListInputFiles_NoPackageResolvedRowWithoutTheFile(t *testing.T) {
	project := t.TempDir()
	container := filepath.Join(project, "App.xcodeproj")
	require.NoError(t, os.MkdirAll(container, 0o755))
	report := &Report{}

	err := ListInputFiles(t.Context(), report, inputSnap(nil, nil), plan("A"), InputFileOptions{
		Roots:     prefixmap.Roots{ProjectDir: project},
		Container: container,
	})

	require.NoError(t, err)
	assert.Empty(t, report.InputFiles)
}

func TestListInputFiles_NoPackageResolvedRowOutsideTheProject(t *testing.T) {
	for name, roots := range map[string]prefixmap.Roots{
		"no project dir":               {Home: "/Users/x"},
		"a project dir not holding it": {Home: "/Users/x", ProjectDir: "/src"},
	} {
		t.Run(name, func(t *testing.T) {
			files := fakeFiles(statInfo{size: 4, mode: 0o644, modTime: buildTime}, "pins")
			report := &Report{}

			err := ListInputFiles(t.Context(), report, inputSnap(nil, nil), plan("A"), InputFileOptions{
				Roots:     roots,
				Container: "/Users/x/App.xcodeproj",
				files:     files,
			})

			require.NoError(t, err)
			assert.Empty(t, report.InputFiles)
			assert.Empty(t, files.StatCalls())
		})
	}
}

func TestListInputFiles_HashesNoPackageResolvedWrittenAfterTheBuild(t *testing.T) {
	for name, tc := range map[string]struct {
		finishedAt time.Time
		sha256     string
	}{
		"written before the build ended": {buildTime.Add(time.Second), sha256Hex("pins")},
		"written as the build ended":     {buildTime, sha256Hex("pins")},
		"written after the build ended":  {buildTime.Add(-time.Second), ""},
		"no build end":                   {time.Time{}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			report := &Report{Build: BuildMeta{FinishedAt: tc.finishedAt}}

			err := ListInputFiles(t.Context(), report, inputSnap(nil, nil), plan("A"), InputFileOptions{
				Roots:     prefixmap.Roots{ProjectDir: "/src"},
				Container: "/src/pkg",
				files:     fakeFiles(statInfo{size: 4, mode: 0o644, modTime: buildTime}, "pins"),
			})

			require.NoError(t, err)
			assert.Equal(t, []InputFile{
				{Path: "/src/pkg/Package.resolved", Size: 4, ModTime: buildTime, Mode: regularMode, SHA256: tc.sha256},
			}, report.InputFiles)
			assert.False(t, report.InputFileHashesIncomplete)
		})
	}
}

func TestListInputFiles_APackageResolvedACommandReadKeepsItsRow(t *testing.T) {
	resolved := "/src/pkg/Package.resolved"
	snap := inputSnap(map[string][]byte{"N" + resolved: fileValue(regularMode, 4, buildTime)}, map[string][]string{"CA": {"N" + resolved}})
	report := &Report{}

	err := ListInputFiles(t.Context(), report, snap, plan("A"), InputFileOptions{
		Roots:     prefixmap.Roots{ProjectDir: "/src"},
		Container: "/src/pkg",
		files:     fakeFiles(statInfo{size: 4, mode: 0o644, modTime: buildTime}, "pins"),
	})

	require.NoError(t, err)
	assert.Equal(t, []InputFile{
		{Path: resolved, Mode: regularMode, Size: 4, ModTime: buildTime, SHA256: sha256Hex("pins"), Readers: 1},
	}, report.InputFiles)
}

func TestListInputFiles_HashesProjectRegularFilesWithTheirBuildStat(t *testing.T) {
	root := t.TempDir()
	project, derived, other := filepath.Join(root, "app"), filepath.Join(root, "dd"), filepath.Join(root, "other")
	write := func(path, content string) []byte {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		info, err := os.Stat(path)
		require.NoError(t, err)

		return fileValue(regularMode, uint64(info.Size()), info.ModTime()) //nolint:gosec // a test file's size
	}
	same := filepath.Join(project, "same.swift")
	touched := filepath.Join(project, "touched.swift")
	resized := filepath.Join(project, "resized.swift")
	values := map[string][]byte{
		"N" + same:                           write(same, "same"),
		"N" + touched:                        write(touched, "touched"),
		"N" + resized:                        write(resized, "resized"),
		"N" + project:                        fileValue(dirMode, 0, buildTime),
		"N" + filepath.Join(derived, "a.o"):  write(filepath.Join(derived, "a.o"), "derived"),
		"N" + filepath.Join(other, "a.h"):    write(filepath.Join(other, "a.h"), "other"),
		"N" + filepath.Join(project, "gone"): missingValue(),
	}
	require.NoError(t, os.Chtimes(touched, buildTime, buildTime))
	require.NoError(t, os.WriteFile(resized, []byte("resized and longer"), 0o600))
	stat := builddb.DecodeFileInfo(values["N"+resized])
	require.NoError(t, os.Chtimes(resized, stat.ModTime, stat.ModTime), "only the size differs")
	deps := map[string][]string{}
	for key := range values {
		deps["CA"] = append(deps["CA"], key)
	}
	report := &Report{}

	err := ListInputFiles(t.Context(), report, inputSnap(values, deps), plan("A"), InputFileOptions{
		Roots: prefixmap.Roots{ProjectDir: project, DerivedDataPath: derived},
	})

	require.NoError(t, err)
	hashes := map[string]string{}
	for _, file := range report.InputFiles {
		hashes[file.Path] = file.SHA256
	}
	assert.Equal(t, map[string]string{
		same:                           sha256Hex("same"),
		touched:                        "",
		resized:                        "",
		project:                        "",
		filepath.Join(derived, "a.o"):  "",
		filepath.Join(other, "a.h"):    "",
		filepath.Join(project, "gone"): "",
	}, hashes)
}

func TestListInputFiles_DropsAHashWhenTheFileChangesWhileRead(t *testing.T) {
	stat := statInfo{size: 4, mode: 0o644, modTime: buildTime}
	values := map[string][]byte{"N/src/a.swift": fileValue(regularMode, 4, buildTime)}
	deps := map[string][]string{"CA": {"N/src/a.swift"}}

	for name, after := range map[string]statInfo{
		"unchanged":         stat,
		"a later mtime":     {size: 4, mode: 0o644, modTime: buildTime.Add(time.Nanosecond)},
		"another size":      {size: 5, mode: 0o644, modTime: buildTime},
		"no longer regular": {size: 4, mode: fs.ModeDir, modTime: buildTime},
	} {
		t.Run(name, func(t *testing.T) {
			files := fakeFilesChangingTo(stat, after, "abcd")
			report := &Report{}

			err := ListInputFiles(t.Context(), report, inputSnap(values, deps), plan("A"), InputFileOptions{
				Roots: prefixmap.Roots{ProjectDir: "/src"},
				files: files,
			})

			require.NoError(t, err)
			want := ""
			if after == stat {
				want = sha256Hex("abcd")
			}
			assert.Equal(t, want, report.InputFiles[0].SHA256)
			assert.False(t, report.InputFileHashesIncomplete)
		})
	}
}

func TestHashInputFile_ReadsNoFileReplacedBeforeTheOpen(t *testing.T) {
	file := InputFile{Path: "/src/a.swift", Mode: regularMode, Size: 4, ModTime: buildTime}
	opened := &statReaderMock{
		ReadFunc: func([]byte) (int, error) { return 0, io.EOF },
		StatFunc: func() (fs.FileInfo, error) { return statInfo{size: 4, mode: fs.ModeNamedPipe, modTime: buildTime}, nil },
	}
	files := &fileSystemMock{
		StatFunc: func(string) (fs.FileInfo, error) { return statInfo{size: 4, mode: 0o644, modTime: buildTime}, nil },
		OpenFunc: func(string) (statReader, error) { return opened, nil },
	}

	_, err := hashInputFile(t.Context(), files, file)

	require.ErrorIs(t, err, errInputFileChanged)
	assert.Empty(t, opened.ReadCalls())
}

func TestHashInputFile_AFIFOSwappedInDoesNotBlockTheOpen(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "a.swift")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))
	file := InputFile{Path: fifo, Mode: regularMode, Size: 4, ModTime: buildTime}
	files := &fileSystemMock{
		StatFunc: func(string) (fs.FileInfo, error) { return statInfo{size: 4, mode: 0o644, modTime: buildTime}, nil },
		OpenFunc: osFiles{}.Open,
	}
	done := make(chan error, 1)

	go func() {
		_, err := hashInputFile(t.Context(), files, file)
		done <- err
	}()

	select {
	case err := <-done:
		require.ErrorIs(t, err, errInputFileChanged)
	case <-time.After(5 * time.Second):
		t.Fatal("opening the FIFO blocked")
	}
}

func TestListInputFiles_OpensNoFileWhoseStatDiffers(t *testing.T) {
	files := fakeFiles(statInfo{size: 4, mode: 0o644, modTime: buildTime.Add(time.Second)}, "abcd")
	report := &Report{}

	err := ListInputFiles(t.Context(), report,
		inputSnap(map[string][]byte{"N/src/a.swift": fileValue(regularMode, 4, buildTime)}, map[string][]string{"CA": {"N/src/a.swift"}}),
		plan("A"), InputFileOptions{Roots: prefixmap.Roots{ProjectDir: "/src"}, files: files})

	require.NoError(t, err)
	assert.Empty(t, report.InputFiles[0].SHA256)
	assert.Empty(t, files.OpenCalls())
}

func TestListInputFiles_HashesOnlyTheRowsTheCapKeeps(t *testing.T) {
	values := map[string][]byte{}
	deps := map[string][]string{}
	for i := range maxInputFiles + 1 {
		key := fmt.Sprintf("N/src/%05d.swift", i)
		values[key] = fileValue(regularMode, 4, buildTime)
		deps["CA"] = append(deps["CA"], key)
	}
	files := fakeFiles(statInfo{size: 4, mode: 0o644, modTime: buildTime}, "abcd")
	report := &Report{}

	err := ListInputFiles(t.Context(), report, inputSnap(values, deps), plan("A"), InputFileOptions{
		Roots:      prefixmap.Roots{ProjectDir: "/src"},
		HashBudget: time.Minute,
		files:      files,
	})

	require.NoError(t, err)
	require.Len(t, report.InputFiles, maxInputFiles)
	assert.Equal(t, fmt.Sprintf("/src/%05d.swift", maxInputFiles-1), report.InputFiles[maxInputFiles-1].Path)
	assert.Len(t, files.StatCalls(), maxInputFiles)
}

func TestListInputFiles_HashesNoFileOverTheSizeCap(t *testing.T) {
	big := uint64(maxHashedFileSize + 1)
	files := fakeFiles(statInfo{size: int64(big), mode: 0o644, modTime: buildTime}, "")
	report := &Report{}

	err := ListInputFiles(t.Context(), report,
		inputSnap(map[string][]byte{"N/src/big.bin": fileValue(regularMode, big, buildTime)}, map[string][]string{"CA": {"N/src/big.bin"}}),
		plan("A"), InputFileOptions{Roots: prefixmap.Roots{ProjectDir: "/src"}, files: files})

	require.NoError(t, err)
	assert.Empty(t, report.InputFiles[0].SHA256)
	assert.Empty(t, files.StatCalls())
}

func TestListInputFiles_CapsTheRowsByClassThenPath(t *testing.T) {
	values := map[string][]byte{}
	add := func(path string) {
		values["N"+path] = fileValue(regularMode, 4, buildTime)
	}
	for i := range maxInputFiles {
		add(fmt.Sprintf("/dd/%05d.o", i))
	}
	for _, path := range []string{"/src/z.swift", "/src/y.swift", "/usr/include/a.h", "/aaa/first-by-path.h"} {
		add(path)
	}
	deps := map[string][]string{}
	for key := range values {
		deps["CA"] = append(deps["CA"], key)
	}
	files := fakeFiles(statInfo{size: 4, mode: 0o644, modTime: buildTime}, "abcd")
	report := &Report{}

	err := ListInputFiles(t.Context(), report, inputSnap(values, deps), plan("A"), InputFileOptions{
		Roots: prefixmap.Roots{ProjectDir: "/src", DerivedDataPath: "/dd"},
		files: files,
	})

	require.NoError(t, err)
	require.Len(t, report.InputFiles, maxInputFiles)
	assert.True(t, report.InputFilesTruncated)
	assert.Equal(t, "/dd/00000.o", report.InputFiles[0].Path, "the other files went first")
	assert.Equal(t, fmt.Sprintf("/dd/%05d.o", maxInputFiles-3), report.InputFiles[maxInputFiles-3].Path, "the last derived files by path went")
	assert.Equal(t, []InputFile{
		{Path: "/src/y.swift", Mode: regularMode, Size: 4, ModTime: buildTime, SHA256: sha256Hex("abcd"), Readers: 1},
		{Path: "/src/z.swift", Mode: regularMode, Size: 4, ModTime: buildTime, SHA256: sha256Hex("abcd"), Readers: 1},
	}, report.InputFiles[maxInputFiles-2:])
	assert.Len(t, files.StatCalls(), 2, "only the kept project files are hashed")
}

func TestListInputFiles_TheCapKeepsThePackageResolvedRow(t *testing.T) {
	values := map[string][]byte{}
	deps := map[string][]string{}
	for i := range maxInputFiles {
		key := fmt.Sprintf("N/repo/Modules/%05d.swift", i)
		values[key] = missingValue()
		deps["CA"] = append(deps["CA"], key)
	}
	report := &Report{Build: BuildMeta{FinishedAt: buildTime}}

	err := ListInputFiles(t.Context(), report, inputSnap(values, deps), plan("A"), InputFileOptions{
		Roots:     prefixmap.Roots{ProjectDir: "/repo"},
		Container: "/repo/App.xcodeproj",
		files:     fakeFiles(statInfo{size: 4, mode: 0o644, modTime: buildTime}, "pins"),
	})

	require.NoError(t, err)
	require.Len(t, report.InputFiles, maxInputFiles)
	assert.True(t, report.InputFilesTruncated)
	assert.Equal(t, InputFile{
		Path:    "/repo/App.xcodeproj/project.xcworkspace/xcshareddata/swiftpm/Package.resolved",
		Size:    4,
		ModTime: buildTime,
		Mode:    regularMode,
		SHA256:  sha256Hex("pins"),
	}, report.InputFiles[0])
	assert.Equal(t, fmt.Sprintf("/repo/Modules/%05d.swift", maxInputFiles-2), report.InputFiles[maxInputFiles-1].Path, "the last read file by path went")
}

func TestListInputFiles_TheCapKeepsAPackageResolvedACommandRead(t *testing.T) {
	resolved := "/repo/ios/App.xcodeproj/project.xcworkspace/xcshareddata/swiftpm/Package.resolved"
	values := map[string][]byte{"N" + resolved: fileValue(regularMode, 4, buildTime)}
	deps := map[string][]string{"CA": {"N" + resolved}}
	for i := range maxInputFiles {
		key := fmt.Sprintf("N/repo/Modules/%05d.swift", i)
		values[key] = missingValue()
		deps["CA"] = append(deps["CA"], key)
	}
	report := &Report{Build: BuildMeta{FinishedAt: buildTime}}

	err := ListInputFiles(t.Context(), report, inputSnap(values, deps), plan("A"), InputFileOptions{
		Roots:     prefixmap.Roots{ProjectDir: "/repo"},
		Container: "/repo/ios/App.xcodeproj",
		files:     fakeFiles(statInfo{size: 4, mode: 0o644, modTime: buildTime}, "pins"),
	})

	require.NoError(t, err)
	require.Len(t, report.InputFiles, maxInputFiles)
	assert.True(t, report.InputFilesTruncated)
	assert.Equal(t, InputFile{
		Path: resolved, Mode: regularMode, Size: 4, ModTime: buildTime, SHA256: sha256Hex("pins"), Readers: 1,
	}, report.InputFiles[maxInputFiles-1])
}

func TestListInputFiles_KeepsTheRowsUnhashedPastTheBudget(t *testing.T) {
	stat := statInfo{size: 4, mode: 0o644, modTime: buildTime}

	for _, count := range []int{1, 20} {
		t.Run(fmt.Sprintf("%d files", count), func(t *testing.T) {
			files := &fileSystemMock{
				StatFunc: func(string) (fs.FileInfo, error) { return stat, nil },
				OpenFunc: func(string) (statReader, error) {
					return &statReaderMock{
						// A file that never ends.
						ReadFunc: func(p []byte) (int, error) {
							time.Sleep(5 * time.Millisecond)

							return copy(p, "abcd"), nil
						},
						StatFunc: func() (fs.FileInfo, error) { return stat, nil },
					}, nil
				},
			}
			values := map[string][]byte{}
			deps := map[string][]string{}
			for i := range count {
				key := fmt.Sprintf("N/src/%02d.swift", i)
				values[key] = fileValue(regularMode, 4, buildTime)
				deps["CA"] = append(deps["CA"], key)
			}
			report := &Report{}

			err := ListInputFiles(t.Context(), report, inputSnap(values, deps), plan("A"), InputFileOptions{
				Roots:      prefixmap.Roots{ProjectDir: "/src"},
				HashBudget: 30 * time.Millisecond,
				files:      files,
			})

			require.NoError(t, err)
			assert.Len(t, report.InputFiles, count)
			assert.True(t, report.InputFileHashesIncomplete)
			for _, file := range report.InputFiles {
				assert.Empty(t, file.SHA256, file.Path)
			}
			assert.LessOrEqual(t, len(files.OpenCalls()), maxHashWorkers, "no file is opened once the budget ran out")
		})
	}
}

func TestListInputFiles_ACtxErrorLeavesTheReportUntouched(t *testing.T) {
	values := map[string][]byte{"N/src/a.swift": fileValue(regularMode, 4, buildTime)}
	deps := map[string][]string{"CA": {"N/src/a.swift"}}
	stat := statInfo{size: 4, mode: 0o644, modTime: buildTime}

	for name, cancelAt := range map[string]string{"before the listing": "list", "while hashing": "hash"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if cancelAt == "list" {
				cancel()
			}
			files := &fileSystemMock{
				StatFunc: func(string) (fs.FileInfo, error) { return stat, nil },
				OpenFunc: func(string) (statReader, error) {
					return &statReaderMock{
						ReadFunc: func(p []byte) (int, error) {
							cancel()

							return copy(p, "abcd"), nil
						},
						StatFunc: func() (fs.FileInfo, error) { return stat, nil },
					}, nil
				},
			}
			before := []InputFile{{Path: "/kept"}}
			report := &Report{InputFiles: before, InputFilesTruncated: true}

			err := ListInputFiles(ctx, report, inputSnap(values, deps), plan("A"), InputFileOptions{
				Roots: prefixmap.Roots{ProjectDir: "/src"},
				files: files,
			})

			require.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, before, report.InputFiles)
			assert.True(t, report.InputFilesTruncated)
			assert.False(t, report.InputFileHashesIncomplete)
		})
	}
}
