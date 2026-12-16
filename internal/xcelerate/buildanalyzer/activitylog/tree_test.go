//go:build unit

package activitylog_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcactivitylog/slf/slftest"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/activitylog"
)

const treeBase = 812533954.0

// A plan named in another top-level section is not the primary build's, though it lies inside its window.
func TestRead_DescriptionHash_FromPrimarySubtreeOnly(t *testing.T) {
	const (
		mainPlan  = "7d51fd30678a682f67f3d160cb08c0bb"
		otherPlan = "11111111111111111111111111111111"
	)

	gz := slftest.TreeLog(t,
		slftest.Section{
			Class:    "IDEActivityLogSection",
			Title:    "Build App",
			Started:  treeBase,
			Stopped:  treeBase + 10,
			Children: []slftest.Section{slftest.CreateBuildDescription(mainPlan, treeBase+1)},
		},
		slftest.Section{
			Class:    "IDEActivityLogSection",
			Title:    "Prepare packages",
			Started:  treeBase + 2,
			Stopped:  treeBase + 2.0001,
			Children: []slftest.Section{slftest.CreateBuildDescription(otherPlan, treeBase+2)},
		},
	)

	log, err := activitylog.Read(t.Context(), slftest.WriteLog(t, "siblings.xcactivitylog", gz))
	require.NoError(t, err)
	require.NoError(t, log.Fallback)

	assert.Equal(t, "Build App", log.Build.Title)
	assert.Equal(t, mainPlan, log.Build.DescriptionHash)
}
