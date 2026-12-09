package buildanalyzer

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

//go:generate moq -stub -out filehash_mock_test.go . fileSystem statReader

type fileSystem interface {
	Stat(name string) (fs.FileInfo, error)
	Open(name string) (statReader, error)
}

// statReader is an open file.
type statReader interface {
	io.Reader
	Stat() (fs.FileInfo, error)
	Close() error
}

const (
	defaultHashBudget = 5 * time.Second
	maxHashWorkers    = 8
	maxHashedFileSize = 128 << 20
)

// POSIX st_mode file-type bits, as llbuild records them.
const (
	modeTypeMask = 0o170000
	modeRegular  = 0o100000
)

var errInputFileChanged = errors.New("input file changed since the build read it")

// hashProjectFiles sets the SHA256 of each project row it can, reporting whether the budget ran
// out first; a ctx error is returned.
func hashProjectFiles(ctx context.Context, rows []inputRow, opts InputFileOptions) (bool, error) {
	jobs := make(chan int, len(rows))
	for i, row := range rows {
		if row.class == classProject && !row.changedAfterBuild && hashable(row.file) {
			jobs <- i
		}
	}
	close(jobs)

	budget := opts.HashBudget
	if budget <= 0 {
		budget = defaultHashBudget
	}

	files := opts.fileSystem()

	hashCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	var (
		incomplete atomic.Bool
		wg         sync.WaitGroup
	)

	for range min(maxHashWorkers, runtime.GOMAXPROCS(0), len(jobs)) {
		wg.Go(func() {
			for i := range jobs {
				if hashCtx.Err() != nil {
					incomplete.Store(true)

					continue
				}

				sum, err := hashInputFile(hashCtx, files, rows[i].file)
				switch {
				case err == nil:
					rows[i].file.SHA256 = sum
				case hashCtx.Err() != nil:
					incomplete.Store(true)
				}
			}
		})
	}

	wg.Wait()

	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("hash input files: %w", err)
	}

	return incomplete.Load(), nil
}

func (o InputFileOptions) fileSystem() fileSystem {
	if o.files == nil {
		return osFiles{}
	}

	return o.files
}

func hashable(file InputFile) bool {
	return file.Mode&modeTypeMask == modeRegular && file.Size <= maxHashedFileSize
}

// hashInputFile hashes the file at file.Path while it has the stat llbuild recorded,
// to the nanosecond, before and after.
func hashInputFile(ctx context.Context, files fileSystem, file InputFile) (string, error) {
	info, err := files.Stat(file.Path)
	if err != nil {
		return "", fmt.Errorf("stat input file: %w", err)
	}

	if !matchesStat(info, file) {
		return "", errInputFileChanged
	}

	f, err := files.Open(file.Path)
	if err != nil {
		return "", fmt.Errorf("open input file: %w", err)
	}
	defer f.Close()

	// The open file's stat: a file moved to the path after the first stat differs, and is not read.
	if info, err := f.Stat(); err != nil || !matchesStat(info, file) {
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

	if info, err := f.Stat(); err != nil || !matchesStat(info, file) {
		return "", errInputFileChanged
	}

	return sum, nil
}

func matchesStat(info fs.FileInfo, want InputFile) bool {
	return info.Mode().IsRegular() && info.Size() >= 0 && uint64(info.Size()) == want.Size && //nolint:gosec // checked non-negative
		info.ModTime().Equal(want.ModTime)
}

type readerFunc func(p []byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

type osFiles struct{}

func (osFiles) Stat(name string) (fs.FileInfo, error) {
	info, err := os.Stat(name)
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", name, err)
	}

	return info, nil
}

// Open does not block on a FIFO moved to the path after its stat.
func (osFiles) Open(name string) (statReader, error) {
	f, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", name, err)
	}

	return f, nil
}
