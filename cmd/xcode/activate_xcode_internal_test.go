//go:build unit

package xcode

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_activateXcodeCmd_explicitDetailsUploadFalseIsMarkedSet(t *testing.T) {
	flag := activateXcodeCmd.Flags().Lookup(detailsUploadFlag)
	require.NotNil(t, flag)
	orig := activateXcodeParams
	t.Cleanup(func() {
		activateXcodeParams = orig
		flag.Changed = false
	})

	require.NoError(t, activateXcodeCmd.ParseFlags([]string{"--" + detailsUploadFlag + "=false"}))
	markDetailsUploadSet(activateXcodeCmd, &activateXcodeParams)

	assert.True(t, activateXcodeParams.DetailsUploadSet)
	assert.False(t, activateXcodeParams.DetailsUploadEnabled)
}

func Test_activateXcodeCmd_absentDetailsUploadIsNotMarkedSet(t *testing.T) {
	params := activateXcodeParams

	markDetailsUploadSet(activateXcodeCmd, &params)

	assert.False(t, params.DetailsUploadSet)
}
