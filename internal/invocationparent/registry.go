// Package invocationparent records which invocation ID a live wrapper process
// hands its child, keyed by the wrapper's PID and start time, so the xcelerate
// proxy can attribute builds whose launcher env it cannot read.
package invocationparent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/shirou/gopsutil/v4/process"
)

const recordExt = ".json"

// Registry is a directory holding one record file per registered process.
type Registry struct {
	dir string
	// startTimeMS resolves a live process's start time; an error means the process is gone.
	startTimeMS func(pid int) (int64, error)
}

type record struct {
	PID          int    `json:"pid"`
	StartTimeMS  int64  `json:"startTimeMs"`
	InvocationID string `json:"invocationId"`
}

func New(dir string) Registry {
	return Registry{dir: dir, startTimeMS: processStartTimeMS}
}

// Register records the current process as the parent of invocationID. The
// returned func removes the record and is safe to call more than once.
func (r Registry) Register(invocationID string) (func(), error) {
	pid := os.Getpid()

	start, err := r.startTimeMS(pid)
	if err != nil {
		return nil, fmt.Errorf("resolve own start time: %w", err)
	}

	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		return nil, fmt.Errorf("create %s: %w", r.dir, err)
	}

	r.Prune()

	if err := r.write(record{PID: pid, StartTimeMS: start, InvocationID: invocationID}); err != nil {
		return nil, err
	}

	var once sync.Once
	path := r.path(pid)

	return func() { once.Do(func() { _ = os.Remove(path) }) }, nil
}

// Lookup returns the invocation ID registered by the process (pid, startTimeMS).
// A record left behind by an earlier, now-dead holder of pid is removed.
func (r Registry) Lookup(pid int, startTimeMS int64) (string, bool) {
	if pid <= 0 || startTimeMS == 0 {
		return "", false
	}

	rec, err := r.read(r.path(pid))
	if err != nil {
		return "", false
	}

	if rec.StartTimeMS != startTimeMS {
		r.removeIfStale(rec)

		return "", false
	}

	return rec.InvocationID, rec.InvocationID != ""
}

// Prune removes records whose process is gone or whose PID was reused.
func (r Registry) Prune() {
	dirEntries, err := os.ReadDir(r.dir)
	if err != nil {
		return
	}

	for _, de := range dirEntries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), recordExt) {
			continue
		}

		path := filepath.Join(r.dir, de.Name())

		rec, err := r.read(path)
		if err != nil {
			_ = os.Remove(path)

			continue
		}

		r.removeIfStale(rec)
	}
}

func (r Registry) removeIfStale(rec record) {
	if live, err := r.startTimeMS(rec.PID); err == nil && live == rec.StartTimeMS {
		return
	}

	_ = os.Remove(r.path(rec.PID))
}

func (r Registry) path(pid int) string {
	return filepath.Join(r.dir, strconv.Itoa(pid)+recordExt)
}

func (r Registry) read(path string) (record, error) {
	data, err := os.ReadFile(path) //nolint:gosec // path is built from the registry dir and a PID
	if err != nil {
		return record{}, err //nolint:wrapcheck // callers only branch on success
	}

	var rec record
	if err := json.Unmarshal(data, &rec); err != nil {
		return record{}, err //nolint:wrapcheck // callers only branch on success
	}

	if rec.PID <= 0 {
		return record{}, errors.New("record without pid")
	}

	return rec, nil
}

func (r Registry) write(rec record) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encode record: %w", err)
	}

	tmp, err := os.CreateTemp(r.dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp record: %w", err)
	}

	_, writeErr := tmp.Write(data)
	closeErr := tmp.Close()

	if err := errors.Join(writeErr, closeErr); err != nil {
		_ = os.Remove(tmp.Name())

		return fmt.Errorf("write temp record: %w", err)
	}

	if err := os.Rename(tmp.Name(), r.path(rec.PID)); err != nil {
		_ = os.Remove(tmp.Name())

		return fmt.Errorf("publish record: %w", err)
	}

	return nil
}

func processStartTimeMS(pid int) (int64, error) {
	ctx := context.Background()

	//nolint:gosec // PIDs fit in int32.
	proc, err := process.NewProcessWithContext(ctx, int32(pid))
	if err != nil {
		return 0, err //nolint:wrapcheck // callers treat any error as "process gone"
	}

	return proc.CreateTimeWithContext(ctx) //nolint:wrapcheck // callers treat any error as "process gone"
}
