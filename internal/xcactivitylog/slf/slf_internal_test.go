//go:build unit

package slf

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReader_DoubleWithDecimalDigitsOnly(t *testing.T) {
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
			r, err := NewReader([]byte(Magic + tc.literal))
			require.NoError(t, err)

			tok, err := r.Next()
			require.NoError(t, err)
			assert.Equal(t, KindDouble, tok.Kind)
			assert.InDelta(t, tc.want, tok.Float, 0)
		})
	}
}

func TestReader_DoubleWithDecimalDigitsOnly_WrongLength(t *testing.T) {
	for _, literal := range []string{"^", "123^", "00000000000000000^"} {
		t.Run(literal, func(t *testing.T) {
			r, err := NewReader([]byte(Magic + literal))
			require.NoError(t, err)

			_, err = r.Next()
			assert.ErrorContains(t, err, "wrong length")
		})
	}
}

func TestReader_MalformedHeader(t *testing.T) {
	tests := []struct {
		header  string
		wantErr string
	}{
		{header: "12-", wantErr: "digits before nil"},
		{header: "12!", wantErr: "unknown sentinel"},
		{header: "!", wantErr: "unknown sentinel"},
	}

	for _, tc := range tests {
		t.Run(tc.header, func(t *testing.T) {
			r, err := NewReader([]byte(Magic + tc.header))
			require.NoError(t, err)

			_, err = r.Next()
			assert.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestReader_PayloadLengthPastEnd(t *testing.T) {
	for _, header := range []string{`9223372036854775807"`, `18446744073709551615"`, `5"abc`} {
		t.Run(header, func(t *testing.T) {
			r, err := NewReader([]byte(Magic + header))
			require.NoError(t, err)

			_, err = r.Next()
			assert.ErrorContains(t, err, "out of bounds")
		})
	}
}
