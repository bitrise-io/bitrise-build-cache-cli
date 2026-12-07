//go:build unit

package multiplatform_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/bitrise-io/redactor"
	"github.com/stretchr/testify/assert"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/analytics/multiplatform"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/common"
)

func TestNewInvocation_MasksDeclaredSecretsInFreeTextFields(t *testing.T) {
	const declared = "decl4red-s3cret-value"
	const signingArg = "-Pandroid.injected.signing.store.password=pw123"
	meta := common.CacheConfigMetadata{
		Envs: map[string]string{
			"BITRISE_SECRET_ENV_KEY_LIST": "DEPLOY_SECRET",
			"DEPLOY_SECRET":               declared,
			"BITRISE_GIT_BRANCH":          "feature/login",
		},
		GitMetadata: common.GitMetadata{RepoURL: "https://example.com/" + declared + "/app.git"},
	}

	inv := multiplatform.NewInvocation(multiplatform.InvocationRunStats{
		Command:     "assemble-" + declared,
		FullCommand: "./gradlew assembleRelease " + signingArg + " -Pkey=" + declared + " --stacktrace",
		Error:       errors.New("upload to " + declared + " failed"),
	}, auth.Credential{WorkspaceID: "ws", Token: "bitpat_cli-token-value"}, meta)

	for name, field := range map[string]string{
		"command": inv.Command, "fullCommand": inv.FullCommand, "repositoryUrl": inv.RepositoryURL, "error": inv.Error,
	} {
		assert.NotContains(t, field, declared, name)
		assert.Contains(t, field, redactor.RedactedMarker, name)
	}
	assert.True(t, strings.HasPrefix(inv.FullCommand, "./gradlew assembleRelease "+signingArg+" -Pkey="))
	assert.True(t, strings.HasSuffix(inv.FullCommand, " --stacktrace"))
	assert.Equal(t, "feature/login", inv.Envs["BITRISE_GIT_BRANCH"])
	assert.Equal(t, declared, meta.Envs["DEPLOY_SECRET"])
}
