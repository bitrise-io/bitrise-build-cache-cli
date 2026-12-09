package buildanalyzer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/builddb"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/internal/ctxio"
)

// DefaultMaxCopyBytes caps a plain copy taken on a build's start path.
const DefaultMaxCopyBytes = 256 << 20

const (
	captureMaxAge = 24 * time.Hour
	keptMaxAge    = 7 * 24 * time.Hour
)

// CaptureReason says why no copy was taken.
type CaptureReason string

const (
	// CaptureNoBuildDB is a DerivedData with no build.db yet, such as a fresh one on CI.
	CaptureNoBuildDB CaptureReason = "no-build-db"
	// CaptureNoKeptCopy is a TakeKept with nothing kept for the DerivedData.
	CaptureNoKeptCopy CaptureReason = "no-kept-copy"
	// CaptureInFlux is a build.db mid-write, or written during the copy.
	CaptureInFlux CaptureReason = "in-flux"
	// CaptureCloneUnsupported is a file system, or a DerivedData on another volume, that can't clone, with no copy allowed.
	CaptureCloneUnsupported CaptureReason = "clone-unsupported"
	// CaptureTooLarge is a build.db that can't be cloned and is over the copy cap.
	CaptureTooLarge CaptureReason = "too-large"
	// CaptureIOError is any other failure, a copy stopped by its context included.
	CaptureIOError CaptureReason = "io-error"
)

// CaptureError is what Capture, Keep and TakeKept fail with.
type CaptureError struct {
	Reason CaptureReason
	Err    error
}

func (e *CaptureError) Error() string {
	return fmt.Sprintf("capture prior build.db: %s: %v", e.Reason, e.Err)
}

func (e *CaptureError) Unwrap() error { return e.Err }

type CaptureOptions struct {
	// MaxCopyBytes allows a plain copy of build.db and its -wal up to this size where cloning is unsupported; zero or less clones only.
	MaxCopyBytes int64
}

// Capture is a build.db copy that lasts until Release, a day at most, and no longer than the process that took it.
type Capture struct {
	// Path is the copy's build.db, a -wal copied with it beside it.
	Path string
	// TakenAt is when the copy was taken: by Capture, or by the Keep a TakeKept took it from.
	TakenAt time.Time

	dir string
}

// Release removes the copy; the zero Capture's is a no-op.
func (c Capture) Release() error {
	if c.dir == "" {
		return nil
	}

	if err := os.RemoveAll(c.dir); err != nil {
		return fmt.Errorf("release %s: %w", c.dir, err)
	}

	return nil
}

// PriorCopies holds a capture dir per Capture or TakeKept and a slot per DerivedData, the one copy
// Keep leaves. Every move in or out of a slot is a rename, so processes can share them unlocked.
type PriorCopies struct {
	captures string
	kept     string

	now      func() time.Time
	pidAlive func(pid int) bool
	clone    func(src, dst string) error
}

// NewPriorCopies keeps its copies under p.BuildAnalyzerPriorDir.
func NewPriorCopies(p paths.Paths) *PriorCopies {
	return &PriorCopies{captures: p.BuildAnalyzerCapturesDir(), kept: p.BuildAnalyzerKeptDir()}
}

// Capture clones derivedData's build.db and its -wal, or copies them up to opts.MaxCopyBytes, and
// drops a copy that overlapped a write.
func (s *PriorCopies) Capture(ctx context.Context, derivedData string, opts CaptureOptions) (Capture, error) {
	if err := s.checkDirs(); err != nil {
		return Capture{}, &CaptureError{Reason: CaptureIOError, Err: err}
	}

	src, err := builddb.Locate(derivedData)
	switch {
	case err != nil:
		return Capture{}, &CaptureError{Reason: CaptureIOError, Err: err}
	case src == "":
		return Capture{}, &CaptureError{Reason: CaptureNoBuildDB, Err: fmt.Errorf("no %s under %s", paths.XcodeBuildDBFileName, derivedData)}
	}

	c, err := s.newCapture()
	if err != nil {
		return Capture{}, &CaptureError{Reason: CaptureIOError, Err: err}
	}

	if err := s.copyBuildDB(ctx, src, c.dir, opts.MaxCopyBytes); err != nil {
		_ = c.Release()

		return Capture{}, captureError(err)
	}

	return c, nil
}

// Keep replaces derivedData's kept copy with a Capture of its build.db as it is now, unless the kept one is newer.
func (s *PriorCopies) Keep(ctx context.Context, derivedData string, opts CaptureOptions) error {
	c, err := s.Capture(ctx, derivedData, opts)
	if err != nil {
		return err
	}

	slot, owner := s.keptDir(derivedData)
	if err := s.putKept(c, slot, owner); err != nil {
		return &CaptureError{Reason: CaptureIOError, Err: err}
	}

	return nil
}

// TakeKept moves derivedData's kept copy into a Capture: it is the prior of one build only.
func (s *PriorCopies) TakeKept(derivedData string) (Capture, error) {
	if err := s.checkDirs(); err != nil {
		return Capture{}, &CaptureError{Reason: CaptureIOError, Err: err}
	}

	slot, _ := s.keptDir(derivedData)

	c, ok, err := s.claim(slot)
	switch {
	case err != nil:
		return Capture{}, &CaptureError{Reason: CaptureIOError, Err: fmt.Errorf("take kept copy: %w", err)}
	case !ok:
		return Capture{}, &CaptureError{Reason: CaptureNoKeptCopy, Err: fmt.Errorf("nothing kept for %s", derivedData)}
	}

	_, statErr := os.Stat(c.Path)
	switch {
	case statErr != nil && !errors.Is(statErr, fs.ErrNotExist):
		err = &CaptureError{Reason: CaptureIOError, Err: fmt.Errorf("take kept copy: %w", statErr)}
	case statErr != nil || c.TakenAt.IsZero():
		err = &CaptureError{Reason: CaptureNoKeptCopy, Err: fmt.Errorf("incomplete kept copy for %s", derivedData)}
	default:
		return c, nil
	}

	_ = c.Release()

	return Capture{}, err
}

// Sweep removes captures whose process is gone or that are a day old, and kept copies a week old or
// whose DerivedData has no build.db any more.
func (s *PriorCopies) Sweep() error {
	if err := s.checkDirs(); err != nil {
		return fmt.Errorf("sweep: %w", err)
	}

	now := s.clock()

	captures, err := readDirIfExists(s.captures)
	errs := []error{err}

	for _, e := range captures {
		pid, at, ok := parseCaptureName(e.Name())
		if !e.IsDir() || !ok || (s.alive(pid) && now.Sub(at) < captureMaxAge) {
			continue
		}

		if err := os.RemoveAll(filepath.Join(s.captures, e.Name())); err != nil {
			errs = append(errs, fmt.Errorf("sweep capture: %w", err))
		}
	}

	kept, err := readDirIfExists(s.kept)
	errs = append(errs, err)

	for _, e := range kept {
		if e.IsDir() {
			errs = append(errs, s.sweepKept(filepath.Join(s.kept, e.Name()), now))
		}
	}

	return errors.Join(errs...)
}

// Private — copying and slot moves.

var (
	errDirNotAbsolute   = errors.New("prior copies dir is not an absolute path")
	errCloneUnsupported = errors.New("clonefile unsupported")
	errTooLarge         = errors.New("build.db over the copy cap")
)

// checkDirs keeps a zero PriorCopies, or one from a relative home, from acting under the working dir.
func (s *PriorCopies) checkDirs() error {
	for _, dir := range []string{s.captures, s.kept} {
		if !filepath.IsAbs(dir) {
			return fmt.Errorf("%w: %q", errDirNotAbsolute, dir)
		}
	}

	return nil
}

func captureError(err error) *CaptureError {
	reason := CaptureIOError

	switch {
	case errors.Is(err, builddb.ErrInFlux):
		reason = CaptureInFlux
	case errors.Is(err, errCloneUnsupported):
		reason = CaptureCloneUnsupported
	case errors.Is(err, errTooLarge):
		reason = CaptureTooLarge
	}

	return &CaptureError{Reason: reason, Err: err}
}

// cloneErr marks a clone the file system can't make, or one across volumes, as unsupported.
func cloneErr(src string, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errors.ErrUnsupported), errors.Is(err, syscall.EXDEV):
		return fmt.Errorf("%w: %s: %w", errCloneUnsupported, src, err)
	default:
		return fmt.Errorf("clone %s: %w", src, err)
	}
}

// copyBuildDB brackets the copy like a read; in WAL mode a write leaves build.db alone, so the -wal gets its own bracket.
func (s *PriorCopies) copyBuildDB(ctx context.Context, src, dir string, maxCopy int64) error {
	_, err := builddb.WhileUnchanged(src, func() (struct{}, error) {
		wal := src + paths.XcodeBuildDBWALSuffix

		before, err := walState(wal)
		if err != nil {
			return struct{}{}, err
		}

		files := []string{src}
		if before.size > 0 {
			files = append(files, wal)
		}

		copyErr := s.copyFiles(ctx, files, dir, maxCopy)

		after, err := walState(wal)
		switch {
		case errors.Is(copyErr, context.Canceled), errors.Is(copyErr, context.DeadlineExceeded):
			// A stopped copy says nothing about the -wal.
			return struct{}{}, copyErr
		case err != nil:
			return struct{}{}, err
		case after.size != before.size || !after.modTime.Equal(before.modTime):
			// A checkpoint that removed the -wal fails the copy too.
			return struct{}{}, builddb.ErrInFlux
		}

		return struct{}{}, copyErr
	})
	if err != nil {
		return fmt.Errorf("copy build.db: %w", err)
	}

	return nil
}

// fileState is a -wal's size and mtime, zero when there is none.
type fileState struct {
	modTime time.Time
	size    int64
}

func walState(wal string) (fileState, error) {
	info, err := os.Stat(wal)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fileState{}, nil
	case err != nil:
		return fileState{}, fmt.Errorf("stat %s: %w", wal, err)
	}

	return fileState{modTime: info.ModTime(), size: info.Size()}, nil
}

func (s *PriorCopies) copyFiles(ctx context.Context, files []string, dir string, maxCopy int64) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("copy %s: %w", files[0], err)
	}

	clone := s.clone
	if clone == nil {
		clone = cloneFile
	}

	var err error
	for _, f := range files {
		if err = clone(f, filepath.Join(dir, filepath.Base(f))); err != nil {
			break
		}
	}

	if !errors.Is(err, errCloneUnsupported) || maxCopy <= 0 {
		return err
	}

	var total int64
	for _, f := range files {
		info, err := os.Stat(f)
		if err != nil {
			return fmt.Errorf("stat %s: %w", f, err)
		}

		total += info.Size()
	}

	if total > maxCopy {
		return fmt.Errorf("%w: %d bytes, cap %d", errTooLarge, total, maxCopy)
	}

	left := maxCopy
	for _, f := range files {
		n, err := plainCopy(ctx, f, filepath.Join(dir, filepath.Base(f)), left)
		if err != nil {
			return err
		}

		left -= n
	}

	return nil
}

// plainCopy copies src to dst, failing with errTooLarge once it has read past limit bytes.
func plainCopy(ctx context.Context, src, dst string, limit int64) (int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", src, err)
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, fmt.Errorf("create %s: %w", dst, err)
	}

	readLimit := limit
	if readLimit < math.MaxInt64 {
		readLimit++
	}

	n, err := io.Copy(out, io.LimitReader(ctxio.Reader(ctx, in), readLimit))
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}

	switch {
	case err != nil:
		return n, fmt.Errorf("copy %s: %w", src, err)
	case n > limit:
		return n, fmt.Errorf("%w: %s grew past the %d bytes left while copied", errTooLarge, src, limit)
	}

	return n, nil
}

// newCapture makes a capture dir named for its owner and time, so Sweep can tell a leftover.
func (s *PriorCopies) newCapture() (Capture, error) {
	if err := os.MkdirAll(s.captures, 0o700); err != nil {
		return Capture{}, fmt.Errorf("create %s: %w", s.captures, err)
	}

	now := s.clock()

	dir, err := os.MkdirTemp(s.captures, fmt.Sprintf("%d-%d-", os.Getpid(), now.UnixNano()))
	if err != nil {
		return Capture{}, fmt.Errorf("create capture dir: %w", err)
	}

	return Capture{Path: filepath.Join(dir, paths.XcodeBuildDBFileName), TakenAt: now, dir: dir}, nil
}

func parseCaptureName(name string) (int, time.Time, bool) {
	pidField, rest, ok := strings.Cut(name, "-")
	nanosField, _, ok2 := strings.Cut(rest, "-")
	pid, pidErr := strconv.Atoi(pidField)
	nanos, nanosErr := strconv.ParseInt(nanosField, 10, 64)

	if !ok || !ok2 || pidErr != nil || nanosErr != nil || pid <= 0 {
		return 0, time.Time{}, false
	}

	return pid, time.Unix(0, nanos), true
}

// keptDir keys the slot by the DerivedData's real path, so a symlinked spelling finds the same one.
func (s *PriorCopies) keptDir(derivedData string) (string, string) {
	owner, err := filepath.Abs(derivedData)
	if err != nil {
		owner = filepath.Clean(derivedData)
	}

	if resolved, err := filepath.EvalSymlinks(owner); err == nil {
		owner = resolved
	}

	sum := sha256.Sum256([]byte(owner))

	return filepath.Join(s.kept, hex.EncodeToString(sum[:16])), owner
}

// putKept dates the owner file to the capture: claim reads it back as TakenAt.
func (s *PriorCopies) putKept(c Capture, slot, owner string) error {
	ownerFile := filepath.Join(c.dir, paths.BuildAnalyzerKeptOwnerFileName)

	err := os.WriteFile(ownerFile, []byte(owner), 0o600)
	if err == nil {
		err = os.Chtimes(ownerFile, c.TakenAt, c.TakenAt)
	}

	if err == nil {
		err = os.MkdirAll(s.kept, 0o700)
	}

	if err != nil {
		_ = c.Release()

		return fmt.Errorf("keep copy: %w", err)
	}

	return s.place(c, slot)
}

// sweepKept claims only a slot that looks stale, so a TakeKept meanwhile finds a live one, and checks
// it again once claimed, so it never removes a copy a concurrent Keep just put there.
func (s *PriorCopies) sweepKept(slot string, now time.Time) error {
	if keptLive(slot, now) {
		return nil
	}

	c, ok, err := s.claim(slot)
	switch {
	case err != nil || !ok:
		return err
	case !keptLive(c.dir, now):
		return c.Release()
	}

	return s.place(c, slot)
}

// place moves c into slot, or puts back the slot's copy when that is newer, and releases the other.
func (s *PriorCopies) place(c Capture, slot string) error {
	for {
		prev, ok, err := s.claim(slot)
		if err != nil {
			_ = c.Release()

			return err
		}

		if ok && prev.TakenAt.After(c.TakenAt) {
			c, prev = prev, c
		}

		_ = prev.Release()

		err = os.Rename(c.dir, slot)
		if err == nil {
			return nil
		}

		if !errors.Is(err, fs.ErrExist) {
			_ = c.Release()

			return fmt.Errorf("place kept copy: %w", err)
		}
	}
}

// claim moves slot onto a capture dir of its own, dated to the kept copy. os.Rename refuses any
// existing dir, rename(2) replaces an empty one.
func (s *PriorCopies) claim(slot string) (Capture, bool, error) {
	c, err := s.newCapture()
	if err != nil {
		return Capture{}, false, err
	}

	if err := syscall.Rename(slot, c.dir); err != nil {
		_ = c.Release()

		if errors.Is(err, fs.ErrNotExist) {
			return Capture{}, false, nil
		}

		return Capture{}, false, fmt.Errorf("claim %s: %w", slot, err)
	}

	c.TakenAt = time.Time{}
	if info, err := os.Stat(filepath.Join(c.dir, paths.BuildAnalyzerKeptOwnerFileName)); err == nil {
		c.TakenAt = info.ModTime()
	}

	return c, true, nil
}

// keptLive keeps a copy whose DerivedData's build.db can't be checked.
func keptLive(dir string, now time.Time) bool {
	ownerFile := filepath.Join(dir, paths.BuildAnalyzerKeptOwnerFileName)

	info, err := os.Stat(ownerFile)
	if err != nil || now.Sub(info.ModTime()) >= keptMaxAge {
		return false
	}

	derivedData, err := os.ReadFile(ownerFile)
	if err != nil {
		return false
	}

	db, err := builddb.Locate(string(derivedData))

	return err != nil || db != ""
}

func readDirIfExists(dir string) ([]fs.DirEntry, error) {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read %s: %w", dir, err)
	}

	return entries, nil
}

func (s *PriorCopies) clock() time.Time {
	if s.now != nil {
		return s.now()
	}

	return time.Now()
}

func (s *PriorCopies) alive(pid int) bool {
	if s.pidAlive != nil {
		return s.pidAlive(pid)
	}

	// EPERM is a live process of another user.
	return !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}
