//go:build unit

package invocationparent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func fakeRegistry(t *testing.T, live map[int]int64) Registry {
	t.Helper()

	return Registry{
		dir: t.TempDir(),
		startTimeMS: func(pid int) (int64, error) {
			if start, ok := live[pid]; ok {
				return start, nil
			}

			return 0, errors.New("no such process")
		},
	}
}

func seed(t *testing.T, r Registry, rec record) {
	t.Helper()
	require.NoError(t, r.write(rec))
}

func TestRegistry_RegisterLookupRelease(t *testing.T) {
	r := New(filepath.Join(t.TempDir(), "parents"))
	start, err := processStartTimeMS(os.Getpid())
	require.NoError(t, err)

	release, err := r.Register("inv-1")
	require.NoError(t, err)

	id, ok := r.Lookup(os.Getpid(), start)
	assert.True(t, ok)
	assert.Equal(t, "inv-1", id)

	release()
	release()

	_, ok = r.Lookup(os.Getpid(), start)
	assert.False(t, ok)
	assert.NoFileExists(t, r.path(os.Getpid()))
}

func TestRegistry_LookupIgnoresAndPrunesReusedPID(t *testing.T) {
	r := fakeRegistry(t, map[int]int64{10: 2000})
	seed(t, r, record{PID: 10, StartTimeMS: 1000, InvocationID: "dead-holder"})

	_, ok := r.Lookup(10, 2000)

	assert.False(t, ok)
	assert.NoFileExists(t, r.path(10))
}

func TestRegistry_LookupKeepsLiveRecordOnStaleQuery(t *testing.T) {
	r := fakeRegistry(t, map[int]int64{10: 2000})
	seed(t, r, record{PID: 10, StartTimeMS: 2000, InvocationID: "live"})

	_, ok := r.Lookup(10, 1000)

	assert.False(t, ok)
	assert.FileExists(t, r.path(10))
}

func TestRegistry_LookupRequiresStartTime(t *testing.T) {
	r := fakeRegistry(t, map[int]int64{10: 0})
	seed(t, r, record{PID: 10, StartTimeMS: 0, InvocationID: "x"})

	_, ok := r.Lookup(10, 0)

	assert.False(t, ok)
}

func TestRegistry_Prune(t *testing.T) {
	r := fakeRegistry(t, map[int]int64{10: 1000, 11: 5000})
	seed(t, r, record{PID: 10, StartTimeMS: 1000, InvocationID: "live"})
	seed(t, r, record{PID: 11, StartTimeMS: 1000, InvocationID: "reused"})
	seed(t, r, record{PID: 12, StartTimeMS: 1000, InvocationID: "dead"})
	corrupt := filepath.Join(r.dir, "13.json")
	require.NoError(t, os.WriteFile(corrupt, []byte("{"), 0o600))

	r.Prune()

	assert.FileExists(t, r.path(10))
	assert.NoFileExists(t, r.path(11))
	assert.NoFileExists(t, r.path(12))
	assert.NoFileExists(t, corrupt)
}
