// Package redaction is the CLI's seam onto github.com/bitrise-io/redactor.
package redaction

import (
	"bytes"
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
	stderrLogger().Warnf("Secret redaction unavailable, redactable invocation fields are sent empty and redacted log files are not written: %v", err)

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
	for _, v := range append(redactor.ExtractSecretValues(envs), token) {
		if core, lf := printedForms(v); core != "" {
			s.AddSecrets(core, lf)
		}
	}

	return &Session{s: s}
}

// printedForms is v without trailing line breaks, as command substitution prints it, and that LF-normalised; empty when v is whitespace-only.
func printedForms(v string) (string, string) {
	core := strings.TrimRight(v, "\r\n")
	if strings.TrimSpace(core) == "" {
		return "", ""
	}

	return core, strings.ReplaceAll(core, "\r\n", "\n")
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
	out, _ := recovering("Secret redaction failed, the field is sent empty", redact)

	return out
}

func recovering[T any](warning string, redact func() T) (T, bool) {
	var out T
	ok := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				stderrLogger().Warnf("%s: %v", warning, r)
			}
		}()
		out, ok = redact(), true
	}()

	return out, ok
}

// LogSession is the only source of a LineWriter, so a LineWriter's own placeholders cannot be workspace-keyed.
type LogSession struct {
	s *redactor.Session
}

// NewLogSession uses the per-process random key, since the log is uploaded and a guessable slug would let readers check guesses offline.
func NewLogSession(envs map[string]string, token string) (*LogSession, error) {
	r, err := sharedRedactor()
	if err != nil {
		return nil, err
	}

	s := r.NewSession()
	s.AddSecrets(logSecrets(envs, token)...)

	return &LogSession{s: s}, nil
}

const minSecretLineLen = 8

func logSecrets(envs map[string]string, token string) []string {
	values := append(redactor.ExtractSecretValues(envs), token)
	secrets := make([]string, 0, len(values))
	for _, v := range values {
		core, lf := printedForms(v)
		if core == "" {
			continue
		}

		secrets = append(secrets, core)
		if !strings.Contains(core, "\n") {
			continue
		}

		secrets = append(secrets, lf, strings.ReplaceAll(lf, "\n", `\n`))
		var lines []string
		anyLong := false
		for line := range strings.SplitSeq(lf, "\n") {
			if line = strings.TrimSpace(line); line != "" {
				lines = append(lines, line)
				anyLong = anyLong || len(line) >= minSecretLineLen
			}
		}
		for _, line := range lines {
			if !anyLong || len(line) >= minSecretLineLen {
				secrets = append(secrets, line)
			}
		}
	}

	return secrets
}

// LineWriter redacts whole lines, holding a partial one until its newline or Close; Close closes w.
func (s *LogSession) LineWriter(w io.WriteCloser) io.WriteCloser {
	return &lineWriter{session: s.s, w: w}
}

type lineWriter struct {
	mu      sync.Mutex
	session *redactor.Session
	w       io.WriteCloser
	pending []byte
	dropped bool
}

func (l *lineWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.dropped {
		return len(p), nil
	}

	l.pending = append(l.pending, p...)
	l.flush(bytes.LastIndexByte(l.pending, '\n') + 1)

	return len(p), nil
}

func (l *lineWriter) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.flush(len(l.pending))
	l.dropped = true
	if err := l.w.Close(); err != nil {
		return fmt.Errorf("close log file: %w", err)
	}

	return nil
}

func (l *lineWriter) flush(end int) {
	if end == 0 {
		return
	}

	chunk := string(l.pending[:end])
	out, ok := recovering("Secret redaction failed, the rest of the log file is dropped", func() string {
		return l.session.RedactBySecretValues(chunk)
	})
	if !ok {
		l.dropped, l.pending = true, nil

		return
	}
	l.pending = append(l.pending[:0], l.pending[end:]...)

	// An error would make the go-utils logger print the raw message to stdout.
	if _, err := io.WriteString(l.w, out); err != nil {
		l.dropped, l.pending = true, nil
		stderrLogger().Warnf("Writing the log file failed, the rest of the log file is dropped: %v", err)
	}
}
