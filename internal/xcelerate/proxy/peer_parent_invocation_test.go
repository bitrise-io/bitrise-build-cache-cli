//go:build unit

package proxy

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/invocationparent"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildidentity"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/wrapperless"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/proto/llvm/session"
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

	assert.Equal(t, "parent-1", peerParentInvocationIDCtx(context.Background(), entries, nil, resolve))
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

	assert.Equal(t, "from-node", peerParentInvocationIDCtx(context.Background(), entries, nil, resolve))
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

			assert.Empty(t, peerParentInvocationIDCtx(context.Background(), tc.entries, nil, resolve))
		})
	}
}

type registration struct {
	pid   int
	start int64
}

func registeredParents(m map[registration]string) InvocationParentLookup {
	return func(pid int, start int64) (string, bool) {
		id, ok := m[registration{pid, start}]

		return id, ok
	}
}

func TestPeerParentInvocationID_Registered(t *testing.T) {
	envs := map[int][]string{
		6: {"BITRISE_INVOCATION_ID=from-node-env"},
		5: {"BITRISE_INVOCATION_ID=outer-env"},
		3: {"HOME=/x"},
	}
	resolve := func(_ context.Context, pid int) ([]string, error) { return envs[pid], nil }

	cases := map[string]struct {
		entries    []AncestryEntry
		registered map[registration]string
		want       string
	}{
		"registered ancestor beats the env walk": {
			entries: []AncestryEntry{
				{PID: 100, Name: "xcodebuild", StartTimeMS: 10},
				{PID: 6, Name: "node", StartTimeMS: 9},
				{PID: 3, Name: "bitrise-build-cache", StartTimeMS: 8},
			},
			registered: map[registration]string{{3, 8}: "rn-inv"},
			want:       "rn-inv",
		},
		"runner execs xcodebuild directly": {
			entries: []AncestryEntry{
				{PID: 100, Name: "xcodebuild", StartTimeMS: 10},
				{PID: 3, Name: "bitrise-build-cache", StartTimeMS: 8},
				{PID: 5, Name: "bitrise-build-cache", StartTimeMS: 7},
			},
			registered: map[registration]string{{3, 8}: "inner"},
			want:       "inner",
		},
		"nested registrations: nearest wins": {
			entries: []AncestryEntry{
				{PID: 100, Name: "xcodebuild", StartTimeMS: 10},
				{PID: 3, Name: "bitrise-build-cache", StartTimeMS: 8},
				{PID: 6, Name: "node", StartTimeMS: 7},
				{PID: 2, Name: "bitrise-build-cache", StartTimeMS: 6},
			},
			registered: map[registration]string{{2, 6}: "outer", {3, 8}: "inner"},
			want:       "inner",
		},
		"reused PID falls back to the env walk": {
			entries: []AncestryEntry{
				{PID: 100, Name: "xcodebuild", StartTimeMS: 10},
				{PID: 6, Name: "node", StartTimeMS: 9},
				{PID: 3, Name: "bitrise-build-cache", StartTimeMS: 8},
			},
			registered: map[registration]string{{3, 1}: "dead-holder"},
			want:       "from-node-env",
		},
		"no registration and hidden env": {
			entries: []AncestryEntry{
				{PID: 100, Name: "xcodebuild", StartTimeMS: 10},
				{PID: 7, Name: "sh", StartTimeMS: 9},
			},
			registered: map[registration]string{},
			want:       "",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := peerParentInvocationIDCtx(context.Background(), tc.entries, registeredParents(tc.registered), resolve)

			assert.Equal(t, tc.want, got)
		})
	}
}

func TestPeerParentInvocationID_RealRegistry(t *testing.T) {
	registry := invocationparent.New(t.TempDir())
	release, err := registry.Register("rn-inv")
	require.NoError(t, err)
	t.Cleanup(release)

	self := buildidentity.WalkAncestryForPID(os.Getpid())
	require.NotEmpty(t, self)
	entries := append([]AncestryEntry{{PID: 100, Name: "xcodebuild", StartTimeMS: 10}}, self...)
	hidden := func(context.Context, int) ([]string, error) { return nil, nil }

	assert.Equal(t, "rn-inv", peerParentInvocationIDCtx(context.Background(), entries, registry.Lookup, hidden))
}

func TestInstallSidecar_WiresInvocationParents(t *testing.T) {
	p := &Proxy{}
	p.installSidecar(SidecarOptions{
		Dir:               t.TempDir(),
		InvocationParents: registeredParents(map[registration]string{{3, 8}: "rn-inv"}),
	})
	t.Cleanup(func() { p.perConnFlushTimer.Stop() })

	entries := []AncestryEntry{{PID: 3, Name: "bitrise-build-cache", StartTimeMS: 8}}

	assert.Equal(t, "rn-inv", p.sidecarStats.parentInvocationIDFromEntries(entries))
}

type recordingWrapperlessPipeline struct {
	parents []string
	flushed []string
}

func (r *recordingWrapperlessPipeline) RegisterPeer(_ int, _ wrapperless.Ancestry, _ int64, parent string) {
	r.parents = append(r.parents, parent)
}

func (r *recordingWrapperlessPipeline) FlushParent(_ context.Context, parent string) bool {
	r.flushed = append(r.flushed, parent)

	return true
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

func TestRegisterWrapperlessPeer_WrapperSessionLeavesBucketParentless(t *testing.T) {
	pipeline := &recordingWrapperlessPipeline{}
	h := &sidecarStatsHandler{
		wrapperlessPipeline:           pipeline,
		wrapperSessionActive:          func() bool { return true },
		parentInvocationIDFromEntries: func([]AncestryEntry) string { return "rn-inv" },
	}

	h.registerWrapperlessPeer([]AncestryEntry{{PID: 100, Name: "xcodebuild", StartTimeMS: 1}})

	assert.Equal(t, []string{""}, pipeline.parents)
}

type sessionOnlyClient struct{ Client }

func (sessionOnlyClient) ChangeSession(string, string, string, string) {}
func (sessionOnlyClient) SetLogger(log.Logger)                         {}

func TestRegisterWrapperlessPeer_ParentLookupResumesAfterWrapperSessionEnds(t *testing.T) {
	cases := map[string]func(t *testing.T, p *Proxy){
		"EndSession": func(t *testing.T, p *Proxy) {
			_, err := p.EndSession(context.Background(), &session.EndSessionRequest{InvocationId: "wrapped"})
			require.NoError(t, err)
		},
		"inactivity": func(t *testing.T, p *Proxy) {
			p.touchSession()
			require.Eventually(t, func() bool { return !p.wrapperSessionActive() }, time.Second, 5*time.Millisecond)
		},
	}

	for name, endWrapperSession := range cases {
		t.Run(name, func(t *testing.T) {
			logger := log.NewLogger()
			p := NewProxyWithOptions(sessionOnlyClient{}, false, logger,
				func(string) (log.Logger, error) { return logger, nil }, nil, SidecarOptions{Dir: t.TempDir()})
			t.Cleanup(func() { p.perConnFlushTimer.Stop() })
			p.InactivityTimeout = 20 * time.Millisecond
			pipeline := &recordingWrapperlessPipeline{}
			p.SetWrapperlessPipeline(pipeline)
			p.sidecarStats.parentInvocationIDFromEntries = func([]AncestryEntry) string { return "rn-inv" }
			entries := []AncestryEntry{{PID: 100, Name: "xcodebuild", StartTimeMS: 1}}

			_, err := p.SetSession(context.Background(), &session.SetSessionRequest{InvocationId: "wrapped"})
			require.NoError(t, err)
			p.sidecarStats.registerWrapperlessPeer(entries)

			endWrapperSession(t, p)
			p.sidecarStats.registerWrapperlessPeer(entries)

			assert.Equal(t, []string{"", "rn-inv"}, pipeline.parents)
		})
	}
}

func TestFlushSession_ParentRequestFlushesPipelineNotHook(t *testing.T) {
	p := &Proxy{}
	p.installSidecar(SidecarOptions{Dir: t.TempDir()})
	t.Cleanup(func() { p.perConnFlushTimer.Stop() })
	pipeline := &recordingWrapperlessPipeline{}
	p.SetWrapperlessPipeline(pipeline)
	hookCalled := false
	p.FlushHook = func(_ context.Context) []string {
		hookCalled = true

		return []string{"swept"}
	}

	resp, err := p.FlushSession(context.Background(), &session.FlushSessionRequest{ParentInvocationId: "rn-inv"})
	require.NoError(t, err)

	assert.Equal(t, []string{"rn-inv"}, pipeline.flushed)
	assert.False(t, hookCalled)
	assert.True(t, resp.GetWrapperlessPipelineActive())
	assert.Empty(t, resp.GetEmittedInvocationIds())
}

func TestFlushSession_ParentRequestWithoutPipelineSkipsHook(t *testing.T) {
	p := &Proxy{}
	hookCalled := false
	p.FlushHook = func(_ context.Context) []string {
		hookCalled = true

		return nil
	}

	resp, err := p.FlushSession(context.Background(), &session.FlushSessionRequest{ParentInvocationId: "rn-inv"})
	require.NoError(t, err)

	assert.False(t, hookCalled)
	assert.False(t, resp.GetWrapperlessPipelineActive())
}
