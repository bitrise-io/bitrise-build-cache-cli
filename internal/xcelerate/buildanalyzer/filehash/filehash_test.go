//go:build unit

package filehash

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const regularMode = 0o100644

var buildTime = time.Date(2026, 12, 7, 10, 0, 0, 123456789, time.UTC) //nolint:gochecknoglobals // a fixture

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
func fakeFiles(stat statInfo, content string) *FileSystemMock {
	return fakeFilesChangingTo(stat, stat, content)
}

// fakeFilesChangingTo serves files whose stat reads after once read from.
func fakeFilesChangingTo(stat, after statInfo, content string) *FileSystemMock {
	return &FileSystemMock{
		StatFunc: func(string) (fs.FileInfo, error) { return stat, nil },
		OpenFunc: func(string) (File, error) {
			read, r := false, strings.NewReader(content)

			return &FileMock{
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

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))

	return hex.EncodeToString(sum[:])
}

func later() time.Time { return time.Now().Add(time.Minute) }

func TestHashAll_DropsAHashWhenTheFileChangesWhileRead(t *testing.T) {
	stat := statInfo{size: 4, mode: 0o644, modTime: buildTime}
	want := []Want{{Path: "/src/a.swift", Size: 4, ModTime: buildTime}}

	for name, after := range map[string]statInfo{
		"unchanged":         stat,
		"a later mtime":     {size: 4, mode: 0o644, modTime: buildTime.Add(time.Nanosecond)},
		"another size":      {size: 5, mode: 0o644, modTime: buildTime},
		"no longer regular": {size: 4, mode: fs.ModeDir, modTime: buildTime},
	} {
		t.Run(name, func(t *testing.T) {
			files := fakeFilesChangingTo(stat, after, "abcd")

			sums, incomplete, err := HashAll(t.Context(), files, want, later())

			require.NoError(t, err)
			wantSum := ""
			if after == stat {
				wantSum = sha256Hex("abcd")
			}
			assert.Equal(t, []string{wantSum}, sums)
			assert.False(t, incomplete)
		})
	}
}

func TestHashInputFile_ReadsNoFileReplacedBeforeTheOpen(t *testing.T) {
	want := Want{Path: "/src/a.swift", Size: 4, ModTime: buildTime}
	opened := &FileMock{
		ReadFunc: func([]byte) (int, error) { return 0, io.EOF },
		StatFunc: func() (fs.FileInfo, error) { return statInfo{size: 4, mode: fs.ModeNamedPipe, modTime: buildTime}, nil },
	}
	files := &FileSystemMock{
		StatFunc: func(string) (fs.FileInfo, error) { return statInfo{size: 4, mode: 0o644, modTime: buildTime}, nil },
		OpenFunc: func(string) (File, error) { return opened, nil },
	}

	_, err := hashInputFile(t.Context(), files, want)

	require.ErrorIs(t, err, errInputFileChanged)
	assert.Empty(t, opened.ReadCalls())
}

func TestHashInputFile_AFIFOSwappedInDoesNotBlockTheOpen(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "a.swift")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))
	want := Want{Path: fifo, Size: 4, ModTime: buildTime}
	files := &FileSystemMock{
		StatFunc: func(string) (fs.FileInfo, error) { return statInfo{size: 4, mode: 0o644, modTime: buildTime}, nil },
		OpenFunc: OS{}.Open,
	}
	done := make(chan error, 1)

	go func() {
		_, err := hashInputFile(t.Context(), files, want)
		done <- err
	}()

	select {
	case err := <-done:
		require.ErrorIs(t, err, errInputFileChanged)
	case <-time.After(5 * time.Second):
		t.Fatal("opening the FIFO blocked")
	}
}

func TestHashAll_OpensNoFileWhoseStatDiffers(t *testing.T) {
	files := fakeFiles(statInfo{size: 4, mode: 0o644, modTime: buildTime.Add(time.Second)}, "abcd")

	sums, _, err := HashAll(t.Context(), files, []Want{{Path: "/src/a.swift", Size: 4, ModTime: buildTime}}, later())

	require.NoError(t, err)
	assert.Equal(t, []string{""}, sums)
	assert.Empty(t, files.OpenCalls())
}

func TestHashable_NoFileOverTheSizeCap(t *testing.T) {
	assert.True(t, Hashable(regularMode, maxHashedFileSize))
	assert.False(t, Hashable(regularMode, maxHashedFileSize+1))
	assert.False(t, Hashable(0o040755, 96), "a directory")
}

func TestHashAll_KeepsTheFilesUnhashedPastTheDeadline(t *testing.T) {
	stat := statInfo{size: 4, mode: 0o644, modTime: buildTime}

	for _, count := range []int{1, 20} {
		t.Run(fmt.Sprintf("%d files", count), func(t *testing.T) {
			files := &FileSystemMock{
				StatFunc: func(string) (fs.FileInfo, error) { return stat, nil },
				OpenFunc: func(string) (File, error) {
					return &FileMock{
						// A file that never ends.
						ReadFunc: func(p []byte) (int, error) {
							time.Sleep(5 * time.Millisecond)

							return copy(p, "abcd"), nil
						},
						StatFunc: func() (fs.FileInfo, error) { return stat, nil },
					}, nil
				},
			}
			want := make([]Want, count)
			for i := range want {
				want[i] = Want{Path: fmt.Sprintf("/src/%02d.swift", i), Size: 4, ModTime: buildTime}
			}

			sums, incomplete, err := HashAll(t.Context(), files, want, time.Now().Add(30*time.Millisecond))

			require.NoError(t, err)
			assert.Equal(t, make([]string, count), sums)
			assert.True(t, incomplete)
			assert.LessOrEqual(t, len(files.OpenCalls()), maxHashWorkers, "no file is opened once the deadline passed")
		})
	}
}

func TestHashAll_ReturnsACtxError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	sums, incomplete, err := HashAll(ctx, fakeFiles(statInfo{size: 4, mode: 0o644, modTime: buildTime}, "abcd"),
		[]Want{{Path: "/src/a.swift", Size: 4, ModTime: buildTime}}, later())

	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, sums)
	assert.False(t, incomplete)
}
