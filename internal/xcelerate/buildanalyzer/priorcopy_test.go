//go:build unit

package buildanalyzer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/builddb"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/builddb/builddbtest"
)

func TestPriorCopies_Capture_TakesAReadableCopy(t *testing.T) {
	takenAt := time.Unix(1_800_000_000, 0)

	for name, clone := range map[string]func(src, dst string) error{
		"clone":      copyClone,
		"plain copy": unsupportedClone,
	} {
		t.Run(name, func(t *testing.T) {
			dd, db := seedDerivedData(t, 3)
			s := newPriorCopies(t)
			s.clone = clone
			s.now = func() time.Time { return takenAt }

			c, err := s.Capture(t.Context(), dd, CaptureOptions{MaxCopyBytes: DefaultMaxCopyBytes})

			require.NoError(t, err)
			assert.Equal(t, s.captures, filepath.Dir(filepath.Dir(c.Path)))
			assert.True(t, takenAt.Equal(c.TakenAt), c.TakenAt)
			assert.Equal(t, readFile(t, db), readFile(t, c.Path))
			snap, err := builddb.Read(t.Context(), c.Path)
			require.NoError(t, err)
			assert.Equal(t, int64(3), snap.Iteration)

			require.NoError(t, c.Release())
			assert.Empty(t, dirNames(t, s.captures))
			require.NoError(t, c.Release())
		})
	}
}

// TestPriorCopies_Capture_CopiesTheWAL: in WAL mode a writer's commits sit in build.db-wal until a checkpoint.
func TestPriorCopies_Capture_CopiesTheWAL(t *testing.T) {
	dd, db := seedDerivedData(t, 3)

	writer, err := sql.Open("sqlite", "file:"+db)
	require.NoError(t, err)
	writer.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = writer.Close() })

	for _, stmt := range []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA wal_autocheckpoint=0",
		"UPDATE info SET iteration = 4",
		"INSERT INTO key_names(id, key) VALUES (2, 'CB')",
		"INSERT INTO rule_results(key_id, value, signature, built_at, computed_at, start, end, dependencies) VALUES (2, x'00', 42, 4, 4, 0, 0.01, NULL)",
	} {
		_, err := writer.ExecContext(t.Context(), stmt)
		require.NoError(t, err, stmt)
	}

	s := newPriorCopies(t)

	c, err := s.Capture(t.Context(), dd, CaptureOptions{MaxCopyBytes: DefaultMaxCopyBytes})

	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Release() })
	assert.Equal(t, readFile(t, db+paths.XcodeBuildDBWALSuffix), readFile(t, c.Path+paths.XcodeBuildDBWALSuffix))
	snap, err := builddb.Read(t.Context(), c.Path)
	require.NoError(t, err)
	assert.Equal(t, int64(4), snap.Iteration)
	assert.Contains(t, snap.Rules, "CB")
}

func TestPriorCopies_Capture_LeavesAnEmptyWAL(t *testing.T) {
	dd, db := seedDerivedData(t, 3)
	require.NoError(t, os.WriteFile(db+paths.XcodeBuildDBWALSuffix, nil, 0o600))
	s := newPriorCopies(t)
	s.clone = copyClone

	c, err := s.Capture(t.Context(), dd, CaptureOptions{})

	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Release() })
	assert.Equal(t, []string{paths.XcodeBuildDBFileName}, dirNames(t, filepath.Dir(c.Path)))
}

func TestPriorCopies_Capture_CopiesUpToTheCap(t *testing.T) {
	dd, db := seedDerivedData(t, 3)
	size := int64(len(readFile(t, db)))
	s := newPriorCopies(t)
	s.clone = unsupportedClone

	c, err := s.Capture(t.Context(), dd, CaptureOptions{MaxCopyBytes: size})

	require.NoError(t, err)
	require.NoError(t, c.Release())

	_, err = s.Capture(t.Context(), dd, CaptureOptions{MaxCopyBytes: size - 1})

	require.ErrorIs(t, err, errTooLarge)
}

func TestPlainCopy_StopsPastItsLimit(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	require.NoError(t, os.WriteFile(src, []byte("0123456789"), 0o600))

	n, err := plainCopy(t.Context(), src, filepath.Join(dir, "fits"), 10)
	require.NoError(t, err)
	assert.Equal(t, int64(10), n)
	assert.Equal(t, "0123456789", string(readFile(t, filepath.Join(dir, "fits"))))

	_, err = plainCopy(t.Context(), src, filepath.Join(dir, "over"), 9)
	require.ErrorIs(t, err, errTooLarge, "a file that grew after the size check")

	n, err = plainCopy(t.Context(), src, filepath.Join(dir, "uncapped"), math.MaxInt64)
	require.NoError(t, err)
	assert.Equal(t, int64(10), n, "the largest limit does not overflow")
}

func TestPriorCopies_Capture_Reasons(t *testing.T) {
	for name, tc := range map[string]struct {
		noBuildDB     bool
		hotJourn      bool
		clone         func(src, dst string) error
		maxCopy       int64
		canceled      bool
		cancelInClone bool
		want          CaptureReason
		wantIs        error
	}{
		"no build.db":              {noBuildDB: true, clone: copyClone, want: CaptureNoBuildDB},
		"no clone, clone only":     {clone: unsupportedClone, want: CaptureCloneUnsupported, wantIs: errCloneUnsupported},
		"no clone, over the cap":   {clone: unsupportedClone, maxCopy: 1, want: CaptureTooLarge, wantIs: errTooLarge},
		"left mid-write":           {hotJourn: true, clone: copyClone, want: CaptureInFlux, wantIs: builddb.ErrInFlux},
		"clone failed":             {clone: func(string, string) error { return assert.AnError }, want: CaptureIOError, wantIs: assert.AnError},
		"clone stopped by its ctx": {clone: copyClone, canceled: true, want: CaptureIOError, wantIs: context.Canceled},
		"copy stopped by its ctx":  {clone: unsupportedClone, maxCopy: DefaultMaxCopyBytes, cancelInClone: true, want: CaptureIOError, wantIs: context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			dd, db := seedDerivedData(t, 3)
			if tc.noBuildDB {
				dd = t.TempDir()
			}
			if tc.hotJourn {
				require.NoError(t, os.WriteFile(db+"-journal", []byte("hot"), 0o600))
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.canceled {
				cancel()
			}
			s := newPriorCopies(t)
			s.clone = tc.clone
			if tc.cancelInClone {
				s.clone = func(src, dst string) error {
					cancel()

					return tc.clone(src, dst)
				}
			}

			c, err := s.Capture(ctx, dd, CaptureOptions{MaxCopyBytes: tc.maxCopy})

			var captureErr *CaptureError
			require.ErrorAs(t, err, &captureErr)
			assert.Equal(t, tc.want, captureErr.Reason)
			if tc.wantIs != nil {
				require.ErrorIs(t, err, tc.wantIs)
			}
			assert.Equal(t, Capture{}, c)
			assert.Empty(t, dirNames(t, s.captures))
		})
	}
}

func TestPriorCopies_Capture_DropsACopyTornByAWrite(t *testing.T) {
	later := time.Now().Add(time.Hour)

	for name, tc := range map[string]struct {
		wal   bool
		write func(t *testing.T, db string)
	}{
		"build.db written": {write: func(t *testing.T, db string) {
			t.Helper()
			builddbtest.Exec(t, db, "UPDATE info SET iteration = 4")
			require.NoError(t, os.Chtimes(db, later, later))
		}},
		"a build began": {write: func(t *testing.T, db string) {
			t.Helper()
			require.NoError(t, os.WriteFile(db+"-journal", []byte("hot"), 0o600))
		}},
		"-wal written": {wal: true, write: func(t *testing.T, db string) {
			t.Helper()
			require.NoError(t, os.Chtimes(db+paths.XcodeBuildDBWALSuffix, later, later))
		}},
		"-wal appeared": {write: func(t *testing.T, db string) {
			t.Helper()
			require.NoError(t, os.WriteFile(db+paths.XcodeBuildDBWALSuffix, []byte("frames"), 0o600))
		}},
		"-wal removed before its copy": {wal: true, write: func(t *testing.T, db string) {
			t.Helper()
			require.NoError(t, os.Remove(db+paths.XcodeBuildDBWALSuffix))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			dd, db := seedDerivedData(t, 3)
			if tc.wal {
				require.NoError(t, os.WriteFile(db+paths.XcodeBuildDBWALSuffix, []byte("frames"), 0o600))
			}
			s := newPriorCopies(t)
			s.clone = func(src, dst string) error {
				err := copyClone(src, dst)
				if src == db {
					tc.write(t, db)
				}

				return err
			}

			_, err := s.Capture(t.Context(), dd, CaptureOptions{})

			var captureErr *CaptureError
			require.ErrorAs(t, err, &captureErr)
			assert.Equal(t, CaptureInFlux, captureErr.Reason)
			require.ErrorIs(t, err, builddb.ErrInFlux)
			assert.Empty(t, dirNames(t, s.captures))
		})
	}
}

func TestPriorCopies_Capture_StoppedIsNotInFlux(t *testing.T) {
	later := time.Now().Add(time.Hour)
	dd, db := seedDerivedData(t, 3)
	wal := db + paths.XcodeBuildDBWALSuffix
	require.NoError(t, os.WriteFile(wal, []byte("frames"), 0o600))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := newPriorCopies(t)
	s.clone = func(src, dst string) error {
		cancel()
		require.NoError(t, os.Chtimes(wal, later, later))

		return unsupportedClone(src, dst)
	}

	_, err := s.Capture(ctx, dd, CaptureOptions{MaxCopyBytes: DefaultMaxCopyBytes})

	var captureErr *CaptureError
	require.ErrorAs(t, err, &captureErr)
	assert.Equal(t, CaptureIOError, captureErr.Reason)
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, dirNames(t, s.captures))
}

func TestPriorCopies_RefusesARelativeDir(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	dd, _ := seedDerivedData(t, 3)
	for _, home := range []string{"", "rel"} {
		p := paths.FromHome(home)
		require.NoError(t, os.MkdirAll(filepath.Join(p.BuildAnalyzerCapturesDir(), "1-0-stale"), 0o700))
		require.NoError(t, os.MkdirAll(filepath.Join(p.BuildAnalyzerKeptDir(), "0123"), 0o700))
	}
	want := treeOf(t, cwd)

	for name, s := range map[string]*PriorCopies{
		"zero":          {},
		"no home":       NewPriorCopies(paths.FromHome("")),
		"relative home": NewPriorCopies(paths.FromHome("rel")),
	} {
		t.Run(name, func(t *testing.T) {
			s.clone = copyClone
			s.pidAlive = func(int) bool { return false }

			require.ErrorIs(t, s.Sweep(), errDirNotAbsolute)
			for op, err := range map[string]error{
				"Capture":  second(s.Capture(t.Context(), dd, CaptureOptions{})),
				"Keep":     s.Keep(t.Context(), dd, CaptureOptions{}),
				"TakeKept": second(s.TakeKept("0123")),
			} {
				var captureErr *CaptureError
				require.ErrorAs(t, err, &captureErr, op)
				assert.Equal(t, CaptureIOError, captureErr.Reason, op)
				require.ErrorIs(t, err, errDirNotAbsolute, op)
			}

			assert.Equal(t, want, treeOf(t, cwd))
		})
	}
}

func TestCloneErr(t *testing.T) {
	for name, tc := range map[string]struct {
		errno       error
		unsupported bool
	}{
		"no clones on the file system": {errno: syscall.ENOTSUP, unsupported: true},
		"no such operation":            {errno: syscall.EOPNOTSUPP, unsupported: true},
		"no clonefile call":            {errno: syscall.ENOSYS, unsupported: true},
		"another volume":               {errno: syscall.EXDEV, unsupported: true},
		"no permission":                {errno: syscall.EACCES},
	} {
		t.Run(name, func(t *testing.T) {
			err := cloneErr("build.db", tc.errno)

			require.ErrorIs(t, err, tc.errno)
			assert.Equal(t, tc.unsupported, errors.Is(err, errCloneUnsupported))
			assert.Equal(t, tc.unsupported, captureError(err).Reason == CaptureCloneUnsupported)
		})
	}

	require.NoError(t, cloneErr("build.db", nil))
}

func TestCloneFile(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "build.db"), filepath.Join(dir, "clone.db")
	require.NoError(t, os.WriteFile(src, []byte("rows"), 0o600))

	err := cloneFile(src, dst)

	if runtime.GOOS != "darwin" {
		require.ErrorIs(t, err, errCloneUnsupported)

		return
	}
	if errors.Is(err, errCloneUnsupported) {
		t.Skipf("the temp dir's file system can't clone: %v", err)
	}
	require.NoError(t, err)
	assert.Equal(t, []byte("rows"), readFile(t, dst))
}

func TestPriorCopies_TakeKept_TakesWhatKeepKept(t *testing.T) {
	keptAt := time.Unix(1_800_000_000, 0)
	dd, db := seedDerivedData(t, 3)
	s := newPriorCopies(t)
	s.clone = copyClone
	s.now = func() time.Time { return keptAt }
	require.NoError(t, s.Keep(t.Context(), dd, CaptureOptions{}))
	want := readFile(t, db)
	builddbtest.Exec(t, db, "UPDATE info SET iteration = 4")

	c, err := s.TakeKept(dd)

	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Release() })
	assert.Equal(t, want, readFile(t, c.Path))
	assert.True(t, keptAt.Equal(c.TakenAt), c.TakenAt)
	assert.Empty(t, dirNames(t, s.kept))

	_, err = s.TakeKept(dd)

	var captureErr *CaptureError
	require.ErrorAs(t, err, &captureErr)
	assert.Equal(t, CaptureNoKeptCopy, captureErr.Reason)
}

func TestPriorCopies_TakeKept_FindsTheSlotBySymlinkOrTrailingSlash(t *testing.T) {
	dd, _ := seedDerivedData(t, 3)
	link := filepath.Join(t.TempDir(), "dd")
	require.NoError(t, os.Symlink(dd, link))
	s := newPriorCopies(t)
	s.clone = copyClone

	for kept, taken := range map[string]string{link: dd + "/", dd: link + "/"} {
		require.NoError(t, s.Keep(t.Context(), kept, CaptureOptions{}))

		c, err := s.TakeKept(taken)

		require.NoError(t, err, kept)
		require.NoError(t, c.Release())
	}
}

func TestPriorCopies_TakeKept_Reasons(t *testing.T) {
	for name, tc := range map[string]struct {
		spoil func(t *testing.T, slot string)
		want  CaptureReason
	}{
		"no build.db in the slot": {want: CaptureNoKeptCopy, spoil: func(t *testing.T, slot string) {
			t.Helper()
			require.NoError(t, os.Remove(filepath.Join(slot, paths.XcodeBuildDBFileName)))
		}},
		"no owner file": {want: CaptureNoKeptCopy, spoil: func(t *testing.T, slot string) {
			t.Helper()
			require.NoError(t, os.Remove(filepath.Join(slot, paths.BuildAnalyzerKeptOwnerFileName)))
		}},
		"build.db a symlink loop": {want: CaptureIOError, spoil: func(t *testing.T, slot string) {
			t.Helper()
			db := filepath.Join(slot, paths.XcodeBuildDBFileName)
			require.NoError(t, os.Remove(db))
			require.NoError(t, os.Symlink(paths.XcodeBuildDBFileName, db))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			dd, _ := seedDerivedData(t, 3)
			s := newPriorCopies(t)
			s.clone = copyClone
			require.NoError(t, s.Keep(t.Context(), dd, CaptureOptions{}))
			slot, _ := s.keptDir(dd)
			tc.spoil(t, slot)

			c, err := s.TakeKept(dd)

			var captureErr *CaptureError
			require.ErrorAs(t, err, &captureErr)
			assert.Equal(t, tc.want, captureErr.Reason)
			assert.Equal(t, Capture{}, c)
			assert.Empty(t, dirNames(t, s.kept))
			assert.Empty(t, dirNames(t, s.captures))
		})
	}
}

func TestPriorCopies_Keep_ReplacesTheKeptCopy(t *testing.T) {
	dd, db := seedDerivedData(t, 3)
	s := newPriorCopies(t)
	s.clone = copyClone
	require.NoError(t, s.Keep(t.Context(), dd, CaptureOptions{}))
	builddbtest.Exec(t, db, "UPDATE info SET iteration = 4")

	require.NoError(t, s.Keep(t.Context(), dd, CaptureOptions{}))

	assert.Len(t, dirNames(t, s.kept), 1)
	assert.Empty(t, dirNames(t, s.captures))
	c, err := s.TakeKept(dd)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Release() })
	snap, err := builddb.Read(t.Context(), c.Path)
	require.NoError(t, err)
	assert.Equal(t, int64(4), snap.Iteration)
}

// TestPriorCopies_Keep_LeavesANewerKeptCopy: a Keep that took its copy first but lands last loses.
func TestPriorCopies_Keep_LeavesANewerKeptCopy(t *testing.T) {
	newer := time.Unix(1_800_000_000, 0)
	dd, _ := seedDerivedData(t, 3)
	s := newPriorCopies(t)
	s.clone = copyClone
	s.now = func() time.Time { return newer }
	require.NoError(t, s.Keep(t.Context(), dd, CaptureOptions{}))
	s.now = func() time.Time { return newer.Add(-time.Second) }

	require.NoError(t, s.Keep(t.Context(), dd, CaptureOptions{}))

	assert.Empty(t, dirNames(t, s.captures))
	c, err := s.TakeKept(dd)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Release() })
	assert.True(t, newer.Equal(c.TakenAt), c.TakenAt)
}

func TestPriorCopies_Keep_KeepsOneCopyPerDerivedData(t *testing.T) {
	s := newPriorCopies(t)
	s.clone = copyClone
	ddA, _ := seedDerivedData(t, 3)
	ddB, _ := seedDerivedData(t, 7)
	require.NoError(t, s.Keep(t.Context(), ddA, CaptureOptions{}))
	require.NoError(t, s.Keep(t.Context(), ddB, CaptureOptions{}))

	for dd, want := range map[string]int64{ddA: 3, ddB: 7} {
		c, err := s.TakeKept(dd)
		require.NoError(t, err)
		snap, err := builddb.Read(t.Context(), c.Path)
		require.NoError(t, err)
		assert.Equal(t, want, snap.Iteration)
		require.NoError(t, c.Release())
	}
}

func TestPriorCopies_Keep_FailsWithTheCaptureReason(t *testing.T) {
	s := newPriorCopies(t)
	s.clone = copyClone

	err := s.Keep(t.Context(), t.TempDir(), CaptureOptions{})

	var captureErr *CaptureError
	require.ErrorAs(t, err, &captureErr)
	assert.Equal(t, CaptureNoBuildDB, captureErr.Reason)
	assert.Empty(t, dirNames(t, s.kept))
}

func TestPriorCopies_Sweep_RemovesLeftoverCaptures(t *testing.T) {
	const livePID, deadPID = 100, 200
	now := time.Unix(1_800_000_000, 0)
	s := newPriorCopies(t)
	s.now = func() time.Time { return now }
	s.pidAlive = func(pid int) bool { return pid != deadPID }
	name := func(pid int, age time.Duration, suffix string) string {
		return fmt.Sprintf("%d-%d-%s", pid, now.Add(-age).UnixNano(), suffix)
	}
	live := name(livePID, captureMaxAge-time.Nanosecond, "1")
	for _, n := range []string{live, name(deadPID, time.Minute, "2"), name(livePID, captureMaxAge, "3"), "not-a-capture"} {
		require.NoError(t, os.MkdirAll(filepath.Join(s.captures, n, "sub"), 0o700))
	}
	notADir := name(deadPID, time.Minute, "4")
	require.NoError(t, os.WriteFile(filepath.Join(s.captures, notADir), nil, 0o600))

	require.NoError(t, s.Sweep())

	assert.ElementsMatch(t, []string{live, "not-a-capture", notADir}, dirNames(t, s.captures))
}

func TestPriorCopies_Sweep_RemovesACaptureOnceItsProcessIsGone(t *testing.T) {
	dd, _ := seedDerivedData(t, 3)
	s := newPriorCopies(t)
	s.clone = copyClone
	c, err := s.Capture(t.Context(), dd, CaptureOptions{})
	require.NoError(t, err)

	require.NoError(t, s.Sweep())

	assert.FileExists(t, c.Path)

	s.pidAlive = func(int) bool { return false }

	require.NoError(t, s.Sweep())

	assert.NoDirExists(t, filepath.Dir(c.Path))
	assert.Empty(t, dirNames(t, s.captures))
}

func TestPriorCopies_alive(t *testing.T) {
	var s PriorCopies
	child := exec.CommandContext(t.Context(), "/usr/bin/true")
	require.NoError(t, child.Run())

	assert.True(t, s.alive(os.Getpid()))
	assert.False(t, s.alive(child.Process.Pid))
}

func TestPriorCopies_Sweep_RemovesStaleKeptCopies(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)

	for name, tc := range map[string]struct {
		age         time.Duration
		dropBuildDB bool
		wantKept    bool
	}{
		"kept six days ago":                   {age: 6 * 24 * time.Hour, wantKept: true},
		"kept a week ago":                     {age: keptMaxAge},
		"its DerivedData has no build.db now": {age: time.Hour, dropBuildDB: true},
	} {
		t.Run(name, func(t *testing.T) {
			dd, db := seedDerivedData(t, 3)
			at := now.Add(-tc.age)
			s := newPriorCopies(t)
			s.clone = copyClone
			s.now = func() time.Time { return at }
			require.NoError(t, s.Keep(t.Context(), dd, CaptureOptions{}))
			if tc.dropBuildDB {
				require.NoError(t, os.Remove(db))
			}
			s.now = func() time.Time { return now }

			require.NoError(t, s.Sweep())

			assert.Equal(t, tc.wantKept, len(dirNames(t, s.kept)) == 1)
			assert.Empty(t, dirNames(t, s.captures))
		})
	}
}

func TestPriorCopies_Sweep_SkipsFilesAndRemovesOwnerlessSlots(t *testing.T) {
	s := newPriorCopies(t)
	require.NoError(t, os.MkdirAll(filepath.Join(s.kept, "0123"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(s.kept, ".DS_Store"), nil, 0o600))

	require.NoError(t, s.Sweep())

	assert.Equal(t, []string{".DS_Store"}, dirNames(t, s.kept))
	assert.Empty(t, dirNames(t, s.captures))
}

// TestPriorCopies_Sweep_LeavesLiveKeptCopiesInPlace: a claim dates its capture dir by the clock, so
// Sweep's own read is the only one unless it moves a slot.
func TestPriorCopies_Sweep_LeavesLiveKeptCopiesInPlace(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	s := newPriorCopies(t)
	s.clone = copyClone
	s.now = func() time.Time { return now }
	for _, iteration := range []int64{3, 7} {
		dd, _ := seedDerivedData(t, iteration)
		require.NoError(t, s.Keep(t.Context(), dd, CaptureOptions{}))
	}
	reads := 0
	s.now = func() time.Time {
		reads++

		return now
	}

	require.NoError(t, s.Sweep())

	assert.Equal(t, 1, reads, "Sweep moved a live slot")
	assert.Len(t, dirNames(t, s.kept), 2)

	now = now.Add(keptMaxAge)
	reads = 0

	require.NoError(t, s.Sweep())

	assert.Greater(t, reads, 1, "a claim no longer reads the clock")
	assert.Empty(t, dirNames(t, s.kept))
}

// TestPriorCopies_Sweep_KeepsWhatAKeepPutsInMeanwhile: Sweep's second clock read is in the claim of
// the stale slot, so the Keep lands between Sweep checking the slot in place and moving it.
func TestPriorCopies_Sweep_KeepsWhatAKeepPutsInMeanwhile(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	dd, _ := seedDerivedData(t, 3)
	s := newPriorCopies(t)
	s.clone = copyClone
	s.now = func() time.Time { return now.Add(-keptMaxAge) }
	require.NoError(t, s.Keep(t.Context(), dd, CaptureOptions{}))

	reads := 0
	s.now = func() time.Time {
		if reads++; reads == 2 {
			assert.NoError(t, s.Keep(t.Context(), dd, CaptureOptions{}))
		}

		return now
	}

	require.NoError(t, s.Sweep())

	require.Greater(t, reads, 2, "no Keep ran during the Sweep")
	c, err := s.TakeKept(dd)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Release() })
	assert.True(t, now.Equal(c.TakenAt), c.TakenAt)
}

func TestPriorCopies_KeepAndTakeKeptRace(t *testing.T) {
	dd, _ := seedDerivedData(t, 3)
	s := newPriorCopies(t)
	s.clone = copyClone

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			assert.NoError(t, s.Keep(t.Context(), dd, CaptureOptions{}))
		})
		wg.Go(func() {
			c, err := s.TakeKept(dd)
			if err == nil {
				_, readErr := builddb.Read(t.Context(), c.Path)
				assert.NoError(t, readErr)
				assert.NoError(t, c.Release())

				return
			}

			var captureErr *CaptureError
			if assert.ErrorAs(t, err, &captureErr) {
				assert.Equal(t, CaptureNoKeptCopy, captureErr.Reason)
			}
		})
		wg.Go(func() {
			assert.NoError(t, s.Sweep())
		})
	}
	wg.Wait()

	assert.LessOrEqual(t, len(dirNames(t, s.kept)), 1)
	assert.Empty(t, dirNames(t, s.captures))
}

func TestParseCaptureName(t *testing.T) {
	for name, wantOK := range map[string]bool{
		"123-1800000000000000000-42": true,
		"0-1800000000000000000-42":   false,
		"-1-1800000000000000000-42":  false,
		"abc-1800000000000000000-42": false,
		"123-abc-42":                 false,
		"123-1800000000000000000":    false,
		"123":                        false,
	} {
		pid, at, ok := parseCaptureName(name)

		assert.Equal(t, wantOK, ok, name)
		if wantOK {
			assert.Equal(t, 123, pid)
			assert.Equal(t, int64(1_800_000_000_000_000_000), at.UnixNano())
		}
	}
}

// Private — test helpers.

func newPriorCopies(t *testing.T) *PriorCopies {
	t.Helper()

	return NewPriorCopies(paths.FromHome(t.TempDir()))
}

func seedDerivedData(t *testing.T, iteration int64) (string, string) {
	t.Helper()

	dd := t.TempDir()
	dir := paths.XcodeBuildDataDir(dd)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	db := filepath.Join(dir, paths.XcodeBuildDBFileName)
	builddbtest.Write(t, db, iteration, []builddbtest.Row{{Key: "CA", BuiltAt: iteration, Signature: 42}})

	return dd, db
}

// copyClone stands in for clonefile on a file system without it.
func copyClone(src, dst string) error {
	data, err := os.ReadFile(src)
	if err == nil {
		err = os.WriteFile(dst, data, 0o600)
	}

	return err //nolint:wrapcheck // a stand-in for cloneFile
}

func unsupportedClone(src, _ string) error {
	return fmt.Errorf("%w: %s", errCloneUnsupported, src)
}

func second[T any](_ T, err error) error { return err }

func readFile(t *testing.T, path string) []byte {
	t.Helper()

	data, err := os.ReadFile(path)
	require.NoError(t, err)

	return data
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	require.NoError(t, err)

	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}

	return names
}

func treeOf(t *testing.T, root string) []string {
	t.Helper()

	var tree []string
	require.NoError(t, filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		tree = append(tree, path)

		return err
	}))

	return tree
}
