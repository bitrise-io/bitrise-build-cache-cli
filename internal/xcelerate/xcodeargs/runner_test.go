//go:build unit

package xcodeargs_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/xcelerate"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/xcodeargs"
)

func TestDefaultRunner_Run_AddsEnvToXcodebuild(t *testing.T) {
	tmp := t.TempDir()
	fakeXcodebuild := filepath.Join(tmp, "xcodebuild")
	script := `#!/bin/sh
if [ "$1" = "-version" ]; then echo "Xcode 27.2"; echo "Build version 27C1"; exit 0; fi
printf '%s:%s' "$RUNNER_TEST_INHERITED" "$RUNNER_TEST_ADDED" > "$1"
`
	require.NoError(t, os.WriteFile(fakeXcodebuild, []byte(script), 0o755)) //nolint:gosec // test fixture
	t.Setenv("RUNNER_TEST_INHERITED", "kept")

	for _, tt := range []struct {
		name string
		env  []string
		want string
	}{
		{name: "env added", env: []string{"RUNNER_TEST_ADDED=/cas/plugin"}, want: "kept:/cas/plugin"},
		{name: "no env", want: "kept:"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out := filepath.Join(tmp, tt.name)
			runner := xcodeargs.NewRunner(mockLogger, xcelerate.Config{OriginalXcodebuildPath: fakeXcodebuild}, io.Discard)

			stats := runner.Run(context.Background(), []string{out}, tt.env)

			require.NoError(t, stats.Error)
			got, err := os.ReadFile(out) //nolint:gosec // test-controlled path
			require.NoError(t, err)
			assert.Equal(t, tt.want, string(got))
		})
	}
}
