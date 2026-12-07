// Package redaction is the CLI's seam onto github.com/bitrise-io/redactor.
package redaction

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/bitrise-io/go-utils/v2/redactwriter"
	"github.com/bitrise-io/redactor"
)

//nolint:gochecknoglobals // built once per process, read-only; swapped only by export_test.go
var sharedRedactor = sync.OnceValues(buildRedactor)

func buildRedactor() (*redactor.Redactor, error) {
	cfg, err := redactor.DefaultConfig()
	if err == nil {
		var r *redactor.Redactor
		if r, err = redactor.New(cfg); err == nil {
			return r, nil
		}
	}

	err = fmt.Errorf("build secret redactor: %w", err)
	stderrLogger().Warnf("Secret redaction unavailable, redactable invocation fields are sent empty: %v", err)

	return nil, err
}

// stderrLogger keeps warnings off stdout, which carries xcodebuild output piped into formatters.
func stderrLogger() log.Logger {
	return log.NewLogger(log.WithOutput(os.Stderr))
}

// Session fails closed: when the redactor cannot be built, Err says why and every method returns empty output.
type Session struct {
	s   *redactor.Session
	err error
}

// NewSession keys placeholders by workspaceID, as the backends do (empty means a random per-process key); envs must be raw.
func NewSession(workspaceID string, envs map[string]string, token string) *Session {
	r, err := sharedRedactor()
	if err != nil {
		return &Session{err: err}
	}

	s := r.NewSession(redactor.WithKey(workspaceID))
	s.AddSecretsFromEnvs(envs)
	s.AddSecrets(token)

	return &Session{s: s}
}

func (s *Session) Err() error {
	return s.err
}

// Values masks declared secrets only; signature rules would mangle command lines.
func (s *Session) Values(str string) string {
	if s.s == nil {
		return ""
	}

	return failClosed(func() string { return s.s.RedactBySecretValues(str) })
}

// Envs returns a redacted copy; envs itself is never changed.
func (s *Session) Envs(envs map[string]string) map[string]string {
	if s.s == nil || envs == nil {
		return nil
	}

	return failClosed(func() map[string]string {
		redacted := make(map[string]string, len(envs))
		for k, v := range envs {
			redacted[k] = s.s.RedactKeyValue(k, v)
		}

		return redacted
	})
}

func failClosed[T any](redact func() T) T {
	var out T
	func() {
		defer func() {
			if r := recover(); r != nil {
				stderrLogger().Warnf("Secret redaction failed, the field is sent empty: %v", r)
			}
		}()
		out = redact()
	}()

	return out
}

// NewLogWriter masks declared secrets and token like bitrise CLI's stdout filter, multi-line ones included; Close closes w.
func NewLogWriter(envs map[string]string, token string, w io.WriteCloser) io.WriteCloser {
	var secrets []string
	for _, v := range append(redactor.ExtractSecretValues(envs), token) {
		if strings.TrimSpace(v) != "" {
			secrets = append(secrets, v)
		}
	}

	return &logWriter{Writer: redactwriter.New(secrets, w, stderrLogger()), target: w}
}

type logWriter struct {
	*redactwriter.Writer

	target io.Closer
}

func (l *logWriter) Close() error {
	return errors.Join(l.Writer.Close(), l.target.Close())
}
