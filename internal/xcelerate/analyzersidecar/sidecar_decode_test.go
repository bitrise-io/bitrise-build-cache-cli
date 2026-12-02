//go:build unit

package analyzersidecar

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
)

// DecodeSidecar returns the sidecar at path, decompressed, and its Report.
func DecodeSidecar(t *testing.T, path string) ([]byte, buildanalyzer.Report) {
	t.Helper()

	f, err := os.Open(path) //nolint:gosec // test file
	require.NoError(t, err)
	defer func() { _ = f.Close() }()

	zr, err := gzip.NewReader(f)
	require.NoError(t, err)

	body, err := io.ReadAll(zr)
	require.NoError(t, err)

	var rep buildanalyzer.Report
	require.NoError(t, json.Unmarshal(body, &rep))

	return body, rep
}
