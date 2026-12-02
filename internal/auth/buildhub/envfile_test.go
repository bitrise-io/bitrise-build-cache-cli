//go:build unit

package buildhub

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
		{"env token with file URL", ptr(auth.EnvVMTokenURL + "=" + rdeURL + "\n"), map[string]string{auth.EnvVMToken: "env"}, "", "", ""},
		{"half-set Build Hub env pair", &filePair, map[string]string{auth.EnvBuildHubVMToken: "env"}, fileEnv, "file", rdeURL},
		{"over the size cap", ptr(filePair + "#" + strings.Repeat("x", vmEnvFileMaxSize)), nil, "", "", ""},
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

func writeVMEnvFile(t *testing.T, home, token string) {
	t.Helper()
	content := auth.EnvVMToken + "=" + token + "\n" + auth.EnvVMTokenURL + "=" + rdeURL + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(home, vmEnvFileName), []byte(content), 0o600))
}

func TestFromEnv_VMEnvFileNeedsAHome(t *testing.T) {
	t.Chdir(t.TempDir())
	writeVMEnvFile(t, ".", "file")

	_, ok := FromEnv(map[string]string{})
	assert.False(t, ok)
}

// A long-lived process must not be stuck with what its first read saw.
func TestFromEnv_VMEnvFileIsReReadWhenItChanges(t *testing.T) {
	home := t.TempDir()
	envs := map[string]string{"HOME": home}

	_, ok := FromEnv(envs)
	require.False(t, ok)

	writeVMEnvFile(t, home, "first")
	c, ok := FromEnv(envs)
	require.True(t, ok, "a file that appears after the first read is picked up")
	assert.Equal(t, "first", c.vmToken)

	writeVMEnvFile(t, home, "second-boot")
	c, ok = FromEnv(envs)
	require.True(t, ok)
	assert.Equal(t, "second-boot", c.vmToken)

	// Same size, so only the mtime tells the rewrite apart.
	writeVMEnvFile(t, home, "third--boot")
	later := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(filepath.Join(home, vmEnvFileName), later, later))
	c, ok = FromEnv(envs)
	require.True(t, ok)
	assert.Equal(t, "third--boot", c.vmToken)
}

func ptr(s string) *string { return &s }
