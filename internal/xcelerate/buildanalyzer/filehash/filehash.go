// Package filehash hashes the files a build read while they keep the stat the build recorded.
package filehash

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/hash"
)

//go:generate moq -stub -out filehash_mock_test.go . FileSystem File

// FileSystem opens the files HashAll reads; OS is the host's.
type FileSystem interface {
	Stat(name string) (fs.FileInfo, error)
	Open(name string) (File, error)
}

// File is an open file.
type File interface {
	io.Reader
	Stat() (fs.FileInfo, error)
	Close() error
}

// Want is a file to hash, with the size and mtime the build recorded for it.
type Want struct {
	Path    string
	Size    uint64
	ModTime time.Time
}

// ModeRegular is a regular file's POSIX st_mode file-type bits, as llbuild records them.
const ModeRegular = 0o100000

// Hashable reports whether a file of POSIX st_mode mode and size is hashed: a regular file up to 128 MB.
func Hashable(mode, size uint64) bool {
	return mode&modeTypeMask == ModeRegular && size <= maxHashedFileSize
}

// HashAll returns the SHA256, hex, of each wanted file, read while the file has its Want's size and
// mtime, to the nanosecond; "" when unknown. incomplete reports files not hashed by deadline. A ctx
// error is returned.
func HashAll(ctx context.Context, files FileSystem, want []Want, deadline time.Time) ([]string, bool, error) {
	jobs := make(chan int, len(want))
	for i := range want {
		jobs <- i
	}
	close(jobs)

	hashCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	var (
		sums       = make([]string, len(want))
		incomplete atomic.Bool
		wg         sync.WaitGroup
	)

	for range min(maxHashWorkers, runtime.GOMAXPROCS(0), len(want)) {
		wg.Go(func() {
			for i := range jobs {
				if hashCtx.Err() != nil {
					incomplete.Store(true)

					continue
				}

				sum, err := hashInputFile(hashCtx, files, want[i])
				switch {
				case err == nil:
					sums[i] = sum
				case hashCtx.Err() != nil:
					incomplete.Store(true)
				}
			}
		})
	}

	wg.Wait()

	if err := ctx.Err(); err != nil {
		return nil, false, fmt.Errorf("hash files: %w", err)
	}

	return sums, incomplete.Load(), nil
}

// OS is the host's FileSystem.
type OS struct{}

func (OS) Stat(name string) (fs.FileInfo, error) {
	info, err := os.Stat(name)
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", name, err)
	}

	return info, nil
}

// Open does not block on a FIFO moved to the path after its stat.
func (OS) Open(name string) (File, error) {
	f, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", name, err)
	}

	return f, nil
}

// Private — hashing

const (
	maxHashWorkers    = 8
	maxHashedFileSize = 128 << 20
	modeTypeMask      = 0o170000
)

var errInputFileChanged = errors.New("input file changed since the build read it")

// hashInputFile hashes the file at want.Path while it has the stat the build recorded,
// to the nanosecond, before and after.
func hashInputFile(ctx context.Context, files FileSystem, want Want) (string, error) {
	info, err := files.Stat(want.Path)
	if err != nil {
		return "", fmt.Errorf("stat input file: %w", err)
	}

	if !matchesStat(info, want) {
		return "", errInputFileChanged
	}

	f, err := files.Open(want.Path)
	if err != nil {
		return "", fmt.Errorf("open input file: %w", err)
	}
	defer f.Close()

	// The open file's stat: a file moved to the path after the first stat differs, and is not read.
	if info, err := f.Stat(); err != nil || !matchesStat(info, want) {
		return "", errInputFileChanged
	}

	sum, err := hash.Checksum(readerFunc(func(p []byte) (int, error) {
		if err := ctx.Err(); err != nil {
			return 0, fmt.Errorf("read input file: %w", err)
		}

		return f.Read(p) //nolint:wrapcheck // io.Reader passes its error through
	}))
	if err != nil {
		return "", fmt.Errorf("hash input file: %w", err)
	}

	if info, err := f.Stat(); err != nil || !matchesStat(info, want) {
		return "", errInputFileChanged
	}

	return sum, nil
}

func matchesStat(info fs.FileInfo, want Want) bool {
	return info.Mode().IsRegular() && info.Size() >= 0 && uint64(info.Size()) == want.Size && //nolint:gosec // checked non-negative
		info.ModTime().Equal(want.ModTime)
}

type readerFunc func(p []byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }
