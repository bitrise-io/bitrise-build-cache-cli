//go:build unit

package builddb

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/builddb/builddbtest"
)

func TestRead_JoinsRuleResultsToKeyNames(t *testing.T) {
	path := builddbtest.TempDB(t, 5, []builddbtest.Row{
		{Key: "CP0:::Compile Foo.swift", BuiltAt: 5, Start: 100.5, Signature: 7750609086073513320},
		{Key: "CP0:::Link Foo", BuiltAt: 4, ComputedAt: 2, Start: 102.0, Signature: 4762648219942629023},
		{Key: "N/tmp/Foo.swift", BuiltAt: 5, Start: 100.1, Signature: 1},
	})

	snap, err := Read(t.Context(), path)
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

func TestRead_SignatureIsTheBigEndianBitPattern(t *testing.T) {
	path := builddbtest.TempDB(t, 1, []builddbtest.Row{
		{Key: "CA", BuiltAt: 1, Signature: 7750609086073513320},
		{Key: "CB", BuiltAt: 1, Signature: -6934726396605634626},
		{Key: "CC", BuiltAt: 1, Signature: 0x0102},
		{Key: "CD", BuiltAt: 1, Signature: 0x0009bf5f920645e2},
	})

	snap, err := Read(t.Context(), path)

	require.NoError(t, err)
	assert.Equal(t, "6b8fb1e63853a568", hex.EncodeToString(snap.Rules["CA"].Signature))
	assert.Equal(t, "9fc2e71583cbe7be", hex.EncodeToString(snap.Rules["CB"].Signature), "two's complement, as llbuild stored it")
	assert.Equal(t, "0000000000000102", hex.EncodeToString(snap.Rules["CC"].Signature))
	assert.Equal(t, "0009bf5f920645e2", hex.EncodeToString(snap.Rules["CD"].Signature), "leading zero bytes kept")
}

func TestRead_RecordsTheClientVersionWithoutCheckingIt(t *testing.T) {
	path := builddbtest.TempDB(t, 1, []builddbtest.Row{{Key: "CA", BuiltAt: 1}})
	builddbtest.Exec(t, path, "UPDATE info SET client_version = 10")

	snap, err := Read(t.Context(), path)

	require.NoError(t, err)
	assert.Equal(t, int64(10), snap.ClientVersion)
	assert.Contains(t, snap.Rules, "CA")
}

func TestRead_RefusesASchemaItDoesNotDecode(t *testing.T) {
	for name, tc := range map[string]struct{ stmt, values string }{
		"barrier slots": {"UPDATE info SET version = 15", "version 15, client_version 9"},
		"no info row":   {"DELETE FROM info", "version 0, client_version 0"},
		"no info table": {"DROP TABLE info", "version 0, client_version 0"},
	} {
		t.Run(name, func(t *testing.T) {
			path := builddbtest.TempDB(t, 1, []builddbtest.Row{{Key: "CA", BuiltAt: 1}})
			builddbtest.Exec(t, path, tc.stmt)

			_, err := Read(t.Context(), path)

			require.ErrorIs(t, err, ErrUnsupportedSchema)
			assert.ErrorContains(t, err, tc.values)
		})
	}
}

func TestRead_RefusesANullInfoColumn(t *testing.T) {
	for _, column := range []string{"version", "client_version", "iteration"} {
		t.Run(column, func(t *testing.T) {
			path := builddbtest.TempDB(t, 1, []builddbtest.Row{{Key: "CA", BuiltAt: 1}})
			builddbtest.Exec(t, path, "UPDATE info SET "+column+" = NULL")

			_, err := Read(t.Context(), path)

			require.ErrorIs(t, err, ErrUnsupportedSchema)
			assert.ErrorContains(t, err, "NULL")
		})
	}
}

func TestRead_KeepsARowWithANullIterationAsZero(t *testing.T) {
	path := builddbtest.TempDB(t, 3, []builddbtest.Row{
		{Key: "CA", BuiltAt: 3, Signature: 1},
		{Key: "CB", BuiltAt: 2, ComputedAt: 1, Signature: 2},
		{Key: "CC", BuiltAt: 3, Signature: 3},
	})
	builddbtest.Exec(t, path,
		"UPDATE rule_results SET built_at = NULL WHERE key_id = 2",
		"UPDATE rule_results SET computed_at = NULL WHERE key_id = 3")

	snap, err := Read(t.Context(), path)

	require.NoError(t, err)
	assert.Equal(t, RuleResult{Key: "CA", Iteration: 3, ComputedAt: 3, Signature: []byte{0, 0, 0, 0, 0, 0, 0, 1}, Value: []byte{10}}, snap.Rules["CA"])
	assert.Equal(t, int64(0), snap.Rules["CB"].Iteration)
	assert.Equal(t, int64(1), snap.Rules["CB"].ComputedAt)
	assert.Equal(t, int64(3), snap.Rules["CC"].Iteration)
	assert.Equal(t, int64(0), snap.Rules["CC"].ComputedAt)
}

func TestRead_SkipsARowWhoseKeyIsNull(t *testing.T) {
	path := builddbtest.TempDB(t, 2, []builddbtest.Row{
		{Key: "CA", BuiltAt: 2, Signature: 1, Deps: []string{"N/c"}},
		{Key: "CB", BuiltAt: 2, Signature: 2},
		{Key: "N/c", BuiltAt: 1, Signature: 3},
	})
	builddbtest.Exec(t, path, "UPDATE key_names SET key = NULL WHERE id = 2")

	snap, err := Read(t.Context(), path)

	require.NoError(t, err)
	assert.Equal(t, map[string]RuleResult{
		"CA":  {Key: "CA", Iteration: 2, ComputedAt: 2, Signature: []byte{0, 0, 0, 0, 0, 0, 0, 1}, Value: []byte{10}},
		"N/c": {Key: "N/c", Iteration: 1, ComputedAt: 1, Signature: []byte{0, 0, 0, 0, 0, 0, 0, 3}, Value: []byte{10}},
	}, snap.Rules)
	assert.Equal(t, map[string][]string{"CA": {"N/c"}}, snap.Deps)
}

func TestRead_RefusesAnEmptyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "build.db")
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	_, err := Read(t.Context(), path)

	require.ErrorIs(t, err, ErrUnsupportedSchema)
}

// TestRead_ReadsTheIDZeroInfoRow: llbuild writes the iteration to the id-0 row only.
func TestRead_ReadsTheIDZeroInfoRow(t *testing.T) {
	path := builddbtest.TempDB(t, 5, []builddbtest.Row{{Key: "CA", BuiltAt: 5}})
	builddbtest.Exec(t, path, "INSERT INTO info(id, version, client_version, iteration) VALUES (1, 16, 8, 99)")

	snap, err := Read(t.Context(), path)

	require.NoError(t, err)
	assert.Equal(t, int64(5), snap.Iteration)
	assert.Equal(t, int64(9), snap.ClientVersion)
}

func TestRead_ParsesDependenciesBLOB(t *testing.T) {
	path := builddbtest.TempDB(t, 5, []builddbtest.Row{
		{Key: "CP0:::CompileFoo", BuiltAt: 5, Start: 1, Signature: 111, Deps: []string{"N/tmp/Bar.o"}},
		{Key: "CP0:::EmitBar", BuiltAt: 5, Start: 1, Signature: 222},
		{Key: "N/tmp/Bar.o", BuiltAt: 5, Start: 1, Signature: 333, Deps: []string{"CP0:::EmitBar"}},
	})

	snap, err := Read(t.Context(), path)
	require.NoError(t, err)
	require.NotNil(t, snap.Deps)

	require.ElementsMatch(t, []string{"N/tmp/Bar.o"}, snap.Deps["CP0:::CompileFoo"])
	require.ElementsMatch(t, []string{"CP0:::EmitBar"}, snap.Deps["N/tmp/Bar.o"])
	require.NotContains(t, snap.Deps, "CP0:::EmitBar", "rules with no deps BLOB are absent from the adjacency")
}

// TestRead_DropsUnknownDepIDs: a dep whose key_id has no rule_results
// row is dropped, even when key_names holds its key.
func TestRead_DropsUnknownDepIDs(t *testing.T) {
	path := builddbtest.TempDB(t, 1, []builddbtest.Row{
		{Key: "CA", BuiltAt: 1, Start: 1, Signature: 1, Slots: []uint64{2 << 2, 999 << 2}},
	})
	builddbtest.Exec(t, path, "INSERT INTO key_names(id, key) VALUES (2, 'N/never-built')")

	snap, err := Read(t.Context(), path)
	require.NoError(t, err)
	require.NotContains(t, snap.Deps, "CA", "a rule left with no deps has no entry")
}

func TestRead_DropsDepsThatCannotTriggerARerun(t *testing.T) {
	const orderOnly, singleUse = 1, 2
	path := builddbtest.TempDB(t, 1, []builddbtest.Row{
		{Key: "CP0:::Ld", BuiltAt: 1, Slots: []uint64{2 << 2, 3<<2 | orderOnly, 4<<2 | singleUse}},
		{Key: "N/a.o", BuiltAt: 1},
		{Key: "N<gate>", BuiltAt: 1},
		{Key: "Xjob", BuiltAt: 1, Slots: []uint64{2<<2 | singleUse}},
	})

	snap, err := Read(t.Context(), path)

	require.NoError(t, err)
	assert.Equal(t, map[string][]string{"CP0:::Ld": {"N/a.o"}}, snap.Deps)
}

func TestRead_ListsEachDepOnce(t *testing.T) {
	const orderOnly = 1
	path := builddbtest.TempDB(t, 1, []builddbtest.Row{
		{Key: "CP0:::Ld", BuiltAt: 1, Slots: []uint64{3<<2 | orderOnly, 2 << 2, 4 << 2, 2 << 2, 3 << 2, 4 << 2}},
		{Key: "N/a.o", BuiltAt: 1},
		{Key: "N/b.o", BuiltAt: 1},
		{Key: "N/c.o", BuiltAt: 1},
	})

	snap, err := Read(t.Context(), path)

	require.NoError(t, err)
	assert.Equal(t, []string{"N/a.o", "N/c.o", "N/b.o"}, snap.Deps["CP0:::Ld"], "first plain slot wins the order")
}

func TestCommandKey_RoundTripsAManifestKey(t *testing.T) {
	const manifestKey = "P0:target-App-SDKROOT:macosx:Debug:Ld /dd/App normal"

	key := CommandKey(manifestKey)

	assert.Equal(t, "C"+manifestKey, key)
	assert.True(t, IsCommandKey(key))
	assert.Equal(t, manifestKey, ManifestKey(key))
	for _, other := range []string{"N/obj/a.o", "D/obj/", "S\x00/obj/x", "N<gate>", ""} {
		assert.False(t, IsCommandKey(other), "%q", other)
	}
}

func TestNodeKeys_TellFilesTreesAndDirectoriesApart(t *testing.T) {
	for key, want := range map[string][3]bool{
		"N/src/a.swift":     {true, false, false},
		"N/src/Assets/":     {true, true, false},
		"N<target-A-begin>": {false, false, false},
		"S\x00/src/Assets":  {false, false, true},
		"D/src/Assets":      {false, false, true},
		"CP0:::Ld /dd/App":  {false, false, false},
		"N":                 {false, false, false},
		"":                  {false, false, false},
	} {
		assert.Equal(t, want, [3]bool{IsFileNodeKey(key), IsTreeNodeKey(key), IsDirectoryKey(key)}, "%q", key)
	}
	assert.Equal(t, "/src/a.swift", NodePath("N/src/a.swift"))
}

func TestValueKinds_ReadTheFirstByte(t *testing.T) {
	assert.True(t, IsPropagatedFailure([]byte{12}))
	assert.True(t, IsSkippedCommand([]byte{14, 0}))
	for _, value := range [][]byte{nil, {}, {10, 12, 14}, {13}} {
		assert.False(t, IsPropagatedFailure(value), "%x", value)
		assert.False(t, IsSkippedCommand(value), "%x", value)
	}
	assert.False(t, IsPropagatedFailure([]byte{14}))
	assert.False(t, IsSkippedCommand([]byte{12}))
}

// LinkedList.swift's ExistingInput value in Nuke's build.db after a `touch`.
const linkedListAfterHex = "020100000000000000000000000000000000000000a481000000000000220d0000000000002195126b0000000038281d0a000000000000000000000000000000000000000000000000000000000000000000000000"

func mustHex(t *testing.T, s string) []byte {
	t.Helper()

	b, err := hex.DecodeString(s)
	require.NoError(t, err)

	return b
}

func TestDecodeFileInfo_ReadsLlbuildsLayout(t *testing.T) {
	info := DecodeFileInfo(mustHex(t, linkedListAfterHex))

	require.NotNil(t, info)
	assert.Equal(t, uint64(0o100644), info.Mode)
	assert.Equal(t, uint64(3362), info.Size)
	assert.Equal(t, time.Unix(1796379937, 169683000).UTC(), info.ModTime)
}

func TestDecodeFileInfo_IsNilForAnyOtherValue(t *testing.T) {
	file := mustHex(t, linkedListAfterHex)
	command := append([]byte{}, file...)
	command[0] = 10 // SuccessfulCommand, one output
	twoOutputs := append(append([]byte{}, file...), file[5:]...)
	twoOutputs[1] = 2

	for name, value := range map[string][]byte{
		"a command's":       command,
		"two files":         twoOutputs,
		"a count that lies": append([]byte{2, 2, 0, 0, 0}, file[5:]...),
		"cut short":         file[:84],
		"a trailing byte":   append(append([]byte{}, file...), 0),
		"a missing file":    {3},
		"a directory's":     {5, 1, 2, 3, 4, 5, 6, 7, 8},
		"none":              nil,
	} {
		assert.Nil(t, DecodeFileInfo(value), name)
	}
}

func TestIsMissingInput_OnlyTheBareKindByte(t *testing.T) {
	assert.True(t, IsMissingInput([]byte{3}))

	for name, value := range map[string][]byte{
		"an existing file": mustHex(t, linkedListAfterHex),
		"a missing output": {8},
		"a trailing byte":  {3, 0},
		"none":             nil,
	} {
		assert.False(t, IsMissingInput(value), name)
	}
}

// rules gives each key a row built at builtAt whose value last changed at computedAt.
func rules(builtAt, computedAt int64, keys ...string) map[string]RuleResult {
	out := make(map[string]RuleResult, len(keys))
	for _, key := range keys {
		out[key] = RuleResult{Key: key, Iteration: builtAt, ComputedAt: computedAt}
	}

	return out
}

func TestWithPrior_TakesOnlyTheBuildDBTheBuildStartedFrom(t *testing.T) {
	current := Snapshot{
		Iteration: 10,
		Rules: map[string]RuleResult{
			"CA": {Key: "CA", Iteration: 10, ComputedAt: 10, Value: []byte{2}},
			"CB": {Key: "CB", Iteration: 7, ComputedAt: 5, Signature: []byte{1}, Value: []byte{1}},
		},
	}
	previous := map[string]RuleResult{
		"CA": {Key: "CA", Iteration: 9, ComputedAt: 9, Value: []byte{1}},
		"CB": {Key: "CB", Iteration: 7, ComputedAt: 5, Signature: []byte{1}, Value: []byte{1}},
	}
	with := func(key string, rule RuleResult) map[string]RuleResult {
		rules := maps.Clone(previous)
		rules[key] = rule

		return rules
	}

	const iterationGap, rowsDiffer = "prior iteration %d is not the one before build iteration 10", "1 kept row differs"
	tests := []struct {
		name    string
		prior   Snapshot
		wantErr string
	}{
		{name: "the previous build's", prior: Snapshot{Iteration: 9, Rules: previous}},
		{name: "with a rule the build no longer has", prior: Snapshot{Iteration: 9, Rules: with("CGone", RuleResult{Iteration: 3, ComputedAt: 3})}},
		{name: "a build ran in between", prior: Snapshot{Iteration: 8, Rules: previous}, wantErr: fmt.Sprintf(iterationGap, 8)},
		{name: "the build's own", prior: Snapshot{Iteration: 10, Rules: current.Rules}, wantErr: fmt.Sprintf(iterationGap, 10)},
		{name: "from before Clean Build Folder", prior: Snapshot{Iteration: 50, Rules: previous}, wantErr: fmt.Sprintf(iterationGap, 50)},
		{name: "a kept row's value differs", prior: Snapshot{Iteration: 9, Rules: with("CB", RuleResult{Iteration: 7, ComputedAt: 5, Signature: []byte{1}, Value: []byte{9}})}, wantErr: rowsDiffer},
		{name: "a kept row's signature differs", prior: Snapshot{Iteration: 9, Rules: with("CB", RuleResult{Iteration: 7, ComputedAt: 5, Signature: []byte{9}, Value: []byte{1}})}, wantErr: rowsDiffer},
		{name: "a kept row was built at another iteration", prior: Snapshot{Iteration: 9, Rules: with("CB", RuleResult{Iteration: 6, ComputedAt: 5, Signature: []byte{1}, Value: []byte{1}})}, wantErr: rowsDiffer},
		{name: "a kept row changed at another iteration", prior: Snapshot{Iteration: 9, Rules: with("CB", RuleResult{Iteration: 7, ComputedAt: 4, Signature: []byte{1}, Value: []byte{1}})}, wantErr: rowsDiffer},
		{name: "a kept row is missing", prior: Snapshot{Iteration: 9, Rules: map[string]RuleResult{"CA": previous["CA"]}}, wantErr: rowsDiffer},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			snap, err := current.WithPrior(tc.prior)

			if tc.wantErr != "" {
				require.ErrorIs(t, err, ErrNotPreceding)
				require.ErrorContains(t, err, tc.wantErr)
				assert.Nil(t, snap.Prior())

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.prior.Rules, snap.Prior())
		})
	}

	_, err := Snapshot{Iteration: 2, Rules: rules(1, 1, "CA", "CB")}.WithPrior(Snapshot{Iteration: 1})
	require.ErrorContains(t, err, "2 kept rows differ")
}

func TestWithPrior_DropsAnEarlierPriorItRejects(t *testing.T) {
	current := Snapshot{Iteration: 2, Rules: rules(2, 2, "CA")}
	current.Rules["CKept"] = RuleResult{Key: "CKept", Iteration: 1, ComputedAt: 1}
	snap, err := current.WithPrior(Snapshot{Iteration: 1, Rules: rules(1, 1, "CKept")})
	require.NoError(t, err)
	require.NotNil(t, snap.Prior(), "the first prior is attached")

	snap, err = snap.WithPrior(Snapshot{Iteration: 5})

	require.ErrorIs(t, err, ErrNotPreceding)
	assert.Nil(t, snap.Prior())
}

func TestWithPrior_NeedsARowTheBuildKept(t *testing.T) {
	current := Snapshot{Iteration: 2, Rules: rules(2, 2, "CA", "CB")}

	snap, err := current.WithPrior(Snapshot{Iteration: 1, Rules: rules(1, 1, "CUnrelated")})

	require.ErrorIs(t, err, ErrNotPreceding)
	require.ErrorContains(t, err, "no kept rows to compare")
	assert.Nil(t, snap.Prior())
}

func TestUnchanged_OnlyTheSameRowsAtTheSameIteration(t *testing.T) {
	rulesWith := func(value byte) map[string]RuleResult {
		return map[string]RuleResult{
			"CA": {Key: "CA", Iteration: 1, ComputedAt: 1, Signature: []byte{1}, Value: []byte{value}},
			"CB": {Key: "CB", Iteration: 1, ComputedAt: 1, Signature: []byte{2}, Value: []byte{10}},
		}
	}
	current := Snapshot{Iteration: 2, Rules: rulesWith(10)}

	assert.True(t, Unchanged(Snapshot{Iteration: 2, Rules: rulesWith(10)}, current))
	assert.False(t, Unchanged(Snapshot{Iteration: 1, Rules: rulesWith(10)}, current), "a build that reran nothing")
	assert.False(t, Unchanged(Snapshot{Iteration: 2, Rules: rulesWith(11)}, current), "a sibling at the same iteration")

	fewer := rulesWith(10)
	delete(fewer, "CB")
	assert.False(t, Unchanged(Snapshot{Iteration: 2, Rules: fewer}, current))
}

func TestWrittenAt_DatesANonEmptyWALApart(t *testing.T) {
	db := filepath.Join(t.TempDir(), "build.db")
	at := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	require.NoError(t, os.WriteFile(db, []byte("db"), 0o600))
	require.NoError(t, os.Chtimes(db, at, at))

	written, wal, err := WrittenAt(db)
	require.NoError(t, err)
	assert.Equal(t, at, written.UTC())
	assert.True(t, wal.IsZero(), "no -wal")

	require.NoError(t, os.WriteFile(db+"-wal", nil, 0o600))
	require.NoError(t, os.Chtimes(db+"-wal", at.Add(time.Hour), at.Add(time.Hour)))
	written, wal, err = WrittenAt(db)
	require.NoError(t, err)
	assert.Equal(t, at, written.UTC())
	assert.True(t, wal.IsZero(), "an empty -wal holds no write")

	require.NoError(t, os.WriteFile(db+"-wal", []byte("frames"), 0o600))
	require.NoError(t, os.Chtimes(db+"-wal", at.Add(time.Hour), at.Add(time.Hour)))
	written, wal, err = WrittenAt(db)
	require.NoError(t, err)
	assert.Equal(t, at, written.UTC(), "the -wal does not date build.db itself")
	assert.Equal(t, at.Add(time.Hour), wal.UTC())
}

func TestLocate_PresentAndAbsent(t *testing.T) {
	dir := t.TempDir()
	path, err := Locate(dir)
	require.NoError(t, err)
	require.Empty(t, path)

	target := filepath.Join(dir, "Build", "Intermediates.noindex", "XCBuildData", "build.db")
	require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
	require.NoError(t, os.WriteFile(target, nil, 0o600))

	path, err = Locate(dir)
	require.NoError(t, err)
	require.Equal(t, target, path)
}

func TestRead_PathsThatAreNotURISafe(t *testing.T) {
	src := builddbtest.TempDB(t, 1, []builddbtest.Row{{Key: "CA", BuiltAt: 1}})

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

				snap, err := Read(t.Context(), path)

				assert.Equal(t, before, listTree(t, root), "the read creates no file")
				require.NoError(t, err)
				assert.Contains(t, snap.Rules, "CA")
			})
		}
	}
}

// TestRead_ReadsUncheckpointedWAL: a writer still holding the DB keeps
// its commits in build.db-wal, which an immutable open would not see.
func TestRead_ReadsUncheckpointedWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "build.db")
	builddbtest.Write(t, path, 3, []builddbtest.Row{{Key: "CA", BuiltAt: 3, Signature: 42}})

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

	snap, err := Read(t.Context(), path)

	require.NoError(t, err)
	assert.Equal(t, int64(4), snap.Iteration)
	assert.Contains(t, snap.Rules, "CB")
}

// TestRead_RefusesABuildInProgress: llbuild runs a whole build in one
// BEGIN EXCLUSIVE transaction of a rollback-journal DB.
func TestRead_RefusesABuildInProgress(t *testing.T) {
	path := builddbtest.TempDB(t, 1, []builddbtest.Row{{Key: "CA", BuiltAt: 1}})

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
	require.FileExists(t, path+paths.XcodeBuildDBJournalSuffix)

	_, err = Read(t.Context(), path)

	require.ErrorIs(t, err, ErrInFlux)
}

func TestWhileUnchanged_RejectsAWriteDuringTheRead(t *testing.T) {
	for name, readErr := range map[string]error{"read ok": nil, "torn read": assert.AnError} {
		t.Run(name, func(t *testing.T) {
			path := builddbtest.TempDB(t, 1, []builddbtest.Row{{Key: "CA", BuiltAt: 1}})

			_, err := whileUnchanged(path, func() (int, error) {
				later := time.Now().Add(time.Hour)

				return 0, errors.Join(readErr, os.Chtimes(path, later, later))
			})

			require.ErrorIs(t, err, ErrInFlux)
		})
	}
}

func TestWhileUnchanged_ReportsAStoppedReadAsStopped(t *testing.T) {
	path := builddbtest.TempDB(t, 1, []builddbtest.Row{{Key: "CA", BuiltAt: 1}})

	for _, ctxErr := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(ctxErr.Error(), func(t *testing.T) {
			_, err := whileUnchanged(path, func() (int, error) {
				later := time.Now().Add(time.Hour)

				return 0, errors.Join(fmt.Errorf("scan: %w", ctxErr), os.Chtimes(path, later, later))
			})

			require.ErrorIs(t, err, ctxErr)
			assert.NotErrorIs(t, err, ErrInFlux)
		})
	}
}

// Private — test helpers.

func copyFile(t *testing.T, src, dst string) {
	t.Helper()

	data, err := os.ReadFile(src)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(dst, data, 0o600))
}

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
