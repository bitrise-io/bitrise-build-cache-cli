//go:build unit

package xcode

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_markExplicitToggles(t *testing.T) {
	cases := []struct {
		name         string
		args         []string
		wantExplicit bool
		wantEnabled  bool
	}{
		{name: "absent"},
		{name: "wrapperless on", args: []string{"--" + wrapperlessPipelineFlag}, wantExplicit: true, wantEnabled: true},
		{name: "wrapperless off", args: []string{"--" + wrapperlessPipelineFlag + "=false"}, wantExplicit: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orig := activateXcodeParams
			t.Cleanup(func() {
				activateXcodeParams = orig
				activateXcodeCmd.Flags().Lookup(wrapperlessPipelineFlag).Changed = false
			})
			require.NoError(t, activateXcodeCmd.ParseFlags(tc.args))

			params := activateXcodeParams
			params.WrapperlessPipelineExplicit = !tc.wantExplicit
			markExplicitToggles(activateXcodeCmd, &params)

			assert.Equal(t, tc.wantExplicit, params.WrapperlessPipelineExplicit)
			assert.Equal(t, tc.wantEnabled, params.WrapperlessPipelineEnabled)
		})
	}
}
