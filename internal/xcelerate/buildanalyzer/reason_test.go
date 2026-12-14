//go:build unit

package buildanalyzer

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/builddb"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/builddb/builddbtest"
)

func TestClassify_FourBuckets(t *testing.T) {
	snap := builddb.Snapshot{
		Iteration: 10,
		Rules: map[string]builddb.RuleResult{
			"CP0:::ran-this-build-rule": {
				Key:       "CP0:::ran-this-build-rule",
				Iteration: 10,
				Signature: []byte{0xDE, 0xAD, 0xBE, 0xEF},
			},
			"CP0:::skipped-rule": {
				Key:       "CP0:::skipped-rule",
				Iteration: 3,
				Signature: []byte{0x01, 0x02},
			},
			"CP0:::future-rule": {
				Key:       "CP0:::future-rule",
				Iteration: 42,
				Signature: []byte{0xAA},
			},
			"CP0:::stale-rule": {
				Key:       "CP0:::stale-rule",
				Iteration: 3,
			},
			"CP0:::no-iteration-rule": {
				Key: "CP0:::no-iteration-rule",
			},
		},
	}

	report := &Report{
		Tasks: []Task{
			{Key: "ran-this-build-rule", ManifestKey: "P0:::ran-this-build-rule", Ran: true},
			{Key: "skipped-rule", ManifestKey: "P0:::skipped-rule", Ran: false},
			{Key: "future-rule", ManifestKey: "P0:::future-rule", Ran: true},
			{Key: "no-such-rule", ManifestKey: "P0:::no-such-rule", Ran: true},
			{Key: "stale-rule", ManifestKey: "P0:::stale-rule", Ran: true},
			{Key: "no-iteration-rule", ManifestKey: "P0:::no-iteration-rule", Ran: false},
		},
	}

	require.NoError(t, Classify(t.Context(), report, snap))

	require.Equal(t, ReasonRanThisBuild, report.Tasks[0].ExecutionReason)
	require.Equal(t, int64(10), report.Tasks[0].Iteration)
	require.Equal(t, "deadbeef", report.Tasks[0].Signature)

	require.Equal(t, ReasonSkippedUpToDate, report.Tasks[1].ExecutionReason)
	require.Equal(t, int64(3), report.Tasks[1].Iteration)
	require.Equal(t, "0102", report.Tasks[1].Signature)

	require.Equal(t, ReasonUnclassified, report.Tasks[2].ExecutionReason)

	require.Equal(t, ReasonNeverBuilt, report.Tasks[3].ExecutionReason)
	require.Equal(t, int64(0), report.Tasks[3].Iteration)
	require.Empty(t, report.Tasks[3].Signature)

	require.Equal(t, ReasonUnclassified, report.Tasks[4].ExecutionReason, "the log says it ran, the row says llbuild did not rerun it")
	require.Equal(t, ReasonUnclassified, report.Tasks[5].ExecutionReason, "a row with no iteration is not a reused one")
}

// TestClassify_RowsUnderIterationZeroAreUnclassified: llbuild writes no rows
// before a build commits iteration 1, so rows under 0 contradict the DB.
func TestClassify_RowsUnderIterationZeroAreUnclassified(t *testing.T) {
	snap := builddb.Snapshot{
		Iteration: 0,
		Rules: map[string]builddb.RuleResult{
			"CA": {Key: "CA", Signature: []byte{0x01}},
			"CB": {Key: "CB", Signature: []byte{0x02}},
		},
	}

	report := &Report{
		Tasks: []Task{
			{Key: "A", ManifestKey: "A", Ran: true},
			{Key: "B", ManifestKey: "B", Ran: false},
			{Key: "C", ManifestKey: "C", Ran: true},
		},
	}

	require.NoError(t, Classify(t.Context(), report, snap))

	assert.Equal(t, ReasonUnclassified, report.Tasks[0].ExecutionReason)
	assert.Equal(t, ReasonUnclassified, report.Tasks[1].ExecutionReason)
	assert.Equal(t, ReasonNeverBuilt, report.Tasks[2].ExecutionReason)
}

func TestClassify_ARowWithANullIterationIsUnclassified(t *testing.T) {
	path := builddbtest.TempDB(t, 4, []builddbtest.Row{
		{Key: "CP0:::Ld X", BuiltAt: 4},
		{Key: "CP0:::Compile Y", BuiltAt: 2},
		{Key: "CP0:::Copy Z", BuiltAt: 4},
		{Key: "CP0:::Touch W", BuiltAt: 2},
	})
	builddbtest.Exec(t, path, "UPDATE rule_results SET built_at = NULL WHERE key_id IN (3, 4)")
	snap, err := builddb.Read(t.Context(), path)
	require.NoError(t, err)

	report := &Report{
		Tasks: []Task{
			{Key: "Ld X", ManifestKey: "P0:::Ld X", Ran: true},
			{Key: "Compile Y", ManifestKey: "P0:::Compile Y"},
			{Key: "Copy Z", ManifestKey: "P0:::Copy Z", Ran: true},
			{Key: "Touch W", ManifestKey: "P0:::Touch W"},
		},
	}

	require.NoError(t, Classify(t.Context(), report, snap))

	assert.Equal(t, ReasonRanThisBuild, report.Tasks[0].ExecutionReason)
	assert.Equal(t, ReasonSkippedUpToDate, report.Tasks[1].ExecutionReason)
	assert.Equal(t, ReasonUnclassified, report.Tasks[2].ExecutionReason)
	assert.Equal(t, ReasonUnclassified, report.Tasks[3].ExecutionReason, "a NULL built_at is no older build")
}

func TestClassify_OnlyTheCommandRuleMatches(t *testing.T) {
	snap := builddb.Snapshot{
		Iteration: 5,
		Rules: map[string]builddb.RuleResult{
			"CP0:::Ld X":  {Key: "CP0:::Ld X", Iteration: 5, Signature: []byte{0xFF}},
			"P0:::Ld Y":   {Key: "P0:::Ld Y", Iteration: 5},
			"CSetupCache": {Key: "CSetupCache", Iteration: 5},
			"SetupCache":  {Key: "SetupCache", Iteration: 5},
		},
	}

	report := &Report{
		Tasks: []Task{
			{Key: "Ld X", ManifestKey: "P0:::Ld X", Ran: true},
			{Key: "Ld Y", ManifestKey: "P0:::Ld Y", Ran: true},
			{Key: "SetupCache", Ran: true},
		},
	}

	require.NoError(t, Classify(t.Context(), report, snap))

	assert.Equal(t, ReasonRanThisBuild, report.Tasks[0].ExecutionReason)
	assert.Equal(t, "ff", report.Tasks[0].Signature)
	assert.Equal(t, ReasonNeverBuilt, report.Tasks[1].ExecutionReason, "an unprefixed key is not a command rule")
	assert.Empty(t, report.Tasks[2].ExecutionReason, "no ManifestKey, no llbuild command to classify")
	assert.Zero(t, report.Tasks[2].Iteration)
	assert.Empty(t, report.Tasks[2].Signature)
}

func TestClassify_RanUnlogged_WhenRanIsFalse(t *testing.T) {
	snap := builddb.Snapshot{
		Iteration: 7,
		Rules: map[string]builddb.RuleResult{
			"CP0:::Touched": {Key: "CP0:::Touched", Iteration: 7, Signature: []byte{0x11}},
		},
	}

	report := &Report{
		Tasks: []Task{
			{Key: "Touched", ManifestKey: "P0:::Touched", Ran: false},
		},
	}

	require.NoError(t, Classify(t.Context(), report, snap))

	assert.Equal(t, ReasonRanUnlogged, report.Tasks[0].ExecutionReason)
	assert.True(t, report.Tasks[0].RootCause, "llbuild ran it, with no changed input")
}

func TestClassify_RerunReplacesEarlierResults(t *testing.T) {
	report := &Report{
		Tasks: []Task{
			{Key: "Ld X", ManifestKey: "P0:::Ld X", Ran: true},
			{Key: "Ld Y", ManifestKey: "P0:::Ld Y", Ran: true},
		},
		taskKeys: map[string]string{"P0:::Ld X": "Ld X", "P0:::Ld Y": "Ld Y"},
	}
	first := builddb.Snapshot{
		Iteration: 2,
		Rules: map[string]builddb.RuleResult{
			"CP0:::Ld X": {Key: "CP0:::Ld X", Iteration: 2, ComputedAt: 2, Signature: []byte{0xAB}},
			"CP0:::Ld Y": {Key: "CP0:::Ld Y", Iteration: 2, ComputedAt: 2},
		},
		Deps: map[string][]string{"CP0:::Ld Y": {"CP0:::Ld X"}},
	}
	require.NoError(t, Classify(t.Context(), report, first))
	require.Equal(t, "ab", report.Tasks[0].Signature)
	require.Equal(t, []string{"Ld X"}, report.Tasks[1].ChangeCauseKeys)
	require.NotEmpty(t, report.RootCauseKeys)

	require.NoError(t, Classify(t.Context(), report, builddb.Snapshot{Iteration: 3}))

	for _, task := range report.Tasks {
		assert.Equal(t, ReasonNeverBuilt, task.ExecutionReason, task.Key)
		assert.Zero(t, task.Iteration, task.Key)
		assert.Empty(t, task.Signature, task.Key)
		assert.False(t, task.RootCause, task.Key)
		assert.Zero(t, task.UpstreamChangedCount, task.Key)
		assert.Empty(t, task.ChangeCauseKeys, task.Key)
	}
	assert.Empty(t, report.RootCauseKeys)
}

func TestClassify_ATaskWithNoRuleIsNeverBuiltOnTheWire(t *testing.T) {
	report := &Report{Tasks: []Task{{Key: "Ld X", ManifestKey: "P0:::Ld X", Ran: true}}}

	require.NoError(t, Classify(t.Context(), report, builddb.Snapshot{Iteration: 3}))

	out, err := json.Marshal(report.Tasks[0])
	require.NoError(t, err)
	assert.JSONEq(t, `{"key":"Ld X","ran":true,"manifestKey":"P0:::Ld X","executionReason":"never-built"}`, string(out))
}

// Values from a Nuke build.db that continued after a Swift error: the arm64 Ld llbuild skipped, its
// swift driver, cancelled as a compile job failed, and the Ld's successful run once the error was fixed.
const (
	skippedLdValue    = "0c"
	failedDriverValue = "0d"
	successfulLdValue = "0a0300000000000000000000000000000000000000ed81000000000000e85d4400000000003da6166b00000000cc59cf2d000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000a4810000000000006c670300000000003da6166b0000000042f7792d000000000000000000000000000000000000000000000000000000000000000000000000"
)

// skippedVariantValue is the value of each Kickstarter `CompileAssetCatalogVariant unthinned` row.
const skippedVariantValue = "0e"

func decodeValue(t *testing.T, s string) []byte {
	t.Helper()

	b, err := hex.DecodeString(s)
	require.NoError(t, err)

	return b
}

// linkAfterDriver is a failed-build snapshot.
func linkAfterDriver(t *testing.T, ldValue string) builddb.Snapshot {
	t.Helper()

	value := func(s string) []byte { return decodeValue(t, s) }

	return builddb.Snapshot{
		Iteration: 2,
		Rules: map[string]builddb.RuleResult{
			"CDriver":   {Key: "CDriver", Iteration: 2, ComputedAt: 2, Value: value(failedDriverValue)},
			"N/obj/a.o": {Key: "N/obj/a.o", Iteration: 2, ComputedAt: 2},
			"CLd":       {Key: "CLd", Iteration: 2, ComputedAt: 2, Value: value(ldValue)},
			"CKept":     {Key: "CKept", Iteration: 1, ComputedAt: 1},
		},
		Deps: map[string][]string{"N/obj/a.o": {"CDriver"}, "CLd": {"N/obj/a.o"}},
	}
}

func TestClassify_ACommandSkippedForAFailedInputDidNotRun(t *testing.T) {
	snap := linkAfterDriver(t, skippedLdValue)

	// A command skipped for a missing input is logged, with that error.
	for _, logged := range []bool{false, true} {
		t.Run(fmt.Sprintf("logged %v", logged), func(t *testing.T) {
			report := ranTasks("Driver", "Ld")
			report.Tasks[1].Ran = logged

			require.NoError(t, Classify(t.Context(), report, snap))

			driver, ld := report.Tasks[0], report.Tasks[1]
			assert.Equal(t, ReasonRanThisBuild, driver.ExecutionReason, "the driver ran and failed")
			assert.True(t, driver.ValueChanged)
			assert.Equal(t, ReasonSkippedFailedInput, ld.ExecutionReason)
			assert.False(t, ld.ValueChanged, "the value only records the skip")
			assert.Equal(t, "ef6cbd2161eaea79", ld.ValueHash, "the skip's own value")
			assert.False(t, ld.RootCause)
			assert.Zero(t, ld.UpstreamChangedCount)
			assert.Empty(t, ld.ChangeCauseKeys)
			assert.Equal(t, []string{"Driver"}, report.RootCauseKeys)
		})
	}
}

func TestClassify_ASuccessfulCommandAfterAFailedOneRan(t *testing.T) {
	current := linkAfterDriver(t, successfulLdValue)
	report := ranTasks("Driver", "Ld")
	report.Tasks[1].Ran = false

	require.NoError(t, Classify(t.Context(), report, current))

	ld := report.Tasks[1]
	assert.Equal(t, ReasonRanUnlogged, ld.ExecutionReason)
	assert.True(t, ld.ValueChanged)
	assert.Equal(t, []string{"Driver"}, ld.ChangeCauseKeys)
}

func TestClassify_ACommandSwiftBuildDidNotStartDidNotRun(t *testing.T) {
	snap := builddb.Snapshot{
		Iteration: 2,
		Rules: map[string]builddb.RuleResult{
			"CPhase":   {Key: "CPhase", Iteration: 2, ComputedAt: 2},
			"N<entry>": {Key: "N<entry>", Iteration: 2, ComputedAt: 2},
			"CVariant": {Key: "CVariant", Iteration: 2, ComputedAt: 2, Value: decodeValue(t, skippedVariantValue)},
			"CKept":    {Key: "CKept", Iteration: 1, ComputedAt: 1},
		},
		Deps: map[string][]string{"N<entry>": {"CPhase"}, "CVariant": {"N<entry>"}},
	}

	for _, logged := range []bool{false, true} {
		t.Run(fmt.Sprintf("logged %v", logged), func(t *testing.T) {
			report := ranTasks("Phase", "Variant")
			report.Tasks[1].Ran = logged

			require.NoError(t, Classify(t.Context(), report, snap))

			variant := report.Tasks[1]
			assert.Equal(t, ReasonSkippedNotStarted, variant.ExecutionReason)
			assert.False(t, variant.ValueChanged, "the value only records the skip")
			assert.Equal(t, "4d7b3ef7300acf70", variant.ValueHash, "the skip's own value")
			assert.False(t, variant.RootCause)
			assert.Zero(t, variant.UpstreamChangedCount)
			assert.Empty(t, variant.ChangeCauseKeys)
			assert.Equal(t, []string{"Phase"}, report.RootCauseKeys)
		})
	}
}

func TestClassify_ValueChangedIsARunThatChangedTheValue(t *testing.T) {
	snap := builddb.Snapshot{Iteration: 3, Rules: merge(
		rules(3, 3, "CChanged", "CUnlogged"),
		rules(3, 2, "CKept"),
		rules(2, 2, "CSkipped"),
	)}
	report := &Report{Tasks: []Task{
		{Key: "Changed", ManifestKey: "Changed", Ran: true},
		{Key: "Unlogged", ManifestKey: "Unlogged"},
		{Key: "Kept", ManifestKey: "Kept", Ran: true},
		{Key: "Skipped", ManifestKey: "Skipped"},
		{Key: "NeverBuilt", ManifestKey: "NeverBuilt", Ran: true},
	}}

	require.NoError(t, Classify(t.Context(), report, snap))

	for _, task := range report.Tasks {
		want := task.Key == "Changed" || task.Key == "Unlogged"
		assert.Equal(t, want, task.ValueChanged, task.Key)
	}

	first := ranTasks("A")
	require.NoError(t, Classify(t.Context(), first, builddb.Snapshot{Iteration: 1, Rules: rules(1, 1, "CA")}))
	assert.False(t, first.Tasks[0].ValueChanged, "a first build changes every value")
}

func TestClassify_HashesTheValueOfEveryTaskWithARule(t *testing.T) {
	value := []byte{1, 2, 3, 4, 0xbb, 0}
	const hash = "b709ac05da003fb5"
	row := func(builtAt int64, value []byte) builddb.RuleResult {
		return builddb.RuleResult{Iteration: builtAt, ComputedAt: builtAt, Value: value}
	}
	snap := builddb.Snapshot{Iteration: 3, Rules: map[string]builddb.RuleResult{
		"CRan":         row(3, value),
		"CUnlogged":    row(3, value),
		"CReused":      row(2, value),
		"CContradicts": row(2, value),
		"CFailedInput": row(3, decodeValue(t, skippedLdValue)),
		"CNotStarted":  row(3, decodeValue(t, skippedVariantValue)),
		"CDriver":      row(3, value),
		"CNull":        row(3, nil),
	}}
	report := &Report{Tasks: []Task{
		{Key: "Ran", ManifestKey: "Ran", Ran: true},
		{Key: "Unlogged", ManifestKey: "Unlogged"},
		{Key: "Reused", ManifestKey: "Reused", Planned: true},
		{Key: "Contradicts", ManifestKey: "Contradicts", Ran: true},
		{Key: "FailedInput", ManifestKey: "FailedInput", Ran: true},
		{Key: "NotStarted", ManifestKey: "NotStarted"},
		{Key: "Driver", ManifestKey: "Driver", Ran: true},
		{Key: "Compile a.swift", ManifestKey: "Driver", Ran: true},
		{Key: "Null", ManifestKey: "Null", Ran: true},
		{Key: "NeverBuilt", ManifestKey: "NeverBuilt", Ran: true},
		{Key: "CreateBuildDescription", Ran: true},
	}}

	require.NoError(t, Classify(t.Context(), report, snap))

	want := map[string]struct {
		reason ExecutionReason
		hash   string
	}{
		"Ran":                    {ReasonRanThisBuild, hash},
		"Unlogged":               {ReasonRanUnlogged, hash},
		"Reused":                 {ReasonSkippedUpToDate, hash},
		"Contradicts":            {ReasonUnclassified, hash},
		"FailedInput":            {ReasonSkippedFailedInput, "ef6cbd2161eaea79"},
		"NotStarted":             {ReasonSkippedNotStarted, "4d7b3ef7300acf70"},
		"Driver":                 {ReasonRanThisBuild, hash},
		"Compile a.swift":        {ReasonRanThisBuild, hash},
		"Null":                   {ReasonRanThisBuild, ""},
		"NeverBuilt":             {ReasonNeverBuilt, ""},
		"CreateBuildDescription": {"", ""},
	}
	for _, task := range report.Tasks {
		assert.Equal(t, want[task.Key].reason, task.ExecutionReason, task.Key)
		assert.Equal(t, want[task.Key].hash, task.ValueHash, task.Key)
	}

	out, err := json.Marshal(report.Tasks[0])
	require.NoError(t, err)
	assert.Contains(t, string(out), `"valueHash":"`+hash+`"`)

	first := ranTasks("A")
	require.NoError(t, Classify(t.Context(), first, builddb.Snapshot{Iteration: 1, Rules: map[string]builddb.RuleResult{"CA": row(1, value)}}))
	assert.False(t, first.Tasks[0].ValueChanged)
	assert.Equal(t, hash, first.Tasks[0].ValueHash, "a first build's values hash too")

	require.NoError(t, Classify(t.Context(), report, builddb.Snapshot{Iteration: 3}))
	for _, task := range report.Tasks {
		assert.Empty(t, task.ValueHash, task.Key)
	}
}

func TestClassify_HashesASharedRuleOnceForAllItsTasks(t *testing.T) {
	// The allocations hashing adds to Classify when one rule backs n tasks, as a swift driver's backs its sub-events.
	hashingAllocs := func(n int) float64 {
		allocs := func(value []byte) float64 {
			snap := builddb.Snapshot{Iteration: 2, Rules: map[string]builddb.RuleResult{"CDriver": {Iteration: 2, ComputedAt: 2, Value: value}}}
			report := &Report{}
			for i := range n {
				report.Tasks = append(report.Tasks, Task{Key: fmt.Sprintf("Compile %d.swift", i), ManifestKey: "Driver", Ran: true})
			}

			return testing.AllocsPerRun(10, func() {
				if err := Classify(t.Context(), report, snap); err != nil {
					t.Fatal(err)
				}
			})
		}

		return allocs([]byte{1, 2, 3}) - allocs(nil)
	}

	assert.Positive(t, hashingAllocs(1))
	assert.InDelta(t, hashingAllocs(1), hashingAllocs(100), 0, "only the rule's first task hashes its value")
}
