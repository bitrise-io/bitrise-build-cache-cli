//go:build unit

package xcode

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_markExplicitToggles(t *testing.T) {
	cases := []struct {
		name                 string
		args                 []string
		wantWExplicit, wantW bool
		wantDExplicit, wantD bool
	}{
		{name: "absent"},
		{name: "wrapperless on", args: []string{"--" + wrapperlessPipelineFlag}, wantWExplicit: true, wantW: true},
		{name: "wrapperless off", args: []string{"--" + wrapperlessPipelineFlag + "=false"}, wantWExplicit: true},
		{name: "details on", args: []string{"--" + detailsUploadFlag}, wantDExplicit: true, wantD: true},
		{name: "details on, explicit true", args: []string{"--" + detailsUploadFlag + "=true"}, wantDExplicit: true, wantD: true},
		{name: "details off", args: []string{"--" + detailsUploadFlag + "=false"}, wantDExplicit: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orig := activateXcodeParams
			t.Cleanup(func() {
				activateXcodeParams = orig
				for _, name := range []string{wrapperlessPipelineFlag, detailsUploadFlag} {
					activateXcodeCmd.Flags().Lookup(name).Changed = false
				}
			})
			require.NoError(t, activateXcodeCmd.ParseFlags(tc.args))

			params := activateXcodeParams
			params.WrapperlessPipelineExplicit = !tc.wantWExplicit
			params.DetailsUploadExplicit = !tc.wantDExplicit
			markExplicitToggles(activateXcodeCmd, &params)

			assert.Equal(t, tc.wantWExplicit, params.WrapperlessPipelineExplicit, "wrapperless explicit")
			assert.Equal(t, tc.wantW, params.WrapperlessPipelineEnabled, "wrapperless")
			assert.Equal(t, tc.wantDExplicit, params.DetailsUploadExplicit, "details explicit")
			assert.Equal(t, tc.wantD, params.DetailsUploadEnabled, "details")
		})
	}
}

func Test_detailsUploadFlagIsHidden(t *testing.T) {
	flag := activateXcodeCmd.Flags().Lookup(detailsUploadFlag)
	require.NotNil(t, flag)

	assert.True(t, flag.Hidden)
	assert.Equal(t, "false", flag.DefValue, "details upload must default off (opt-in)")
}
