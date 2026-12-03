//go:build unit

package buildanalyzer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSLFReader_DoubleWithDecimalDigitsOnly(t *testing.T) {
	tests := []struct {
		literal string
		want    float64
	}{
		{literal: "0000000000000000^", want: 0},
		{literal: "0000000000000040^", want: 2},
		{literal: "000000000000f03f^", want: 1},
	}

	for _, tc := range tests {
		t.Run(tc.literal, func(t *testing.T) {
			r, err := newSLFReader([]byte(slfMagic + tc.literal))
			require.NoError(t, err)

			tok, err := r.next()
			require.NoError(t, err)
			assert.Equal(t, tokenDouble, tok.kind)
			assert.InDelta(t, tc.want, tok.floatVal, 0)
		})
	}
}
