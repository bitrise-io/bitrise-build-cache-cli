// Package redactiontest computes the placeholders the CLI shares with the backends, so tests can pin them.
package redactiontest

import (
	"testing"

	"github.com/bitrise-io/redactor"
	"github.com/stretchr/testify/require"
)

func Placeholder(t *testing.T, workspaceID, value string) string {
	t.Helper()

	cfg, err := redactor.DefaultConfig()
	require.NoError(t, err)
	r, err := redactor.New(cfg)
	require.NoError(t, err)

	return r.NewSession(redactor.WithKey(workspaceID)).Placeholder(value)
}
