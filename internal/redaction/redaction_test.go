//go:build unit

package redaction_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/bitrise-io/redactor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/redaction"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/redaction/redactiontest"
)

const (
	workspaceID = "ws-slug-1"
	declared    = "decl4red-s3cret-value"
	cliToken    = "bitpat_cli-token-value" //nolint:gosec // test fixture
)

func rawEnvs() map[string]string {
	return map[string]string{
		"BITRISE_SECRET_ENV_KEY_LIST": "DEPLOY_SECRET",
		"DEPLOY_SECRET":               declared,
		"BITRISE_GIT_BRANCH":          "feature/login",
	}
}

func TestSession_ValuesMasksDeclaredSecretsWithWorkspaceKeyedPlaceholders(t *testing.T) {
	s := redaction.NewSession(workspaceID, rawEnvs(), cliToken)
	require.NoError(t, s.Err())

	got := s.Values("xcodebuild SECRET=" + declared + " TOKEN=" + cliToken)

	assert.Equal(t, "xcodebuild SECRET="+ph(t, declared)+" TOKEN="+ph(t, cliToken), got)
}

func TestSession_ValuesMasksSecretsPrintedWithoutTheirLineBreaks(t *testing.T) {
	s := redaction.NewSession(workspaceID, declaredEnvs("pass12\n"), "bitpat_tok\r\n")

	assert.Equal(t, "xcodebuild CANARY="+ph(t, "pass12")+" TOKEN="+ph(t, "bitpat_tok")+" build",
		s.Values("xcodebuild CANARY=pass12 TOKEN=bitpat_tok build"))
	assert.Equal(t, "echo "+ph(t, "pass12\n"), s.Values("echo pass12\n"))
}

func TestSession_ValuesMasksCRLFSecretPrintedWithLF(t *testing.T) {
	s := redaction.NewSession(workspaceID, declaredEnvs("line-one\r\nline-two"), "")

	assert.Equal(t, "run "+ph(t, "line-one\nline-two")+" done", s.Values("run line-one\nline-two done"))
	assert.Equal(t, "run "+ph(t, "line-one\r\nline-two")+" done", s.Values("run line-one\r\nline-two done"))
}

func TestSession_ValuesLeavesUndeclaredLabelledValues(t *testing.T) {
	s := redaction.NewSession(workspaceID, rawEnvs(), cliToken)

	in := "./gradlew assembleRelease -Pandroid.injected.signing.store.password=pw123 --stacktrace"

	assert.Equal(t, in, s.Values(in))
}

func TestSession_EmptyTokenIsNotDeclared(t *testing.T) {
	s := redaction.NewSession(workspaceID, nil, "")

	assert.Equal(t, "build succeeded", s.Values("build succeeded"))
}

func TestSession_EnvsReturnsRedactedCopy(t *testing.T) {
	envs := rawEnvs()
	envs["BITRISE_BUILD_CACHE_AUTH_TOKEN"] = cliToken
	s := redaction.NewSession(workspaceID, envs, cliToken)

	got := s.Envs(envs)

	assert.Equal(t, ph(t, declared), got["DEPLOY_SECRET"])
	assert.Equal(t, ph(t, cliToken), got["BITRISE_BUILD_CACHE_AUTH_TOKEN"])
	assert.Equal(t, "feature/login", got["BITRISE_GIT_BRANCH"])
	assert.Equal(t, declared, envs["DEPLOY_SECRET"], "the caller's map must not be touched")
	assert.Nil(t, s.Envs(nil))
}

func TestSession_FailsClosedWhenRedactorUnavailable(t *testing.T) {
	buildErr := errors.New("no signatures")
	redaction.SetSharedRedactorForTest(t, func() (*redactor.Redactor, error) { return nil, buildErr })

	s := redaction.NewSession(workspaceID, rawEnvs(), cliToken)

	require.ErrorIs(t, s.Err(), buildErr)
	assert.Empty(t, s.Values("xcodebuild SECRET="+declared))
	assert.Nil(t, s.Envs(rawEnvs()))
}

func TestSession_FailsClosedWhenRedactionPanics(t *testing.T) {
	s := redaction.PanickingSessionForTest()

	assert.NotPanics(t, func() {
		assert.Empty(t, s.Values("xcodebuild SECRET="+declared))
		assert.Nil(t, s.Envs(rawEnvs()))
	})
}

type closeRecorder struct {
	bytes.Buffer

	closed bool
}

func (c *closeRecorder) Close() error {
	c.closed = true

	return nil
}

func newLogWriter(t *testing.T, envs map[string]string, token string) (io.WriteCloser, *closeRecorder, func(string) string) {
	t.Helper()

	s, err := redaction.NewLogSession(envs, token)
	require.NoError(t, err)
	out := &closeRecorder{}

	return s.LineWriter(out), out, s.PlaceholderForTest
}

func writeLines(t *testing.T, w io.Writer, lines ...string) {
	t.Helper()

	for _, l := range lines {
		_, err := io.WriteString(w, l+"\n")
		require.NoError(t, err)
	}
}

func declaredEnvs(value string) map[string]string {
	return map[string]string{"BITRISE_SECRET_ENV_KEY_LIST": "SECRET", "SECRET": value}
}

func ph(t *testing.T, v string) string {
	t.Helper()

	return redactiontest.Placeholder(t, workspaceID, v)
}

func TestLogSession_PlaceholdersUseTheRedactorsRandomKey(t *testing.T) {
	envs := rawEnvs()
	envs["BITRISE_APP_SLUG"] = "app-slug-1"
	envs["BITRISE_BUILD_CACHE_WORKSPACE_ID"] = workspaceID
	s, err := redaction.NewLogSession(envs, cliToken)
	require.NoError(t, err)

	got := s.PlaceholderForTest(declared)

	assert.Equal(t, redaction.NewSession("", nil, "").PlaceholderForTest(declared), got)
	assert.NotEqual(t, ph(t, declared), got)
}

func TestLogWriter_MasksMultiLineSecretInterleavedWithOtherOutput(t *testing.T) {
	const begin, body, end = "-----BEGIN PRIVATE KEY-----", "MIIEvQIBADANBgkqhkiG9w0BAQEFAASC", "-----END PRIVATE KEY-----"
	w, out, ph := newLogWriter(t, declaredEnvs(begin+"\n"+body+"\n"+end), "")

	writeLines(t, w, "key: "+begin, "warning: unrelated", body, end, `"key":"`+begin+`\n`+body+`\n`+end+`"`)
	require.NoError(t, w.Close())

	escaped := begin + `\n` + body + `\n` + end
	assert.Equal(t, "key: "+ph(begin)+"\nwarning: unrelated\n"+ph(body)+"\n"+ph(end)+"\n"+`"key":"`+ph(escaped)+`"`+"\n", out.String())
}

func TestLogWriter_MasksCRLFMultiLineSecretPrintedWithLF(t *testing.T) {
	const first, second = "first-secret-line", "second-secret-line"
	w, out, ph := newLogWriter(t, declaredEnvs(first+"\r\n"+second+"\r\n"), "")

	writeLines(t, w, first, second)
	require.NoError(t, w.Close())

	assert.Equal(t, ph(first)+"\n"+ph(second)+"\n", out.String())
}

func TestLogWriter_MasksMultiLineSecretWrittenInOneWrite(t *testing.T) {
	const first, second = "first-secret-line", "second-secret-line"
	w, out, ph := newLogWriter(t, declaredEnvs(first+"\r\n"+second), "")

	_, err := io.WriteString(w, "argv K="+first+"\r\n"+second+" X\n")
	require.NoError(t, err)
	_, err = io.WriteString(w, "k="+first+"\n"+second+" X\n")
	require.NoError(t, err)
	require.NoError(t, w.Close())

	assert.Equal(t, "argv K="+ph(first+"\r\n"+second)+" X\nk="+ph(first+"\n"+second)+" X\n", out.String())
}

func TestLogWriter_MasksTrimmedLinesOfMultiLineSecret(t *testing.T) {
	const keyLine = `"api_key": "abcd1234efgh",`
	w, out, ph := newLogWriter(t, declaredEnvs("{\n  "+keyLine+"\n  \"n\": 1\n}"), "")

	writeLines(t, w, "{", "  "+keyLine, `  "n": 1`, "}", "\t"+keyLine)
	require.NoError(t, w.Close())

	assert.Equal(t, "{\n  "+ph(keyLine)+"\n  \"n\": 1\n}\n\t"+ph(keyLine)+"\n", out.String())
}

func TestLogWriter_MasksEveryLineOfMultiLineSecretWithOnlyShortLines(t *testing.T) {
	for name, lines := range map[string][]string{
		"two short lines": {"c7mF9xA", "j3qR2zB"},
		"recovery codes":  {"1234", "5678", "9012"},
	} {
		t.Run(name, func(t *testing.T) {
			w, out, ph := newLogWriter(t, declaredEnvs(strings.Join(lines, "\n")), "")

			writeLines(t, w, lines...)
			require.NoError(t, w.Close())

			var want strings.Builder
			for _, l := range lines {
				want.WriteString(ph(l) + "\n")
			}
			assert.Equal(t, want.String(), out.String())
		})
	}
}

func TestLogWriter_MasksSecretsWithoutTheirLineBreaks(t *testing.T) {
	for name, tc := range map[string]struct {
		secret, masked string
		lines          []string
		want           string
	}{
		"trailing CR":               {"abcdefghij\r", "abcdefghij", []string{"t=abcdefghij"}, "t=%s\n"},
		"short with LF, mid-line":   {"pass12\n", "pass12", []string{"P=pass12 U=x"}, "P=%s U=x\n"},
		"long with LF, keeps lines": {"my-long-password\n", "my-long-password", []string{"t=my-long-password", "next"}, "t=%s\nnext\n"},
		"short with leading LF":     {"\npass12", "pass12", []string{"P=", "pass12 U=x"}, "P=\n%s U=x\n"},
		"short with blank tail":     {"pass12\n \n", "pass12", []string{"P=pass12"}, "P=%s\n"},
	} {
		t.Run(name, func(t *testing.T) {
			w, out, ph := newLogWriter(t, declaredEnvs(tc.secret), "")

			writeLines(t, w, tc.lines...)
			require.NoError(t, w.Close())

			assert.Equal(t, fmt.Sprintf(tc.want, ph(tc.masked)), out.String())
		})
	}
}

func TestLogWriter_MasksShortSingleLineSecretAndToken(t *testing.T) {
	w, out, ph := newLogWriter(t, declaredEnvs("abc"), "tok")

	writeLines(t, w, "xabcx tok")
	require.NoError(t, w.Close())

	assert.Equal(t, "x"+ph("abc")+"x "+ph("tok")+"\n", out.String())
}

func TestLogWriter_SkipsWhitespaceOnlySecrets(t *testing.T) {
	w, out, _ := newLogWriter(t, map[string]string{"BITRISE_SECRET_ENV_KEY_LIST": "BLANK,NL", "BLANK": " ", "NL": "\n"}, "")

	writeLines(t, w, "a b")
	require.NoError(t, w.Close())

	assert.Equal(t, "a b\n", out.String())
}

func TestLogWriter_HoldsPartialLineUntilNewlineOrClose(t *testing.T) {
	w, out, ph := newLogWriter(t, rawEnvs(), cliToken)

	_, err := io.WriteString(w, "first "+declared[:4])
	require.NoError(t, err)
	assert.Empty(t, out.String())

	_, err = io.WriteString(w, declared[4:]+"\nsecond "+cliToken)
	require.NoError(t, err)
	assert.Equal(t, "first "+ph(declared)+"\n", out.String())
	assert.False(t, out.closed)

	require.NoError(t, w.Close())
	assert.Equal(t, "first "+ph(declared)+"\nsecond "+ph(cliToken), out.String())
	assert.True(t, out.closed)
}

func TestLogWriter_ConcurrentWriters(t *testing.T) {
	w, out, ph := newLogWriter(t, rawEnvs(), cliToken)

	const writers, lines = 8, 200
	var wg sync.WaitGroup
	for i := range writers {
		wg.Go(func() {
			for j := range lines {
				_, _ = fmt.Fprintf(w, "writer %d line %d %s\n", i, j, declared)
			}
		})
	}
	wg.Wait()
	require.NoError(t, w.Close())

	got := out.String()
	assert.NotContains(t, got, declared)
	assert.Equal(t, writers*lines, strings.Count(got, " "+ph(declared)+"\n"))
}

func TestNewLogSession_FailsWhenRedactorUnavailable(t *testing.T) {
	buildErr := errors.New("no signatures")
	redaction.SetSharedRedactorForTest(t, func() (*redactor.Redactor, error) { return nil, buildErr })

	_, err := redaction.NewLogSession(rawEnvs(), cliToken)

	require.ErrorIs(t, err, buildErr)
}

func TestLogWriter_DropsRestOfLogWhenRedactionPanics(t *testing.T) {
	stderr := captureStderr(t)
	out := &closeRecorder{}
	w := redaction.PanickingLogSessionForTest().LineWriter(out)

	assert.NotPanics(t, func() { writeLines(t, w, "SECRET="+declared, "second", "third") })
	require.NoError(t, w.Close())

	assert.Empty(t, out.String())
	assert.True(t, out.closed)
	assert.Equal(t, 1, strings.Count(stderr(), "Secret redaction failed"))
}

type failingWriter struct {
	writes int
	closed bool
}

func (f *failingWriter) Write([]byte) (int, error) {
	f.writes++

	return 0, errors.New("no space left on device")
}

func (f *failingWriter) Close() error {
	f.closed = true

	return nil
}

func TestLogWriter_DropsRestOfLogWhenWriteFails(t *testing.T) {
	stderr := captureStderr(t)
	out := &failingWriter{}
	s, err := redaction.NewLogSession(rawEnvs(), cliToken)
	require.NoError(t, err)
	w := s.LineWriter(out)

	writeLines(t, w, "SECRET="+declared, "second", "third")
	require.NoError(t, w.Close())

	assert.Equal(t, 1, out.writes)
	assert.True(t, out.closed)
	got := stderr()
	assert.Equal(t, 1, strings.Count(got, "Writing the log file failed"))
	assert.NotContains(t, got, declared)
}

func TestLogWriter_SwallowsWritesAfterClose(t *testing.T) {
	stderr := captureStderr(t)
	path := filepath.Join(t.TempDir(), "log")
	f, err := os.Create(path)
	require.NoError(t, err)
	s, err := redaction.NewLogSession(rawEnvs(), cliToken)
	require.NoError(t, err)
	w := s.LineWriter(f)

	writeLines(t, w, "first")
	require.NoError(t, w.Close())
	n, err := io.WriteString(w, "late\n")

	require.NoError(t, err)
	assert.Equal(t, len("late\n"), n)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "first\n", string(got))
	assert.Empty(t, stderr())
}

func captureStderr(t *testing.T) func() string {
	t.Helper()

	r, w, err := os.Pipe()
	require.NoError(t, err)
	orig := os.Stderr
	os.Stderr = w
	t.Cleanup(func() {
		os.Stderr = orig
		_ = r.Close()
	})

	return func() string {
		os.Stderr = orig
		require.NoError(t, w.Close())
		b, err := io.ReadAll(r)
		require.NoError(t, err)

		return string(b)
	}
}
