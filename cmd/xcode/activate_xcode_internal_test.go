//go:build unit

package xcode

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/xcelerate"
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

			assert.Equal(t, xcelerate.Params{
				WrapperlessPipelineEnabled:  tc.wantW,
				WrapperlessPipelineExplicit: tc.wantWExplicit,
				DetailsUploadEnabled:        tc.wantD,
				DetailsUploadExplicit:       tc.wantDExplicit,
			}, xcelerate.Params{
				WrapperlessPipelineEnabled:  params.WrapperlessPipelineEnabled,
				WrapperlessPipelineExplicit: params.WrapperlessPipelineExplicit,
				DetailsUploadEnabled:        params.DetailsUploadEnabled,
				DetailsUploadExplicit:       params.DetailsUploadExplicit,
			})
		})
	}
}
