//go:build unit

package reactnative

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildidentity"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/pkg/common/childstats"
)

func TestRunner_RecordsItselfAsParentBeforeTheCommandRuns(t *testing.T) {
	cases := map[string]struct {
		exitCode int
		err      error
	}{
		"success":        {0, nil},
		"command fails":  {2, errors.New("exit status 2")},
		"launch failure": {1, errors.New("failed to run: not found")},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			activateRNHome(t)

			self := buildidentity.WalkAncestryForPID(os.Getpid())
			require.NotEmpty(t, self)

			var seen childstats.ParentRecord
			var resolved string
			r := newTestRunner(RunnerParams{ExecFn: func([]string, string, ...string) (int, error) {
				data, err := os.ReadFile(childstats.ParentPath("rn-inv"))
				require.NoError(t, err)
				require.NoError(t, json.Unmarshal(data, &seen))
				resolved, _ = childstats.NewParentIndex().Lookup(self[0].PID, self[0].StartTimeMS)

				return tc.exitCode, tc.err
			}})

			exitCode, err := r.Run(context.Background(), []string{"yarn", "ios"}, "rn-inv", []string{})

			assert.Equal(t, tc.exitCode, exitCode)
			assert.Equal(t, tc.err, err)
			assert.Equal(t, childstats.ParentRecord{PID: self[0].PID, StartTimeMS: self[0].StartTimeMS}, seen)
			assert.Equal(t, "rn-inv", resolved, "the proxy's ancestry walk resolves the record")
		})
	}
}

func TestRunner_NotActivatedRecordsNoParent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	r := newTestRunner(RunnerParams{ExecFn: func([]string, string, ...string) (int, error) {
		return 0, nil
	}})

	_, err := r.Run(context.Background(), []string{"yarn", "ios"}, "rn-inv", []string{})

	require.NoError(t, err)
	assert.NoDirExists(t, childstats.LedgerDir("rn-inv"))
}
