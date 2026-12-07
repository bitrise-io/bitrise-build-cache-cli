// Package redaction is the CLI's seam onto github.com/bitrise-io/redactor.
package redaction

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/bitrise-io/go-utils/v2/log"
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

// Session fails closed: when the redactor cannot be built, every method returns empty output.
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

// Envs returns a redacted copy.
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

// NewLogSession masks declared secrets and token line by line, so interleaved or CRLF multi-line secrets are still caught.
func NewLogSession(workspaceID string, envs map[string]string, token string) (*Session, error) {
	r, err := sharedRedactor()
	if err != nil {
		return nil, err
	}

	s := r.NewSession(redactor.WithKey(workspaceID))
	s.AddSecrets(logSecrets(envs, token)...)

	return &Session{s: s}, nil
}

const minSecretLineLen = 8

func logSecrets(envs map[string]string, token string) []string {
	values := append(redactor.ExtractSecretValues(envs), token)
	secrets := make([]string, 0, len(values))
	for _, v := range values {
		if strings.TrimSpace(v) == "" {
			continue
		}

		secrets = append(secrets, v)
		if !strings.Contains(v, "\n") {
			continue
		}

		lf := strings.ReplaceAll(v, "\r\n", "\n")
		secrets = append(secrets, lf, strings.ReplaceAll(lf, "\n", `\n`))
		for line := range strings.SplitSeq(v, "\n") {
			if line = strings.TrimSuffix(line, "\r"); len(strings.TrimSpace(line)) >= minSecretLineLen {
				secrets = append(secrets, line)
			}
		}
	}

	return secrets
}

// LineWriter redacts whole lines, holding a partial one until its newline or Close; Close closes w.
func (s *Session) LineWriter(w io.WriteCloser) io.WriteCloser {
	return &lineWriter{session: s, w: w}
}

type lineWriter struct {
	mu      sync.Mutex
	session *Session
	w       io.WriteCloser
	pending []byte
}

func (l *lineWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.pending = append(l.pending, p...)

	return len(p), l.flush(bytes.LastIndexByte(l.pending, '\n') + 1)
}

func (l *lineWriter) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	return errors.Join(l.flush(len(l.pending)), l.w.Close())
}

func (l *lineWriter) flush(end int) error {
	if end == 0 {
		return nil
	}

	out := l.session.Values(string(l.pending[:end]))
	l.pending = append(l.pending[:0], l.pending[end:]...)

	if _, err := io.WriteString(l.w, out); err != nil {
		return fmt.Errorf("write redacted log: %w", err)
	}

	return nil
}
