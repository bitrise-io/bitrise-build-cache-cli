//go:build unit

package buildhub

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth"
)

// The VM env file is the last pair tried, under the same rules as the env pairs: both
// halves, a trusted URL, and no half taken from the environment.
func TestFromEnv_VMEnvFile(t *testing.T) {
	filePair := auth.EnvVMToken + "=file\n" + auth.EnvVMTokenURL + "=" + rdeURL + "\n"
	fileEnv := "~/" + vmEnvFileName

	for _, tc := range []struct {
		name      string
		file      *string
		envs      map[string]string
		wantEnv   string
		wantToken string
		wantURL   string
	}{
		{"no file", nil, nil, "", "", ""},
		{"file pair", &filePair, nil, fileEnv, "file", rdeURL},
		{"env pair wins", &filePair, map[string]string{auth.EnvVMToken: "env", auth.EnvVMTokenURL: bhURL}, auth.EnvVMToken, "env", bhURL},
		{"half-set env pair", &filePair, map[string]string{auth.EnvVMToken: "env"}, fileEnv, "file", rdeURL},
		{"other lines are skipped", ptr("# comment\n\nOTHER=1\n " + auth.EnvVMToken + " = file \r\n" + auth.EnvVMTokenURL + "=" + rdeURL), nil, fileEnv, "file", rdeURL},
		{"token alone", ptr(auth.EnvVMToken + "=file\n"), nil, "", "", ""},
		{"file token with env URL", ptr(auth.EnvVMToken + "=file\n"), map[string]string{auth.EnvVMTokenURL: rdeURL}, "", "", ""},
		{"untrusted URL", ptr(auth.EnvVMToken + "=file\n" + auth.EnvVMTokenURL + "=https://example.com/vm/tokens\n"), nil, "", "", ""},
		{"shell syntax is not parsed", ptr("export " + auth.EnvVMToken + "='file'\nexport " + auth.EnvVMTokenURL + "='" + rdeURL + "'\n"), nil, "", "", ""},
	} {
		home := t.TempDir()
		if tc.file != nil {
			require.NoError(t, os.WriteFile(filepath.Join(home, vmEnvFileName), []byte(*tc.file), 0o600))
		}
		envs := map[string]string{"HOME": home}
		for k, v := range tc.envs {
			envs[k] = v
		}

		c, ok := FromEnv(envs)
		assert.Equal(t, tc.wantEnv, TokenEnv(envs), tc.name)
		if !assert.Equal(t, tc.wantEnv != "", ok, tc.name) || !ok {
			continue
		}
		assert.Equal(t, tc.wantToken, c.vmToken, tc.name)
		assert.Equal(t, tc.wantURL, c.tokenURL, tc.name)
	}
}

func TestFromEnv_VMEnvFileNeedsAHome(t *testing.T) {
	_, ok := FromEnv(map[string]string{})
	assert.False(t, ok)
}

func ptr(s string) *string { return &s }
