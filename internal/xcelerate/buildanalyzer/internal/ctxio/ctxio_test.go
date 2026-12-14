//go:build unit

package ctxio_test

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/internal/ctxio"
)

func TestReader_ReadsUntilCtxEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	r := ctxio.Reader(ctx, strings.NewReader("abcd"))

	head := make([]byte, 2)
	_, err := io.ReadFull(r, head)
	require.NoError(t, err)
	assert.Equal(t, "ab", string(head))

	cancel()
	_, err = r.Read(head)
	require.ErrorIs(t, err, context.Canceled)

	body, err := io.ReadAll(ctxio.Reader(t.Context(), strings.NewReader("abcd")))
	require.NoError(t, err)
	assert.Equal(t, "abcd", string(body))
}
