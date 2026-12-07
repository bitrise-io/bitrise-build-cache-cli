//go:build unit

package redaction_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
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

func newLogWriter(t *testing.T, envs map[string]string, token string) (io.WriteCloser, *closeRecorder) {
	t.Helper()

	s, err := redaction.NewLogSession(workspaceID, envs, token)
	require.NoError(t, err)
	out := &closeRecorder{}

	return s.LineWriter(out), out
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

func TestLogWriter_MasksMultiLineSecretInterleavedWithOtherOutput(t *testing.T) {
	const begin, body, end = "-----BEGIN PRIVATE KEY-----", "MIIEvQIBADANBgkqhkiG9w0BAQEFAASC", "-----END PRIVATE KEY-----"
	w, out := newLogWriter(t, declaredEnvs(begin+"\n"+body+"\n"+end), "")

	writeLines(t, w, "key: "+begin, "warning: unrelated", body, end, `"key":"`+begin+`\n`+body+`\n`+end+`"`)
	require.NoError(t, w.Close())

	escaped := begin + `\n` + body + `\n` + end
	assert.Equal(t, "key: "+ph(t, begin)+"\nwarning: unrelated\n"+ph(t, body)+"\n"+ph(t, end)+"\n"+`"key":"`+ph(t, escaped)+`"`+"\n", out.String())
}

func TestLogWriter_MasksCRLFMultiLineSecretPrintedWithLF(t *testing.T) {
	const first, second = "first-secret-line", "second-secret-line"
	w, out := newLogWriter(t, declaredEnvs(first+"\r\n"+second+"\r\n"), "")

	writeLines(t, w, first, second)
	require.NoError(t, w.Close())

	assert.Equal(t, ph(t, first)+"\n"+ph(t, second)+"\n", out.String())
}

func TestLogWriter_LeavesShortLinesOfMultiLineSecret(t *testing.T) {
	const keyLine = `  "api_key": "abcd1234efgh",`
	w, out := newLogWriter(t, declaredEnvs("{\n"+keyLine+"\n  \"n\": 1\n}"), "")

	writeLines(t, w, "{", keyLine, `  "n": 1`, "}")
	require.NoError(t, w.Close())

	assert.Equal(t, "{\n"+ph(t, keyLine)+"\n  \"n\": 1\n}\n", out.String())
}

func TestLogWriter_MasksShortSingleLineSecretAndToken(t *testing.T) {
	w, out := newLogWriter(t, declaredEnvs("abc"), "tok")

	writeLines(t, w, "xabcx tok")
	require.NoError(t, w.Close())

	assert.Equal(t, "x"+ph(t, "abc")+"x "+ph(t, "tok")+"\n", out.String())
}

func TestLogWriter_SkipsWhitespaceOnlySecrets(t *testing.T) {
	w, out := newLogWriter(t, map[string]string{"BITRISE_SECRET_ENV_KEY_LIST": "BLANK,NL", "BLANK": " ", "NL": "\n"}, "")

	writeLines(t, w, "a b")
	require.NoError(t, w.Close())

	assert.Equal(t, "a b\n", out.String())
}

func TestLogWriter_HoldsPartialLineUntilNewlineOrClose(t *testing.T) {
	w, out := newLogWriter(t, rawEnvs(), cliToken)

	_, err := io.WriteString(w, "first "+declared[:4])
	require.NoError(t, err)
	assert.Empty(t, out.String())

	_, err = io.WriteString(w, declared[4:]+"\nsecond "+cliToken)
	require.NoError(t, err)
	assert.Equal(t, "first "+ph(t, declared)+"\n", out.String())
	assert.False(t, out.closed)

	require.NoError(t, w.Close())
	assert.Equal(t, "first "+ph(t, declared)+"\nsecond "+ph(t, cliToken), out.String())
	assert.True(t, out.closed)
}

func TestLogWriter_ConcurrentWriters(t *testing.T) {
	w, out := newLogWriter(t, rawEnvs(), cliToken)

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
	assert.Equal(t, writers*lines, strings.Count(got, " "+ph(t, declared)+"\n"))
}

func TestNewLogSession_FailsWhenRedactorUnavailable(t *testing.T) {
	buildErr := errors.New("no signatures")
	redaction.SetSharedRedactorForTest(t, func() (*redactor.Redactor, error) { return nil, buildErr })

	_, err := redaction.NewLogSession(workspaceID, rawEnvs(), cliToken)

	require.ErrorIs(t, err, buildErr)
}

func TestLogWriter_FailsClosedWhenRedactionPanics(t *testing.T) {
	out := &closeRecorder{}
	w := redaction.PanickingSessionForTest().LineWriter(out)

	assert.NotPanics(t, func() { writeLines(t, w, "SECRET="+declared) })
	require.NoError(t, w.Close())

	assert.Empty(t, out.String())
}
