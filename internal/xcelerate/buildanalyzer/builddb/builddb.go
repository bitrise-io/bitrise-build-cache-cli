// Package builddb reads llbuild's build.db, the rule state Xcode keeps under XCBuildData.
package builddb

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure-Go sqlite driver registration

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
)

// RuleResult is one joined row from `key_names` × `rule_results`.
//
//   - Key is the raw llbuild rule-key, its one-byte rule-kind tag kept:
//     `C` + the manifest command name for a Command rule, `N` for a Node
//     (file / virtual node) rule.
//   - Iteration is the rule's `built_at`, the iteration the rule last ran:
//     llbuild writes a row only when it runs the task.
//   - ComputedAt is the rule's `computed_at`, the iteration its value last
//     changed; a run that reproduces the same value leaves it behind.
//   - BuiltAtStart is the `start` column: mach-absolute-time-based seconds
//     since boot, NOT CF absolute time; not comparable to xcactivitylog
//     timestamps.
//   - Signature is the rule's opaque llbuild signature: the INTEGER column's
//     8 big-endian bytes.
//   - Value is the opaque llbuild rule-value blob.
type RuleResult struct {
	Key          string
	Iteration    int64
	ComputedAt   int64
	BuiltAtStart float64
	Signature    []byte
	Value        []byte
}

// Snapshot is the joined build.db contents, Rules keyed by raw rule-key. Iteration is
// `info.iteration`, the current build's monotonically-growing counter.
//
// Deps maps each rule key to the inputs, each once, whose value change (an input's computed_at
// past the rule's built_at) makes llbuild rerun it, decoded from `rule_results.dependencies` by
// resolveDepBlob. Rules with no such edge have no Deps entry.
type Snapshot struct {
	Rules     map[string]RuleResult
	Deps      map[string][]string
	Iteration int64
	// ClientVersion is llbuild's key and value encoding version; unchecked, as no bump re-encoded `C` command keys.
	ClientVersion int64

	// prior is the rules of the build.db the build started from.
	prior map[string]RuleResult
}

// ErrNotPreceding is wrapped, with the precedes() check the prior failed, by WithPrior's error.
var ErrNotPreceding = errors.New("prior build.db is not the state the build started from")

// WithPrior returns s with prior attached, for Classify to diff against. When prior is not the
// build.db s's build started from, it returns s without a prior and ErrNotPreceding.
func (s Snapshot) WithPrior(prior Snapshot) (Snapshot, error) {
	s.prior = nil
	if err := precedes(prior, s); err != nil {
		return s, fmt.Errorf("%w: %w", ErrNotPreceding, err)
	}

	s.prior = prior.Rules

	return s, nil
}

// Prior is the rules of the prior WithPrior attached, nil when none is.
func (s Snapshot) Prior() map[string]RuleResult {
	return s.prior
}

// precedes returns the check prior fails, if any; the row check catches a sibling build.db only through rows this build kept, so it needs one.
func precedes(prior, current Snapshot) error {
	if prior.Iteration != current.Iteration-1 {
		return fmt.Errorf("prior iteration %d is not the one before build iteration %d", prior.Iteration, current.Iteration)
	}

	kept, differ := 0, 0
	for key, rule := range current.Rules {
		if rule.Iteration == current.Iteration {
			continue
		}

		kept++
		if before, ok := prior.Rules[key]; !ok || !sameRow(before, rule) {
			differ++
		}
	}

	switch {
	case kept == 0:
		return errors.New("no kept rows to compare")
	case differ == 0:
		return nil
	case differ == 1:
		return errors.New("1 kept row differs from the prior's")
	default:
		return fmt.Errorf("%d kept rows differ from the prior's", differ)
	}
}

func sameRow(a, b RuleResult) bool {
	return a.Iteration == b.Iteration && a.ComputedAt == b.ComputedAt &&
		bytes.Equal(a.Signature, b.Signature) && bytes.Equal(a.Value, b.Value)
}

// commandKind is the one-byte tag a Command rule's key starts with.
const commandKind = "C"

// CommandKey is the rule key build.db gives the manifest command keyed manifestKey.
func CommandKey(manifestKey string) string {
	return commandKind + manifestKey
}

// IsCommandKey reports whether key is a Command rule's, not a node's or another kind's.
func IsCommandKey(key string) bool {
	return strings.HasPrefix(key, commandKind)
}

// ManifestKey is the manifest command key of the Command rule key ruleKey, CommandKey's inverse.
func ManifestKey(ruleKey string) string {
	return strings.TrimPrefix(ruleKey, commandKind)
}

// The one-byte tags of a Node rule's key and of a directory's listing and tree signature rules.
const (
	nodeKind              = "N"
	directoryContentsKind = "D"
	directoryTreeKind     = "S"
)

// IsFileNodeKey reports whether key is a file Node rule's, not a virtual `<…>` node's.
func IsFileNodeKey(key string) bool {
	return len(key) > 1 && strings.HasPrefix(key, nodeKind) && key[1] != '<'
}

// IsTreeNodeKey reports whether key is a `<path>/` file node, which stands for a directory tree.
func IsTreeNodeKey(key string) bool {
	return IsFileNodeKey(key) && strings.HasSuffix(key, "/")
}

// IsDirectoryKey reports whether key is a directory's tree signature (S) or listing (D) rule's.
func IsDirectoryKey(key string) bool {
	return strings.HasPrefix(key, directoryTreeKind) || strings.HasPrefix(key, directoryContentsKind)
}

// NodePath is the path of the file Node rule key ruleKey.
func NodePath(ruleKey string) string {
	return strings.TrimPrefix(ruleKey, nodeKind)
}

// llbuild's BuildValue kinds, a value's first byte, of a command it did not run.
const (
	valueKindPropagatedFailure = 12
	valueKindSkippedCommand    = 14
)

// IsPropagatedFailure reports whether value is a PropagatedFailureCommand: llbuild skipped the command for a failed or missing input.
func IsPropagatedFailure(value []byte) bool {
	return len(value) > 0 && value[0] == valueKindPropagatedFailure
}

// IsSkippedCommand reports whether value is a SkippedCommand: swift-build declined to start the command.
func IsSkippedCommand(value []byte) bool {
	return len(value) > 0 && value[0] == valueKindSkippedCommand
}

// FileInfo is llbuild's stat of an input file; Xcode leaves its device, inode and checksum zero.
type FileInfo struct {
	Mode    uint64
	Size    uint64
	ModTime time.Time
}

// An ExistingInput value is llbuild's BuildValue kind byte, a uint32 count of FileInfos (one), and
// the FileInfo: device, inode, mode, size, mtime seconds and nanoseconds as uint64s, then a 32-byte
// checksum; little-endian (BuildValue.h, FileInfo.h). A MissingInput value is its kind byte alone.
const (
	valueKindExistingInput = 2
	valueKindMissingInput  = 3
	existingInputValueLen  = 1 + 4 + 6*8 + 32
)

// DecodeFileInfo returns the stat an ExistingInput value holds, nil for any other value.
func DecodeFileInfo(value []byte) *FileInfo {
	if len(value) != existingInputValueLen || value[0] != valueKindExistingInput || binary.LittleEndian.Uint32(value[1:5]) != 1 {
		return nil
	}

	field := func(i int) uint64 { return binary.LittleEndian.Uint64(value[5+8*i:]) }

	return &FileInfo{
		Mode:    field(2),
		Size:    field(3),
		ModTime: time.Unix(int64(field(4)), int64(field(5))).UTC(), //nolint:gosec // a Unix time and its nanoseconds
	}
}

// IsMissingInput reports whether value is a MissingInput: the build looked for the file and did not find it.
func IsMissingInput(value []byte) bool {
	return len(value) == 1 && value[0] == valueKindMissingInput
}

// Locate returns `<derivedData>/Build/Intermediates.noindex/XCBuildData/build.db`:
// Xcode 26 keeps one DB there for every `.xcbuilddata` sibling; "" when there is none.
func Locate(derivedData string) (string, error) {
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

// ErrUnsupportedSchema means build.db's schema version is not one the reader decodes.
var ErrUnsupportedSchema = errors.New("unsupported build.db schema")

// ErrInFlux means build.db changed during a read or holds a non-empty journal, so the read may be torn or a later build's.
var ErrInFlux = errors.New("build.db is being written, or left mid-write by a build that did not finish")

// Read opens path read-only and returns a Snapshot joining every
// `rule_results` row to its `key_names.key`. We hold no handles after return.
func Read(ctx context.Context, path string) (Snapshot, error) {
	// Cleaned once, so the stats and the URI name the same file: a URI reads a leading `//` as an authority.
	path = filepath.Clean(path)

	return whileUnchanged(path, func() (Snapshot, error) { return readBuildDB(ctx, path) })
}

// WrittenAt returns when the build.db at path and its non-empty -wal were last written; wal is zero without one.
func WrittenAt(path string) (time.Time, time.Time, error) {
	info, err := os.Stat(path)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("stat %s: %w", path, err)
	}

	var wal time.Time
	if w, err := os.Stat(path + paths.XcodeBuildDBWALSuffix); err == nil && w.Size() > 0 {
		wal = w.ModTime()
	}

	return info.ModTime(), wal, nil
}

// Unchanged reports whether current holds exactly prior's rows: no build wrote it in between.
func Unchanged(prior, current Snapshot) bool {
	if prior.Iteration != current.Iteration || len(prior.Rules) != len(current.Rules) {
		return false
	}

	for key, rule := range current.Rules {
		if before, ok := prior.Rules[key]; !ok || !sameRow(before, rule) {
			return false
		}
	}

	return true
}

func readBuildDB(ctx context.Context, path string) (Snapshot, error) {
	db, err := openBuildDB(path)
	if err != nil {
		return Snapshot{}, err
	}
	defer db.Close()

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// One transaction, so all reads see the same commit of a WAL-mode DB.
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
	if info, err := os.Stat(path + paths.XcodeBuildDBWALSuffix); err == nil && info.Size() > 0 {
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

	journal, err := os.Stat(path + paths.XcodeBuildDBJournalSuffix)

	return buildDBState{modTime: info.ModTime(), size: info.Size(), midWrite: err == nil && journal.Size() > 0}, nil
}

// whileUnchanged runs read and fails with ErrInFlux unless path was idle and unchanged throughout;
// a context error from read is returned as is.
func whileUnchanged[T any](path string, read func() (T, error)) (T, error) {
	var zero T

	before, err := statBuildDB(path)
	if err != nil {
		return zero, err
	}

	if before.midWrite {
		return zero, ErrInFlux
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
		return zero, ErrInFlux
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

	var version, clientVersion, iteration sql.NullInt64
	// No info table or row is version 0: llbuild itself recreates such a DB.
	if hasInfo {
		row := db.QueryRowContext(ctx, "SELECT version, client_version, iteration FROM info WHERE id = 0")
		err := row.Scan(&version, &clientVersion, &iteration)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return Snapshot{}, fmt.Errorf("read info: %w", err)
		case !version.Valid || !clientVersion.Valid || !iteration.Valid:
			return Snapshot{}, fmt.Errorf("%w: info has a NULL version, client_version or iteration", ErrUnsupportedSchema)
		}
	}

	if version.Int64 != buildDBSchemaVersion {
		return Snapshot{}, fmt.Errorf("%w: version %d, client_version %d", ErrUnsupportedSchema, version.Int64, clientVersion.Int64)
	}

	return Snapshot{Iteration: iteration.Int64, ClientVersion: clientVersion.Int64}, nil
}

// buildDBSchemaVersion is the llbuild schema whose dependency slots resolveDepBlob decodes; v15/16 carry barriers.
const buildDBSchemaVersion = 17

// readRules loads every row before resolving the `dependencies` BLOBs' key_ids to keys; a
// dependency whose key has no `rule_results` row is dropped.
func readRules(ctx context.Context, db queryer) (map[string]RuleResult, map[string][]string, error) {
	const q = `
SELECT r.key_id, k.key, r.built_at, r.computed_at, r.start, r.signature, r.value, r.dependencies
FROM rule_results r
JOIN key_names k ON k.id = r.key_id AND k.key IS NOT NULL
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
			keyID int64
			key   string
			// NULL reads as 0 and the JOIN skips a NULL key: a NULL built_at, computed_at or key can't fail the snapshot.
			builtAt    sql.NullInt64
			computedAt sql.NullInt64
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
			Iteration:    builtAt.Int64,
			ComputedAt:   computedAt.Int64,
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

// signatureBytes keeps all 8 big-endian bytes, so the Task JSON's hex is always 16 chars.
func signatureBytes(signature sql.NullInt64) []byte {
	if !signature.Valid {
		return nil
	}

	return binary.BigEndian.AppendUint64(nil, uint64(signature.Int64)) //nolint:gosec // raw bit pattern, no overflow risk
}
