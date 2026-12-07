//go:build unit

package redaction_test

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/bitrise-io/redactor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/redaction"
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

func placeholder(t *testing.T, value string) string {
	t.Helper()

	cfg, err := redactor.DefaultConfig()
	require.NoError(t, err)
	r, err := redactor.New(cfg)
	require.NoError(t, err)

	return r.NewSession(redactor.WithKey(workspaceID)).Placeholder(value)
}

func TestSession_ValuesMasksDeclaredSecretsWithWorkspaceKeyedPlaceholders(t *testing.T) {
	s := redaction.NewSession(workspaceID, rawEnvs(), cliToken)
	require.NoError(t, s.Err())

	got := s.Values("xcodebuild SECRET=" + declared + " TOKEN=" + cliToken)

	assert.Equal(t, "xcodebuild SECRET="+placeholder(t, declared)+" TOKEN="+placeholder(t, cliToken), got)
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

	assert.Equal(t, placeholder(t, declared), got["DEPLOY_SECRET"])
	assert.Equal(t, placeholder(t, cliToken), got["BITRISE_BUILD_CACHE_AUTH_TOKEN"])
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

	var out bytes.Buffer
	w := redaction.NewLineWriter(s, nopCloser{&out})
	_, err := w.Write([]byte("SECRET=" + declared + "\n"))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	assert.Empty(t, out.String())
}

type nopCloser struct{ *bytes.Buffer }

func (nopCloser) Close() error { return nil }

type closeRecorder struct {
	bytes.Buffer

	closed bool
}

func (c *closeRecorder) Close() error {
	c.closed = true

	return nil
}

func TestLineWriter_RedactsSecretSplitAcrossWrites(t *testing.T) {
	s := redaction.NewSession(workspaceID, rawEnvs(), cliToken)
	out := &closeRecorder{}
	w := redaction.NewLineWriter(s, out)

	half := len(declared) / 2
	_, err := w.Write([]byte("first line\nSECRET=" + declared[:half]))
	require.NoError(t, err)
	assert.Equal(t, "first line\n", out.String(), "a partial line must be held back")

	_, err = w.Write([]byte(declared[half:] + " done\ntail " + declared))
	require.NoError(t, err)
	require.NoError(t, w.Close())

	ph := placeholder(t, declared)
	assert.Equal(t, "first line\nSECRET="+ph+" done\ntail "+ph, out.String())
	assert.True(t, out.closed)
}

func TestLineWriter_ConcurrentWriters(t *testing.T) {
	s := redaction.NewSession(workspaceID, rawEnvs(), cliToken)
	out := &closeRecorder{}
	w := redaction.NewLineWriter(s, out)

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
	assert.Equal(t, writers*lines, strings.Count(got, placeholder(t, declared)+"\n"))
}

func BenchmarkLineWriter(b *testing.B) {
	s := redaction.NewSession(workspaceID, rawEnvs(), cliToken)
	line := []byte("CompileSwift normal arm64 /Users/vagrant/git/App/Sources/Feature/View.swift (in target 'App' from project 'App')\n")

	b.ReportAllocs()
	for b.Loop() {
		w := redaction.NewLineWriter(s, nopCloser{&bytes.Buffer{}})
		for range 100_000 {
			_, _ = w.Write(line)
		}
		_ = w.Close()
	}
}
