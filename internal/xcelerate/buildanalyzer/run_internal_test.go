//go:build unit

package buildanalyzer

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildDBStageContext_LeavesAThirdForTheRest(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()

	stage, stageCancel := buildDBStageContext(ctx)
	defer stageCancel()

	deadline, ok := stage.Deadline()
	require.True(t, ok)
	assert.InDelta(t, (40 * time.Minute).Seconds(), time.Until(deadline).Seconds(), 5)

	unbounded, unboundedCancel := buildDBStageContext(t.Context())
	defer unboundedCancel()

	_, ok = unbounded.Deadline()
	assert.False(t, ok)
}

func TestJoinBuildData_OverrunBuildDBStageIsAWarning(t *testing.T) {
	db := prepareTempDB(t, []insertRow{{keyID: 1, key: "CA", builtAt: 2}}, 2)
	report := Report{Tasks: []Task{{Key: "A", ManifestKey: "A", Ran: true}}}

	warnings, err := joinBuildData(t.Context(), &stopAfter{Context: t.Context()}, &report, "", "", false,
		RunOptions{ExplicitBuildDB: db, DisableSnapshot: true})

	require.NoError(t, err)
	require.Len(t, warnings, 1)
	require.ErrorIs(t, warnings[0], context.DeadlineExceeded)
	assert.Empty(t, report.Tasks[0].ExecutionReason)
	assert.Equal(t, []string{"manifest", "build.db"}, report.Unjoined)
}
