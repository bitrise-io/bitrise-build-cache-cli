// Package builddbtest writes llbuild build.db fixtures, so tests need no real Xcode build.
package builddbtest

import (
	"cmp"
	"database/sql"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite" // pure-Go sqlite driver registration
)

// schemaVersion is the llbuild schema builddb decodes.
const schemaVersion = 17

// Row is one rule: its key_names entry and its rule_results row.
type Row struct {
	Key string
	// KeyID zero takes the row's 1-based position.
	KeyID   int64
	BuiltAt int64
	// ComputedAt zero means BuiltAt; write 0 or NULL with Exec.
	ComputedAt int64
	Start      float64
	Signature  int64
	// Value nil is a successful command's kind byte alone.
	Value []byte
	// Deps are other rows' keys, written as untagged slots; Slots follow them as given.
	Deps  []string
	Slots []uint64
}

// TempDB writes a build.db under a fresh temp dir and returns its path.
func TempDB(tb testing.TB, iteration int64, rows []Row) string {
	tb.Helper()

	path := filepath.Join(tb.TempDir(), "build.db")
	Write(tb, path, iteration, rows)

	return path
}

// Write lays llbuild's build.db schema out at path: the id-0 info row (schema 17, client_version 9)
// at iteration, then rows.
func Write(tb testing.TB, path string, iteration int64, rows []Row) {
	tb.Helper()

	require.NoError(tb, os.MkdirAll(filepath.Dir(path), 0o755))
	db, err := sql.Open("sqlite", "file:"+path)
	require.NoError(tb, err)
	defer db.Close()

	const schema = `
CREATE TABLE info (id INTEGER PRIMARY KEY, version INTEGER, client_version INTEGER, iteration INTEGER);
CREATE TABLE key_names (id INTEGER PRIMARY KEY, key STRING UNIQUE);
CREATE TABLE rule_results (key_id INTEGER PRIMARY KEY, value BLOB, signature INTEGER, built_at INTEGER, computed_at INTEGER, start REAL, end REAL, dependencies BLOB, FOREIGN KEY(key_id) REFERENCES key_names(id));
`
	_, err = db.ExecContext(tb.Context(), schema)
	require.NoError(tb, err)

	_, err = db.ExecContext(tb.Context(), "INSERT INTO info(id, version, client_version, iteration) VALUES (0, ?, 9, ?)", schemaVersion, iteration)
	require.NoError(tb, err)

	ids := make(map[string]int64, len(rows))
	for i, r := range rows {
		ids[r.Key] = cmp.Or(r.KeyID, int64(i+1))
	}

	for _, r := range rows {
		_, err = db.ExecContext(tb.Context(), "INSERT INTO key_names(id, key) VALUES (?, ?)", ids[r.Key], r.Key)
		require.NoError(tb, err)

		value := r.Value
		if value == nil {
			value = []byte{10}
		}

		_, err = db.ExecContext(tb.Context(),
			"INSERT INTO rule_results(key_id, value, signature, built_at, computed_at, start, end, dependencies) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
			ids[r.Key], value, r.Signature, r.BuiltAt, cmp.Or(r.ComputedAt, r.BuiltAt), r.Start, r.Start+0.01, depBlob(tb, r, ids))
		require.NoError(tb, err)
	}
}

// Exec runs stmts on the build.db at path, e.g. to break its schema.
func Exec(tb testing.TB, path string, stmts ...string) {
	tb.Helper()

	db, err := sql.Open("sqlite", "file:"+path)
	require.NoError(tb, err)
	defer db.Close()

	for _, stmt := range stmts {
		_, err := db.ExecContext(tb.Context(), stmt)
		require.NoError(tb, err, stmt)
	}
}

// depBlob is r's dependencies BLOB, NULL when it has none.
func depBlob(tb testing.TB, r Row, ids map[string]int64) any {
	tb.Helper()

	if len(r.Deps)+len(r.Slots) == 0 {
		return nil
	}

	var raw []byte
	for _, dep := range r.Deps {
		id, ok := ids[dep]
		require.True(tb, ok, "dep %q is no row's key", dep)
		raw = binary.LittleEndian.AppendUint64(raw, uint64(id)<<2) //nolint:gosec // a small positive id
	}

	for _, slot := range r.Slots {
		raw = binary.LittleEndian.AppendUint64(raw, slot)
	}

	return raw
}
