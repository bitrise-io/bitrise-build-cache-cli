//go:build unit

package redaction

import (
	"testing"

	"github.com/bitrise-io/redactor"
)

func SetSharedRedactorForTest(t *testing.T, build func() (*redactor.Redactor, error)) {
	t.Helper()

	orig := sharedRedactor
	sharedRedactor = build
	t.Cleanup(func() { sharedRedactor = orig })
}

