//go:build unit

package multiplatform_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/analytics/multiplatform"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/common"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/redaction/redactiontest"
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

	ph := redactiontest.Placeholder(t, "ws", declared)
	assert.Equal(t, "assemble-"+ph, inv.Command)
	assert.Equal(t, "./gradlew assembleRelease "+signingArg+" -Pkey="+ph+" --stacktrace", inv.FullCommand)
	assert.Equal(t, "https://example.com/"+ph+"/app.git", inv.RepositoryURL)
	assert.Equal(t, "upload to "+ph+" failed", inv.Error)
	assert.Equal(t, ph, inv.Envs["DEPLOY_SECRET"])
	assert.Equal(t, "feature/login", inv.Envs["BITRISE_GIT_BRANCH"])
	assert.Equal(t, declared, meta.Envs["DEPLOY_SECRET"])
}

func TestNewInvocation_MasksSecretPrintedWithoutTrailingLineBreak(t *testing.T) {
	meta := common.CacheConfigMetadata{Envs: map[string]string{"BITRISE_SECRET_ENV_KEY_LIST": "SECRET", "SECRET": "pass12\n"}}

	inv := multiplatform.NewInvocation(multiplatform.InvocationRunStats{FullCommand: "./gradlew assembleRelease -Pkey=pass12"}, auth.Credential{WorkspaceID: "ws"}, meta)

	assert.Equal(t, "./gradlew assembleRelease -Pkey="+redactiontest.Placeholder(t, "ws", "pass12"), inv.FullCommand)
}
