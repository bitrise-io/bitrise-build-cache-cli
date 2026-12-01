//go:build unit

package proxy

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/wrapperless"
)

func TestPeerParentInvocationID_ReadsXcodebuildAncestorEnv(t *testing.T) {
	entries := []AncestryEntry{
		{PID: 42, Name: "swift-frontend"},
		{PID: 41, Name: "SWBBuildService"},
		{PID: 100, Name: "xcodebuild"},
		{PID: 7, Name: "bash"},
	}
	resolve := func(_ context.Context, pid int) ([]string, error) {
		require.Equal(t, 100, pid, "env must come from the xcodebuild ancestor")

		return []string{"HOME=/Users/me", "BITRISE_INVOCATION_ID=parent-1", "PATH=/bin"}, nil
	}

	assert.Equal(t, "parent-1", peerParentInvocationIDCtx(context.Background(), entries, resolve))
}

func TestPeerParentInvocationID_SkipsHiddenEnvUpward(t *testing.T) {
	entries := []AncestryEntry{
		{PID: 42, Name: "swift-frontend"},
		{PID: 100, Name: "xcodebuild"},
		{PID: 7, Name: "sh"},
		{PID: 6, Name: "node"},
		{PID: 5, Name: "bitrise-build-cache"},
	}
	envs := map[int][]string{
		42:  {"BITRISE_INVOCATION_ID=below-xcodebuild"},
		100: nil,
		7:   nil,
		6:   {"BITRISE_INVOCATION_ID=from-node"},
		5:   {"BITRISE_INVOCATION_ID=outer"},
	}
	resolve := func(_ context.Context, pid int) ([]string, error) { return envs[pid], nil }

	assert.Equal(t, "from-node", peerParentInvocationIDCtx(context.Background(), entries, resolve))
}

func TestPeerParentInvocationID_Empty(t *testing.T) {
	cases := map[string]struct {
		entries []AncestryEntry
		envs    map[int][]string
	}{
		"no xcodebuild ancestor": {
			entries: []AncestryEntry{{PID: 1, Name: "Xcode"}},
			envs:    map[int][]string{1: {"BITRISE_INVOCATION_ID=p"}},
		},
		"nearest readable env lacks the var": {
			entries: []AncestryEntry{{PID: 1, Name: "xcodebuild"}, {PID: 2, Name: "ruby"}, {PID: 3, Name: "outer"}},
			envs:    map[int][]string{2: {"HOME=/x"}, 3: {"BITRISE_INVOCATION_ID=outer"}},
		},
		"no readable env": {
			entries: []AncestryEntry{{PID: 1, Name: "xcodebuild"}, {PID: 2, Name: "sh"}},
			envs:    map[int][]string{},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resolve := func(_ context.Context, pid int) ([]string, error) {
				if env, ok := tc.envs[pid]; ok {
					return env, nil
				}

				return nil, errors.New("EPERM")
			}

			assert.Empty(t, peerParentInvocationIDCtx(context.Background(), tc.entries, resolve))
		})
	}
}

type recordingWrapperlessPipeline struct {
	parents []string
}

func (r *recordingWrapperlessPipeline) RegisterPeer(_ int, _ wrapperless.Ancestry, _ int64, parent string) {
	r.parents = append(r.parents, parent)
}

func TestRegisterWrapperlessPeer_ForwardsParent(t *testing.T) {
	pipeline := &recordingWrapperlessPipeline{}
	h := &sidecarStatsHandler{
		wrapperlessPipeline: pipeline,
		parentInvocationIDFromEntries: func(entries []AncestryEntry) string {
			return "parent-of-" + entries[0].Name
		},
	}

	h.registerWrapperlessPeer([]AncestryEntry{{PID: 100, Name: "xcodebuild", StartTimeMS: 1}})

	assert.Equal(t, []string{"parent-of-xcodebuild"}, pipeline.parents)
}
