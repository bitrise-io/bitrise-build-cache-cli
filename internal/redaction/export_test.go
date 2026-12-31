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

// PanickingSessionForTest wraps a zero redactor.Session, whose every redaction panics.
func PanickingSessionForTest() *Session {
	return &Session{s: &redactor.Session{}}
}

func PanickingLogSessionForTest() *LogSession {
	return &LogSession{s: &redactor.Session{}}
}

func (s *Session) PlaceholderForTest(v string) string {
	return s.s.Placeholder(v)
}

func (s *LogSession) PlaceholderForTest(v string) string {
	return s.s.Placeholder(v)
}
