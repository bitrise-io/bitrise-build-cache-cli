//go:build unit

package buildanalyzer

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

// TestReadBuildDB_InMemoryJoin builds the llbuild table layout in a temp file,
// inserts three key_names / rule_results rows and asserts ReadBuildDB joins
// them cleanly. The reader pulls `start` (REAL) and `signature` (INTEGER)
// alongside `built_at` (INTEGER iteration counter).
func TestReadBuildDB_InMemoryJoin(t *testing.T) {
	path := prepareTempDB(t, []insertRow{
		{keyID: 1, key: "CP0:::Compile Foo.swift", builtAt: 5, start: 100.5, signature: 7750609086073513320},
		{keyID: 2, key: "CP0:::Link Foo", builtAt: 4, computedAt: 2, start: 102.0, signature: 4762648219942629023},
		{keyID: 3, key: "N/tmp/Foo.swift", builtAt: 5, start: 100.1, signature: 1},
	}, 5)

	snap, err := ReadBuildDB(t.Context(), path)
	require.NoError(t, err)
	require.Equal(t, int64(5), snap.Iteration)
	require.Len(t, snap.Rules, 3)

	swift, ok := snap.Rules["CP0:::Compile Foo.swift"]
	require.True(t, ok)
	require.Equal(t, int64(5), swift.Iteration)
	require.NotEmpty(t, swift.Signature)
	require.InDelta(t, 100.5, swift.BuiltAtStart, 0)

	link, ok := snap.Rules["CP0:::Link Foo"]
	require.True(t, ok)
	require.Equal(t, int64(4), link.Iteration)
	require.Equal(t, int64(2), link.ComputedAt, "a rerun that reproduced its value keeps the older computed_at")
	require.NotEqual(t, swift.Signature, link.Signature)

	node, ok := snap.Rules["N/tmp/Foo.swift"]
	require.True(t, ok)
	require.Equal(t, []byte{0, 0, 0, 0, 0, 0, 0, 1}, node.Signature)
}

func TestReadBuildDB_SignatureIsTheBigEndianBitPattern(t *testing.T) {
	path := prepareTempDB(t, []insertRow{
		{keyID: 1, key: "CA", builtAt: 1, signature: 7750609086073513320},
		{keyID: 2, key: "CB", builtAt: 1, signature: -6934726396605634626},
		{keyID: 3, key: "CC", builtAt: 1, signature: 0x0102},
		{keyID: 4, key: "CD", builtAt: 1, signature: 0x0009bf5f920645e2},
	}, 1)

	snap, err := ReadBuildDB(t.Context(), path)

	require.NoError(t, err)
	assert.Equal(t, "6b8fb1e63853a568", hex.EncodeToString(snap.Rules["CA"].Signature))
	assert.Equal(t, "9fc2e71583cbe7be", hex.EncodeToString(snap.Rules["CB"].Signature), "two's complement, as llbuild stored it")
	assert.Equal(t, "0000000000000102", hex.EncodeToString(snap.Rules["CC"].Signature))
	assert.Equal(t, "0009bf5f920645e2", hex.EncodeToString(snap.Rules["CD"].Signature), "leading zero bytes kept")
}

func TestReadBuildDB_RecordsTheClientVersionWithoutCheckingIt(t *testing.T) {
	path := prepareTempDB(t, []insertRow{{keyID: 1, key: "CA", builtAt: 1}}, 1)
	execOn(t, path, "UPDATE info SET client_version = 10")

	snap, err := ReadBuildDB(t.Context(), path)

	require.NoError(t, err)
	assert.Equal(t, int64(10), snap.ClientVersion)
	assert.Contains(t, snap.Rules, "CA")
}

func TestReadBuildDB_RefusesASchemaItDoesNotDecode(t *testing.T) {
	for name, tc := range map[string]struct{ stmt, values string }{
		"barrier slots": {"UPDATE info SET version = 15", "version 15, client_version 9"},
		"no info row":   {"DELETE FROM info", "version 0, client_version 0"},
		"no info table": {"DROP TABLE info", "version 0, client_version 0"},
	} {
		t.Run(name, func(t *testing.T) {
			path := prepareTempDB(t, []insertRow{{keyID: 1, key: "CA", builtAt: 1}}, 1)
			execOn(t, path, tc.stmt)

			_, err := ReadBuildDB(t.Context(), path)

			require.ErrorIs(t, err, ErrBuildDBUnsupportedSchema)
			assert.ErrorContains(t, err, tc.values)
		})
	}
}

func TestReadBuildDB_RefusesAnEmptyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "build.db")
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	_, err := ReadBuildDB(t.Context(), path)

	require.ErrorIs(t, err, ErrBuildDBUnsupportedSchema)
}

// TestReadBuildDB_ReadsTheIDZeroInfoRow: llbuild writes the iteration to the id-0 row only.
func TestReadBuildDB_ReadsTheIDZeroInfoRow(t *testing.T) {
	path := prepareTempDB(t, []insertRow{{keyID: 1, key: "CA", builtAt: 5}}, 5)
	execOn(t, path, "INSERT INTO info(id, version, client_version, iteration) VALUES (1, 16, 8, 99)")

	snap, err := ReadBuildDB(t.Context(), path)

	require.NoError(t, err)
	assert.Equal(t, int64(5), snap.Iteration)
	assert.Equal(t, int64(9), snap.ClientVersion)
}

// TestReadBuildDB_ParsesDependenciesBLOB decodes the little-endian, flag-tagged
// uint64 slots of `rule_results.dependencies`: a Command rule pointing at a
// Node, which itself points at an upstream Command, surfaces as two
// Snapshot.Deps rows.
func TestReadBuildDB_ParsesDependenciesBLOB(t *testing.T) {
	// Command 1 reads Node 3. Node 3 is produced by Command 2. Command 2
	// has no deps. The walker's `C -> N -> C` hop needs both halves.
	path := prepareTempDB(t, []insertRow{
		{keyID: 1, key: "CP0:::CompileFoo", builtAt: 5, start: 1, signature: 111, depIDs: []int64{3}},
		{keyID: 2, key: "CP0:::EmitBar", builtAt: 5, start: 1, signature: 222},
		{keyID: 3, key: "N/tmp/Bar.o", builtAt: 5, start: 1, signature: 333, depIDs: []int64{2}},
	}, 5)

	snap, err := ReadBuildDB(t.Context(), path)
	require.NoError(t, err)
	require.NotNil(t, snap.Deps)

	require.ElementsMatch(t, []string{"N/tmp/Bar.o"}, snap.Deps["CP0:::CompileFoo"])
	require.ElementsMatch(t, []string{"CP0:::EmitBar"}, snap.Deps["N/tmp/Bar.o"])
	require.NotContains(t, snap.Deps, "CP0:::EmitBar", "rules with no deps BLOB are absent from the adjacency")
}

// TestReadBuildDB_DropsUnknownDepIDs: a dep whose key_id has no rule_results
// row is dropped, even when key_names holds its key.
func TestReadBuildDB_DropsUnknownDepIDs(t *testing.T) {
	path := prepareTempDB(t, []insertRow{
		{keyID: 1, key: "CA", builtAt: 1, start: 1, signature: 1, depIDs: []int64{2, 999}},
	}, 1)
	execOn(t, path, "INSERT INTO key_names(id, key) VALUES (2, 'N/never-built')")

	snap, err := ReadBuildDB(t.Context(), path)
	require.NoError(t, err)
	require.NotContains(t, snap.Deps, "CA", "a rule left with no deps has no entry")
}

func TestReadBuildDB_DropsDepsThatCannotTriggerARerun(t *testing.T) {
	const orderOnly, singleUse = 1, 2
	path := prepareTempDB(t, []insertRow{
		{keyID: 1, key: "CP0:::Ld", builtAt: 1, depSlots: []uint64{2 << 2, 3<<2 | orderOnly, 4<<2 | singleUse}},
		{keyID: 2, key: "N/a.o", builtAt: 1},
		{keyID: 3, key: "N<gate>", builtAt: 1},
		{keyID: 4, key: "Xjob", builtAt: 1, depSlots: []uint64{2<<2 | singleUse}},
	}, 1)

	snap, err := ReadBuildDB(t.Context(), path)

	require.NoError(t, err)
	assert.Equal(t, map[string][]string{"CP0:::Ld": {"N/a.o"}}, snap.Deps)
}

func TestReadBuildDB_ListsEachDepOnce(t *testing.T) {
	const orderOnly = 1
	path := prepareTempDB(t, []insertRow{
		{keyID: 1, key: "CP0:::Ld", builtAt: 1, depSlots: []uint64{3<<2 | orderOnly, 2 << 2, 4 << 2, 2 << 2, 3 << 2, 4 << 2}},
		{keyID: 2, key: "N/a.o", builtAt: 1},
		{keyID: 3, key: "N/b.o", builtAt: 1},
		{keyID: 4, key: "N/c.o", builtAt: 1},
	}, 1)

	snap, err := ReadBuildDB(t.Context(), path)

	require.NoError(t, err)
	assert.Equal(t, []string{"N/a.o", "N/c.o", "N/b.o"}, snap.Deps["CP0:::Ld"], "first plain slot wins the order")
}

// TestLocateBuildDB_PresentAndAbsent exercises both the happy path and the
// soft-fail `("", nil)` contract LocateManifest also honors.
func TestLocateBuildDB_PresentAndAbsent(t *testing.T) {
	dir := t.TempDir()
	path, err := LocateBuildDB(dir)
	require.NoError(t, err)
	require.Empty(t, path)

	// Lay a dummy file at the expected location.
	target := filepath.Join(dir, "Build", "Intermediates.noindex", "XCBuildData", "build.db")
	require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
	require.NoError(t, os.WriteFile(target, nil, 0o600))

	path, err = LocateBuildDB(dir)
	require.NoError(t, err)
	require.Equal(t, target, path)
}

func TestReadBuildDB_PathsThatAreNotURISafe(t *testing.T) {
	src := prepareTempDB(t, []insertRow{{keyID: 1, key: "CA", builtAt: 1}}, 1)

	// Labels, not the names: a subtest's TempDir keeps `#` and `%` from its name.
	for label, name := range map[string]string{"hash": "App#2-abc", "question": "App?q-abc", "percent": "App%41-abc", "space": "My App-abc"} {
		for _, form := range []string{"absolute", "relative", "double-slash"} {
			t.Run(label+" "+form, func(t *testing.T) {
				root := t.TempDir()
				path := filepath.Join(name, "build.db")
				require.NoError(t, os.Mkdir(filepath.Join(root, name), 0o755))
				copyFile(t, src, filepath.Join(root, path))
				switch form {
				case "relative":
					t.Chdir(root)
				case "double-slash":
					path = "/" + filepath.Join(root, path)
				default:
					path = filepath.Join(root, path)
				}
				before := listTree(t, root)

				snap, err := ReadBuildDB(t.Context(), path)

				assert.Equal(t, before, listTree(t, root), "the read creates no file")
				require.NoError(t, err)
				assert.Contains(t, snap.Rules, "CA")
			})
		}
	}
}

// TestReadBuildDB_ReadsUncheckpointedWAL: a writer still holding the DB keeps
// its commits in build.db-wal, which an immutable open would not see.
func TestReadBuildDB_ReadsUncheckpointedWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "build.db")
	writeLlbuildFixture(t, path, 3, []srcRow{{keyID: 1, key: "CA"}})

	writer, err := sql.Open("sqlite", "file:"+path)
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

	snap, err := ReadBuildDB(t.Context(), path)

	require.NoError(t, err)
	assert.Equal(t, int64(4), snap.Iteration)
	assert.Contains(t, snap.Rules, "CB")
}

// TestReadBuildDB_RefusesABuildInProgress: llbuild runs a whole build in one
// BEGIN EXCLUSIVE transaction of a rollback-journal DB.
func TestReadBuildDB_RefusesABuildInProgress(t *testing.T) {
	path := prepareTempDB(t, []insertRow{{keyID: 1, key: "CA", builtAt: 1}}, 1)

	writer, err := sql.Open("sqlite", "file:"+path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = writer.Close() })
	conn, err := writer.Conn(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	for _, stmt := range []string{"BEGIN EXCLUSIVE", "UPDATE rule_results SET built_at = 2", "UPDATE info SET iteration = 2"} {
		_, err := conn.ExecContext(t.Context(), stmt)
		require.NoError(t, err, stmt)
	}
	require.FileExists(t, path+"-journal")

	_, err = ReadBuildDB(t.Context(), path)

	require.ErrorIs(t, err, ErrBuildDBInFlux)
}

func TestWhileUnchanged_RejectsAWriteDuringTheRead(t *testing.T) {
	for name, readErr := range map[string]error{"read ok": nil, "torn read": assert.AnError} {
		t.Run(name, func(t *testing.T) {
			path := prepareTempDB(t, []insertRow{{keyID: 1, key: "CA", builtAt: 1}}, 1)

			_, err := whileUnchanged(path, func() (int, error) {
				later := time.Now().Add(time.Hour)

				return 0, errors.Join(readErr, os.Chtimes(path, later, later))
			})

			require.ErrorIs(t, err, ErrBuildDBInFlux)
		})
	}
}

func TestWhileUnchanged_ReportsAStoppedReadAsStopped(t *testing.T) {
	path := prepareTempDB(t, []insertRow{{keyID: 1, key: "CA", builtAt: 1}}, 1)

	for _, ctxErr := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(ctxErr.Error(), func(t *testing.T) {
			_, err := whileUnchanged(path, func() (int, error) {
				later := time.Now().Add(time.Hour)

				return 0, errors.Join(fmt.Errorf("scan: %w", ctxErr), os.Chtimes(path, later, later))
			})

			require.ErrorIs(t, err, ctxErr)
			assert.NotErrorIs(t, err, ErrBuildDBInFlux)
		})
	}
}

// Private — test helpers.

// insertRow mirrors a rule_results+key_names pair; signature is the raw int64
// SQLite will treat as an INTEGER column, and a zero computedAt is builtAt.
// The dependency BLOB holds depIDs as untagged slots, then depSlots as given.
type insertRow struct {
	keyID      int64
	key        string
	builtAt    int64
	computedAt int64
	start      float64
	signature  int64
	depIDs     []int64
	depSlots   []uint64
}

// srcRow is a rule row built at the fixture's iteration, with no deps.
type srcRow struct {
	keyID int64
	key   string
}

// prepareTempDB writes a build.db holding rows under t.TempDir and returns its path.
func prepareTempDB(t *testing.T, rows []insertRow, iteration int64) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "build.db")
	seedBuildDB(t, path, rows, iteration)

	return path
}

// writeLlbuildFixture writes a build.db at path whose rows were all built at iteration.
func writeLlbuildFixture(t *testing.T, path string, iteration int64, rows []srcRow) {
	t.Helper()

	full := make([]insertRow, 0, len(rows))
	for _, r := range rows {
		full = append(full, insertRow{keyID: r.keyID, key: r.key, builtAt: iteration, signature: 42})
	}

	seedBuildDB(t, path, full, iteration)
}

// seedBuildDB lays Xcode 26's build.db schema out at path.
func seedBuildDB(t *testing.T, path string, rows []insertRow, iteration int64) {
	t.Helper()

	db, err := sql.Open("sqlite", "file:"+path)
	require.NoError(t, err)
	defer db.Close()

	const schema = `
CREATE TABLE info (id INTEGER PRIMARY KEY, version INTEGER, client_version INTEGER, iteration INTEGER);
CREATE TABLE key_names (id INTEGER PRIMARY KEY, key STRING UNIQUE);
CREATE TABLE rule_results (key_id INTEGER PRIMARY KEY, value BLOB, signature INTEGER, built_at INTEGER, computed_at INTEGER, start REAL, end REAL, dependencies BLOB, FOREIGN KEY(key_id) REFERENCES key_names(id));
`
	_, err = db.ExecContext(t.Context(), schema)
	require.NoError(t, err)

	_, err = db.ExecContext(t.Context(), "INSERT INTO info(id, version, client_version, iteration) VALUES (0, 17, 9, ?)", iteration)
	require.NoError(t, err)

	for _, r := range rows {
		_, err = db.ExecContext(t.Context(), "INSERT INTO key_names(id, key) VALUES (?, ?)", r.keyID, r.key)
		require.NoError(t, err)

		var deps any // NULL when there are none
		if len(r.depIDs)+len(r.depSlots) > 0 {
			var raw []byte
			for _, id := range r.depIDs {
				raw = binary.LittleEndian.AppendUint64(raw, uint64(id)<<2) //nolint:gosec // raw bit pattern
			}
			for _, slot := range r.depSlots {
				raw = binary.LittleEndian.AppendUint64(raw, slot)
			}
			deps = raw
		}

		computedAt := r.computedAt
		if computedAt == 0 {
			computedAt = r.builtAt
		}

		_, err = db.ExecContext(t.Context(),
			"INSERT INTO rule_results(key_id, value, signature, built_at, computed_at, start, end, dependencies) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
			r.keyID, []byte{0}, r.signature, r.builtAt, computedAt, r.start, r.start+0.01, deps)
		require.NoError(t, err)
	}
}

// execOn runs stmts against the DB at path.
func execOn(t *testing.T, path string, stmts ...string) {
	t.Helper()

	db, err := sql.Open("sqlite", "file:"+path)
	require.NoError(t, err)
	defer db.Close()

	for _, stmt := range stmts {
		_, err := db.ExecContext(t.Context(), stmt)
		require.NoError(t, err, stmt)
	}
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()

	data, err := os.ReadFile(src)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(dst, data, 0o600))
}

// listTree returns every path under root, relative to it.
func listTree(t *testing.T, root string) []string {
	t.Helper()

	var paths []string
	require.NoError(t, filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		rel, relErr := filepath.Rel(root, path)
		paths = append(paths, rel)

		return errors.Join(err, relErr)
	}))

	return paths
}
