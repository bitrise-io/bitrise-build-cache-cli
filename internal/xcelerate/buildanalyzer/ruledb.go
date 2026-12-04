package buildanalyzer

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite" // pure-Go sqlite driver registration

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
)

// RuleResult is one joined row from `key_names` × `rule_results`.
//
// Field semantics discovered by inspecting a real Xcode 26 build.db on disk
// (see the build.db section of docs/xcode-build-analyzer.md):
//   - Key is the raw llbuild rule-key, which for commands is the manifest
//     command name prefixed with a one-byte rule-kind tag — `C` for a
//     Command rule, `N` for a Node (file / virtual node) rule. The reader
//     keeps the tag so callers decide their own matching strategy.
//   - Iteration is the rule's `built_at`, the iteration the rule last ran:
//     llbuild writes a row only when it runs the task. The classifier uses
//     this for the ReasonSkippedUpToDate / ReasonRanThisBuild split.
//   - ComputedAt is the rule's `computed_at`, the iteration its value last
//     changed; a run that reproduces the same value leaves it behind.
//   - BuiltAtStart is the `start` REAL column (mach-absolute-time-based
//     seconds since boot, NOT CF absolute time; not comparable to
//     xcactivitylog timestamps). Kept as raw seconds for callers that need
//     per-rule ordering within a single build.
//   - Signature is the rule's opaque llbuild signature: the INTEGER column's
//     big-endian bytes, leading zero bytes dropped.
//   - Value is the opaque llbuild rule-value blob, not interpreted here.
type RuleResult struct {
	Key          string
	Iteration    int64
	ComputedAt   int64
	BuiltAtStart float64
	Signature    []byte
	Value        []byte
}

// Snapshot is the fully-joined build.db contents. Rules is keyed by raw
// rule-key; Classify looks a task's command up as `C` + ManifestKey.
// Iteration carries `info.iteration` — the current build's
// monotonically-growing counter, used by Classify to split
// ReasonRanThisBuild vs. ReasonSkippedUpToDate on the Xcode 26 schema where
// `rule_results.built_at` turned out to be an iteration counter, not a
// timestamp (see the build.db section of docs/xcode-build-analyzer.md).
//
// Deps is the per-rule upstream adjacency — for each rule key, each once, the
// inputs whose value change (an input's computed_at past the rule's built_at)
// makes llbuild rerun it. Xcode 26 does NOT ship a
// separate `rule_dependencies` table despite what llbuild's public docs
// suggest: the edges live inside a BLOB column (`rule_results.dependencies`),
// see resolveDepBlob. Rules with no such edge have no Deps entry.
type Snapshot struct {
	Rules     map[string]RuleResult
	Deps      map[string][]string
	Iteration int64
	// ClientVersion is llbuild's key and value encoding version; unchecked, as no bump re-encoded `C` command keys.
	ClientVersion int64
}

// LocateBuildDB returns `<derivedData>/Build/Intermediates.noindex/XCBuildData/build.db`:
// Xcode 26 keeps one DB there for every `.xcbuilddata` sibling.
// Empty + nil error signals "no DB to read against" (clean project or wrong
// DerivedData path) so the CLI can fall back to a report without execution reasons.
func LocateBuildDB(derivedData string) (string, error) {
	path := filepath.Join(paths.XcodeBuildDataDir(derivedData), paths.XcodeBuildDBFileName)

	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}

		return "", fmt.Errorf("stat %s: %w", path, err)
	}

	if info.IsDir() {
		return "", fmt.Errorf("%s is a directory, expected file", path)
	}

	return path, nil
}

// ErrBuildDBUnsupportedSchema means build.db's schema version is not one the reader decodes.
var ErrBuildDBUnsupportedSchema = errors.New("unsupported build.db schema")

// ErrBuildDBInFlux means build.db changed during a read or holds a hot journal, so the read may be torn or a later build's.
var ErrBuildDBInFlux = errors.New("build.db is being written, or left mid-write by a build that did not finish")

// ReadBuildDB opens path read-only and returns a Snapshot joining every
// `rule_results` row to its `key_names.key`. We hold no handles after return.
func ReadBuildDB(ctx context.Context, path string) (Snapshot, error) {
	return whileUnchanged(path, func() (Snapshot, error) { return readBuildDB(ctx, path) })
}

func readBuildDB(ctx context.Context, path string) (Snapshot, error) {
	db, err := openBuildDB(path)
	if err != nil {
		return Snapshot{}, err
	}
	defer db.Close()

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// One transaction, so both reads see the same commit of a WAL-mode DB.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Snapshot{}, fmt.Errorf("begin read of %s: %w", path, err)
	}
	defer func() { _ = tx.Rollback() }()

	snap, err := readInfo(ctx, tx)
	if err != nil {
		return Snapshot{}, err
	}

	if snap.Rules, snap.Deps, err = readRules(ctx, tx); err != nil {
		return Snapshot{}, err
	}

	return snap, nil
}

// openBuildDB opens path read-only. Without a non-empty `-wal` it is `immutable`: llbuild holds an
// EXCLUSIVE lock for a whole build with a 5 s busy timeout, so a locking reader could fail it.
// whileUnchanged makes up for the missing lock.
func openBuildDB(path string) (*sql.DB, error) {
	query := "mode=ro&immutable=1"
	if info, err := os.Stat(path + "-wal"); err == nil && info.Size() > 0 {
		query = "mode=ro"
	}

	// Escaped, or a `#` / `?` in path cuts off mode=ro and SQLite creates the truncated path;
	// cleaned, or a leading `//` reads as a URI authority.
	dsn := (&url.URL{Scheme: "file", OmitHost: true, Path: filepath.Clean(path), RawQuery: query}).String()

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}

	return db, nil
}

// buildDBState is what a lock-free read is checked against: llbuild runs a build in one EXCLUSIVE
// transaction, so its `-journal` exists from the first write to the build's end.
type buildDBState struct {
	modTime  time.Time
	size     int64
	midWrite bool
}

func statBuildDB(path string) (buildDBState, error) {
	info, err := os.Stat(path)
	if err != nil {
		return buildDBState{}, fmt.Errorf("stat %s: %w", path, err)
	}

	journal, err := os.Stat(path + "-journal")

	return buildDBState{modTime: info.ModTime(), size: info.Size(), midWrite: err == nil && journal.Size() > 0}, nil
}

// whileUnchanged runs read and fails with ErrBuildDBInFlux unless path was idle and unchanged throughout;
// a context error from read is returned as is.
func whileUnchanged[T any](path string, read func() (T, error)) (T, error) {
	var zero T

	before, err := statBuildDB(path)
	if err != nil {
		return zero, err
	}

	if before.midWrite {
		return zero, ErrBuildDBInFlux
	}

	out, readErr := read()

	after, err := statBuildDB(path)
	switch {
	case errors.Is(readErr, context.Canceled), errors.Is(readErr, context.DeadlineExceeded):
		// A stopped read says nothing about the DB.
		return zero, readErr
	case err != nil:
		return zero, err
	case after.midWrite || after.size != before.size || !after.modTime.Equal(before.modTime):
		return zero, ErrBuildDBInFlux
	case readErr != nil:
		return zero, readErr
	}

	return out, nil
}

// queryer is a *sql.DB or a *sql.Tx.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// readInfo returns a Snapshot holding the id-0 `info` row's iteration and client version.
func readInfo(ctx context.Context, db queryer) (Snapshot, error) {
	var hasInfo bool
	if err := db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'info')").Scan(&hasInfo); err != nil {
		return Snapshot{}, fmt.Errorf("read info: %w", err)
	}

	var (
		version int64
		snap    Snapshot
	)
	// No info table or row is version 0: llbuild itself recreates such a DB.
	if hasInfo {
		row := db.QueryRowContext(ctx, "SELECT version, client_version, iteration FROM info WHERE id = 0")
		if err := row.Scan(&version, &snap.ClientVersion, &snap.Iteration); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return Snapshot{}, fmt.Errorf("read info: %w", err)
		}
	}

	if version != buildDBSchemaVersion {
		return Snapshot{}, fmt.Errorf("%w: version %d, client_version %d", ErrBuildDBUnsupportedSchema, version, snap.ClientVersion)
	}

	return snap, nil
}

// buildDBSchemaVersion is the llbuild schema whose dependency slots resolveDepBlob decodes; 15 and 16 added barriers.
const buildDBSchemaVersion = 17

// readRules returns (rules by key, adjacency by key).
//
// Two-pass: the first pass loads every row so the second can resolve each
// `dependencies` BLOB's key_ids (see resolveDepBlob) back into string keys.
// A dependency whose key has no `rule_results` row is dropped.
func readRules(ctx context.Context, db queryer) (map[string]RuleResult, map[string][]string, error) {
	const q = `
SELECT r.key_id, k.key, r.built_at, r.computed_at, r.start, r.signature, r.value, r.dependencies
FROM rule_results r
JOIN key_names k ON k.id = r.key_id
`
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return nil, nil, fmt.Errorf("query rule_results: %w", err)
	}
	defer rows.Close()

	type pending struct {
		key     string
		depsRaw []byte
	}

	rules := make(map[string]RuleResult, 1024)
	keyByID := make(map[int64]string, 1024)
	pendings := make([]pending, 0, 1024)

	for rows.Next() {
		var (
			keyID      int64
			key        string
			builtAt    int64
			computedAt int64
			start      sql.NullFloat64
			signature  sql.NullInt64
			value      []byte
			depsRaw    []byte
		)

		if err := rows.Scan(&keyID, &key, &builtAt, &computedAt, &start, &signature, &value, &depsRaw); err != nil {
			return nil, nil, fmt.Errorf("scan rule_results row: %w", err)
		}

		rules[key] = RuleResult{
			Key:          key,
			Iteration:    builtAt,
			ComputedAt:   computedAt,
			BuiltAtStart: start.Float64,
			Signature:    signatureBytes(signature),
			Value:        value,
		}
		keyByID[keyID] = key
		if len(depsRaw) > 0 {
			pendings = append(pendings, pending{key: key, depsRaw: depsRaw})
		}
	}

	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate rule_results: %w", err)
	}

	deps := make(map[string][]string, len(pendings))
	seen := make(map[int64]struct{})
	for _, p := range pendings {
		resolved := resolveDepBlob(p.depsRaw, keyByID, seen)
		if len(resolved) > 0 {
			deps[p.key] = resolved
		}
	}

	return rules, deps, nil
}

// resolveDepBlob decodes llbuild's dependency list: little-endian uint64 slots
// of `key_id<<2 | singleUse<<1 | orderOnly` (SQLiteBuildDB.cpp). llbuild never
// reruns a rule for an order-only or single-use input, so those are left out.
// A BLOB whose length is not a multiple of 8 is malformed and dropped.
func resolveDepBlob(raw []byte, keyByID map[int64]string, seen map[int64]struct{}) []string {
	if len(raw)%8 != 0 {
		return nil
	}

	clear(seen)

	out := make([]string, 0, len(raw)/8)
	for i := 0; i+8 <= len(raw); i += 8 {
		slot := binary.LittleEndian.Uint64(raw[i : i+8])
		if slot&depFlags != 0 {
			continue
		}

		id := int64(slot >> 2) //nolint:gosec // a 62-bit key_id fits
		if _, dup := seen[id]; dup {
			continue
		}

		seen[id] = struct{}{}
		if k, ok := keyByID[id]; ok {
			out = append(out, k)
		}
	}

	return out
}

// depFlags are a dependency slot's orderOnly and singleUse bits.
const depFlags = 0b11

// signatureBytes serializes the SQLite INTEGER signature big-endian, so its
// hex rendering in the Task JSON is the same on every host.
func signatureBytes(signature sql.NullInt64) []byte {
	if !signature.Valid {
		return nil
	}

	// int64 → uint64 is a reinterpret of the two's-complement bit pattern — we
	// want the raw 8 bytes llbuild stashed, not the arithmetic value, so the
	// overflow warning is a false positive here.
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(signature.Int64)) //nolint:gosec // raw bit pattern, no overflow risk

	// Strip leading zeros so small signatures (test fixtures) don't render as
	// "0000000000000539" — the raw rule-signature can occupy fewer bytes and
	// the hex shape is still unique.
	start := 0
	for start < 7 && b[start] == 0 {
		start++
	}

	return append([]byte(nil), b[start:]...)
}
