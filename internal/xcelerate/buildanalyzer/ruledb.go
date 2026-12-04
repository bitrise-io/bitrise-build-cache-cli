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
)

// RuleResult is one joined row from `key_names` × `rule_results`.
//
// Field semantics discovered by inspecting a real Xcode 26 build.db on disk
// (see the build.db section of docs/xcode-build-analyzer.md):
//   - Key is the raw llbuild rule-key, which for commands is the manifest
//     command name prefixed with a one-byte rule-kind tag — `C` for a
//     Command rule, `N` for a Node (file / virtual node) rule. The reader
//     keeps the tag so callers decide their own matching strategy.
//   - Iteration is the rule's `built_at` iteration counter — a small integer
//     that equals `info.iteration` on the build that computed the row and
//     stays stuck at an older value for rules carried over unchanged. The
//     classifier uses this for the ReasonSkippedUpToDate / ReasonRanThisBuild
//     split.
//   - BuiltAtStart is the `start` REAL column (mach-absolute-time-based
//     seconds since boot, NOT CF absolute time; not comparable to
//     xcactivitylog timestamps). Kept as raw seconds for callers that need
//     per-rule ordering within a single build.
//   - Signature is the rule's llbuild signature, an 8-byte opaque hash. The
//     column is stored as SQLite INTEGER but the underlying bytes are the raw
//     signature; we marshal to big-endian bytes so a hex string in the Task
//     JSON renders consistently.
//   - Value is the opaque llbuild rule-value blob, not interpreted here.
type RuleResult struct {
	Key          string
	Iteration    int64
	BuiltAtStart float64
	Signature    []byte
	Value        []byte
}

// Snapshot is the fully-joined build.db contents. Rules is keyed by raw
// rule-key (Lookup is via the `C` + ManifestKey convention for Command rules,
// with a fallback to the raw Task.Key). Iteration carries `info.iteration` —
// the current build's monotonically-growing counter, used by Classify to split
// ReasonRanThisBuild vs. ReasonSkippedUpToDate on the Xcode 26 schema where
// `rule_results.built_at` turned out to be an iteration counter, not a
// timestamp (see the build.db section of docs/xcode-build-analyzer.md).
//
// Deps is the per-rule upstream adjacency — for each rule key, the rule keys
// whose change makes llbuild rerun it, each once. Xcode 26 does NOT ship a
// separate `rule_dependencies` table despite what llbuild's public docs
// suggest: the edges live inside a BLOB column (`rule_results.dependencies`),
// see resolveDepBlob. Rules with no such edge have no Deps entry.
type Snapshot struct {
	Rules     map[string]RuleResult
	Deps      map[string][]string
	Iteration int64
}

// LocateBuildDB picks the `build.db` that goes with the most recent manifest.
//
// Xcode 26 lays the DB at the XCBuildData directory root — one DB covers every
// `.xcbuilddata` sibling inside it — so we return
// `<derivedData>/Build/Intermediates.noindex/XCBuildData/build.db` directly.
// Empty + nil error signals "no DB to read against" (clean project or wrong
// DerivedData path) so the CLI can fall back to a report without execution reasons.
func LocateBuildDB(derivedData string) (string, error) {
	path := filepath.Join(derivedData, "Build", "Intermediates.noindex", "XCBuildData", "build.db")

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

// ErrBuildDBInFlux means build.db was mid-write around a read, so the read may be torn or a later build's.
var ErrBuildDBInFlux = errors.New("build.db is being written")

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

	iteration, err := readIteration(ctx, tx)
	if err != nil {
		return Snapshot{}, err
	}

	rules, deps, err := readRules(ctx, tx)
	if err != nil {
		return Snapshot{}, err
	}

	return Snapshot{Rules: rules, Deps: deps, Iteration: iteration}, nil
}

// openBuildDB opens path read-only. Without a non-empty `-wal` it is `immutable`: llbuild holds an
// EXCLUSIVE lock for a whole build with a 5 s busy timeout, so a locking reader could fail it.
// whileUnchanged makes up for the missing lock.
func openBuildDB(path string) (*sql.DB, error) {
	query := "mode=ro&immutable=1"
	if info, err := os.Stat(path + "-wal"); err == nil && info.Size() > 0 {
		query = "mode=ro"
	}

	// Escaped, or a `#` / `?` in path cuts off mode=ro and SQLite creates the truncated path.
	dsn := (&url.URL{Scheme: "file", OmitHost: true, Path: path, RawQuery: query}).String()

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}

	return db, nil
}

// buildDBState is what a lock-free read is checked against: llbuild keeps a `-journal` for the
// whole build and changes the main file whenever it writes.
type buildDBState struct {
	modTime time.Time
	size    int64
	writing bool
}

func statBuildDB(path string) (buildDBState, error) {
	info, err := os.Stat(path)
	if err != nil {
		return buildDBState{}, fmt.Errorf("stat %s: %w", path, err)
	}

	journal, err := os.Stat(path + "-journal")

	return buildDBState{modTime: info.ModTime(), size: info.Size(), writing: err == nil && journal.Size() > 0}, nil
}

// whileUnchanged runs read and fails with ErrBuildDBInFlux unless path was idle and unchanged throughout;
// a context error from read is returned as is.
func whileUnchanged[T any](path string, read func() (T, error)) (T, error) {
	var zero T

	before, err := statBuildDB(path)
	if err != nil {
		return zero, err
	}

	if before.writing {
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
	case after.writing || after.size != before.size || !after.modTime.Equal(before.modTime):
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

// readIteration returns the current/latest build iteration counter from the
// `info` row. The classifier compares this against each rule's `built_at` to
// tell ReasonRanThisBuild from ReasonSkippedUpToDate. On the empty-table case
// (no `info` row — not expected but survivable) we fall back to 0; a cold
// snapshot where every rule's built_at < iteration is still correctly classed
// as ReasonSkippedUpToDate downstream.
func readIteration(ctx context.Context, db queryer) (int64, error) {
	row := db.QueryRowContext(ctx, "SELECT iteration FROM info ORDER BY id DESC LIMIT 1")

	var iteration int64
	switch err := row.Scan(&iteration); {
	case errors.Is(err, sql.ErrNoRows):
		return 0, nil
	case err != nil:
		return 0, fmt.Errorf("read info.iteration: %w", err)
	}

	return iteration, nil
}

// readRules returns (rules by key, adjacency by key).
//
// Two-pass: first pass loads every row into a slice keyed by `key_id` so the
// second pass can resolve each `dependencies` BLOB's int64 key_ids back into
// string keys. The BLOB is a packed little-endian int64 array — no header,
// length = len(blob)/8.
//
// If a BLOB references a key_id that wasn't in `key_names` (shouldn't happen
// on a sane Xcode write) that entry is silently dropped: the attribution walk
// deals in Command rules, and a missing node in the adjacency is already how
// "no upstream" reads.
func readRules(ctx context.Context, db queryer) (map[string]RuleResult, map[string][]string, error) {
	const q = `
SELECT r.key_id, k.key, r.built_at, r.start, r.signature, r.value, r.dependencies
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
			keyID     int64
			key       string
			builtAt   int64
			start     sql.NullFloat64
			signature sql.NullInt64
			value     []byte
			depsRaw   []byte
		)

		if err := rows.Scan(&keyID, &key, &builtAt, &start, &signature, &value, &depsRaw); err != nil {
			return nil, nil, fmt.Errorf("scan rule_results row: %w", err)
		}

		rules[key] = RuleResult{
			Key:          key,
			Iteration:    builtAt,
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

// signatureBytes serializes the SQLite INTEGER signature to an 8-byte
// big-endian blob. Big-endian keeps the hex rendering stable across hosts —
// the raw bytes land in the Task JSON as a hex string via encoding/hex.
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
