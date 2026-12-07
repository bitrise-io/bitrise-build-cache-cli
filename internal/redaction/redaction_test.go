//go:build unit

package redaction_test

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/bitrise-io/go-utils/v2/redactwriter"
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

	ph := func(v string) string { return redactiontest.Placeholder(t, workspaceID, v) }
	assert.Equal(t, "xcodebuild SECRET="+ph(declared)+" TOKEN="+ph(cliToken), got)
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

	assert.Equal(t, redactiontest.Placeholder(t, workspaceID, declared), got["DEPLOY_SECRET"])
	assert.Equal(t, redactiontest.Placeholder(t, workspaceID, cliToken), got["BITRISE_BUILD_CACHE_AUTH_TOKEN"])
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

func TestLogWriter_MasksMultiLineSecretWrittenLineByLine(t *testing.T) {
	const first, second = "-----BEGIN PRIVATE KEY-----", "MIIEvQIBADANBgkqhkiG9w0BAQEFAASC"
	envs := map[string]string{"BITRISE_SECRET_ENV_KEY_LIST": "SIGNING_KEY", "SIGNING_KEY": first + "\n" + second}
	out := &closeRecorder{}
	w := redaction.NewLogWriter(envs, cliToken, out)

	_, err := fmt.Fprintf(w, "key: %s\n", first)
	require.NoError(t, err)
	_, err = fmt.Fprintf(w, "%s token=%s\n", second, cliToken)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	assert.NotContains(t, out.String(), first)
	assert.NotContains(t, out.String(), second)
	assert.NotContains(t, out.String(), cliToken)
	assert.True(t, out.closed)
}

func TestLogWriter_CloseFlushesHeldLine(t *testing.T) {
	const first, second = "-----BEGIN PRIVATE KEY-----", "MIIEvQIBADANBgkqhkiG9w0BAQEFAASC"
	envs := map[string]string{"BITRISE_SECRET_ENV_KEY_LIST": "SIGNING_KEY", "SIGNING_KEY": first + "\n" + second}
	out := &closeRecorder{}
	w := redaction.NewLogWriter(envs, cliToken, out)

	_, _ = fmt.Fprintf(w, "key: %s\n", first)
	_, _ = fmt.Fprintf(w, "%s token=%s\n", second, cliToken)
	_, _ = fmt.Fprintf(w, "next: %s\n", first) // partial match: held until Close
	require.NoError(t, w.Close())

	r := redactwriter.RedactStr
	assert.Equal(t, "key: "+r+"\n"+r+" token="+r+"\nnext: "+first+"\n", out.String())
}

func TestLogWriter_ConcurrentWriters(t *testing.T) {
	out := &closeRecorder{}
	w := redaction.NewLogWriter(rawEnvs(), cliToken, out)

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
	assert.Equal(t, writers*lines, strings.Count(got, redactwriter.RedactStr+"\n"))
}
