// Package redactiontest computes the placeholders the CLI shares with the backends, so tests can pin them.
package redactiontest

import (
	"strings"
	"testing"

	"github.com/bitrise-io/redactor"
)

// MarkerBody is redactor.RedactedMarker without the '<' that JSON escapes.
func MarkerBody() string {
	return strings.TrimPrefix(redactor.RedactedMarker, "<")
}

func Placeholder(t *testing.T, workspaceID, value string) string {
	t.Helper()

	cfg, err := redactor.DefaultConfig()
	if err != nil {
		t.Fatal(err)
	}
	r, err := redactor.New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	return r.NewSession(redactor.WithKey(workspaceID)).Placeholder(value)
}
