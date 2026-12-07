//go:build unit

package analytics_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/bitrise-io/redactor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/common"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/analytics"
)

func TestPutInvocation_SendsRedactedEnvsAndLogsNone(t *testing.T) {
	const secret = "s3cr3t-build-cache-token"
	bodies := make(chan []byte, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies <- body
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	var out bytes.Buffer
	c, err := analytics.NewClient(srv.URL, func() string { return "token" }, log.NewLogger(log.WithOutput(&out), log.WithDebugLog(true)))
	require.NoError(t, err)

	meta := common.CacheConfigMetadata{Envs: map[string]string{"BITRISE_BUILD_CACHE_AUTH_TOKEN": secret}}
	inv := analytics.NewInvocation(
		analytics.InvocationRunStats{InvocationID: "x", FullCommand: "xcodebuild TOKEN=" + secret},
		auth.Credential{WorkspaceID: "ws", Token: secret},
		meta,
	)
	require.NoError(t, c.PutInvocation(*inv))

	body := <-bodies
	assert.NotContains(t, string(body), secret)
	var sent analytics.Invocation
	require.NoError(t, json.Unmarshal(body, &sent))
	assert.True(t, strings.HasPrefix(sent.Envs["BITRISE_BUILD_CACHE_AUTH_TOKEN"], redactor.RedactedMarker))
	assert.Equal(t, "xcodebuild TOKEN="+sent.Envs["BITRISE_BUILD_CACHE_AUTH_TOKEN"], sent.FullCommand)
	assert.Equal(t, secret, meta.Envs["BITRISE_BUILD_CACHE_AUTH_TOKEN"], "the caller's envs must not be touched")
	// scripts/assert_cache_blob_stats.sh extracts the payload with grep -o '{"invocationId".*}'.
	assert.Contains(t, out.String(), `Payload: {"invocationId":"x"`)
	assert.NotContains(t, out.String(), secret)
}

func TestNewInvocation_MasksDeclaredSecretsInFreeTextFields(t *testing.T) {
	const declared = "decl4red-s3cret-value"
	meta := common.CacheConfigMetadata{
		Envs: map[string]string{
			"BITRISE_SECRET_ENV_KEY_LIST": "DEPLOY_SECRET",
			"DEPLOY_SECRET":               declared,
			"BITRISE_GIT_BRANCH":          "feature/login",
		},
		GitMetadata: common.GitMetadata{RepoURL: "https://example.com/" + declared + "/app.git"},
	}

	inv := analytics.NewInvocation(analytics.InvocationRunStats{
		Command:     "build-" + declared,
		FullCommand: "xcodebuild -scheme App CANARY=" + declared + " build",
		Error:       errors.New("exit " + declared),
	}, auth.Credential{WorkspaceID: "ws", Token: "bitpat_cli-token-value"}, meta)

	for name, field := range map[string]string{
		"command": inv.Command, "fullCommand": inv.FullCommand, "repositoryUrl": inv.RepositoryURL, "error": inv.Error,
	} {
		assert.NotContains(t, field, declared, name)
		assert.Contains(t, field, redactor.RedactedMarker, name)
	}
	assert.True(t, strings.HasPrefix(inv.FullCommand, "xcodebuild -scheme App CANARY="))
	assert.True(t, strings.HasSuffix(inv.FullCommand, " build"))
	assert.Equal(t, "feature/login", inv.Envs["BITRISE_GIT_BRANCH"])
	assert.Equal(t, declared, meta.Envs["DEPLOY_SECRET"])
}
