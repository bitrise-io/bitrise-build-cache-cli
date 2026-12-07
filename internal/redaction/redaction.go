// Package redaction is the CLI's seam onto github.com/bitrise-io/redactor.
package redaction

import (
	"bytes"
	"errors"
	"fmt"
	"io"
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
	log.NewLogger().Warnf("Secret redaction unavailable, redactable analytics fields are sent empty: %v", err)

	return nil, err
}

// Session fails closed: when the redactor cannot be built, Err says why and every method returns empty output.
type Session struct {
	s   *redactor.Session
	err error
}

// NewSession keys placeholders by workspaceID, as the backends do; envs must be raw, before any redaction.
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

// Values masks declared secrets only, leaving the rest of s intact.
func (s *Session) Values(str string) string {
	if s.s == nil {
		return ""
	}

	return s.s.RedactBySecretValues(str)
}

// Envs returns a redacted copy; envs itself is never changed.
func (s *Session) Envs(envs map[string]string) map[string]string {
	if s.s == nil || envs == nil {
		return nil
	}

	out := make(map[string]string, len(envs))
	for k, v := range envs {
		out[k] = s.s.RedactKeyValue(k, v)
	}

	return out
}

// NewLineWriter masks declared secrets per whole line; a partial line waits for its newline or Close.
func NewLineWriter(s *Session, w io.WriteCloser) io.WriteCloser {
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

	end := bytes.LastIndexByte(l.pending, '\n') + 1
	if end == 0 {
		return len(p), nil
	}

	err := l.flush(end)

	return len(p), err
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
