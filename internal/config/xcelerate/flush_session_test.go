//go:build unit

package xcelerate

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/proto/llvm/session"
)

type fakeFlushClient struct {
	resp *session.FlushSessionResponse
	err  error

	gotReq      *session.FlushSessionRequest
	gotDeadline time.Duration
}

func (f *fakeFlushClient) FlushSession(ctx context.Context, req *session.FlushSessionRequest, _ ...grpc.CallOption) (*session.FlushSessionResponse, error) {
	f.gotReq = req
	if d, ok := ctx.Deadline(); ok {
		f.gotDeadline = time.Until(d)
	}

	return f.resp, f.err
}

func TestPrintEmittedURLs_PrintsOneLinePerID(t *testing.T) {
	buf := &bytes.Buffer{}
	client := &fakeFlushClient{resp: &session.FlushSessionResponse{EmittedInvocationIds: []string{"id-a", "id-b"}}}

	require.NoError(t, printEmittedURLs(context.Background(), nullLogger{}, buf, client))

	out := buf.String()
	assert.Equal(t, 2, strings.Count(out, "Invocation saved. Visit"))
	assert.Contains(t, out, "https://app.bitrise.io/build-cache/invocations/xcode/id-a")
	assert.Contains(t, out, "https://app.bitrise.io/build-cache/invocations/xcode/id-b")
}

func TestPrintEmittedURLs_EmptyResponseFallsBackToNoPendingMessage(t *testing.T) {
	// Zero-ID sweep must match the proxy-missing branch's confirmation line.
	buf := &bytes.Buffer{}
	client := &fakeFlushClient{resp: &session.FlushSessionResponse{}}

	require.NoError(t, printEmittedURLs(context.Background(), nullLogger{}, buf, client))

	assert.Equal(t, "No pending invocations to flush.\n", buf.String())
}

func TestPrintEmittedURLs_WrapperlessActiveSuppressesNoPendingMessage(t *testing.T) {
	buf := &bytes.Buffer{}
	client := &fakeFlushClient{resp: &session.FlushSessionResponse{WrapperlessPipelineActive: true}}

	require.NoError(t, printEmittedURLs(context.Background(), nullLogger{}, buf, client))

	assert.Empty(t, buf.String())
}

func TestPrintEmittedURLs_RPCErrorExitsZero(t *testing.T) {
	buf := &bytes.Buffer{}
	client := &fakeFlushClient{err: errors.New("boom")}

	require.NoError(t, printEmittedURLs(context.Background(), nullLogger{}, buf, client))

	assert.Empty(t, buf.String())
}

func TestFlushParent_SendsParentWithinTimeout(t *testing.T) {
	client := &fakeFlushClient{resp: &session.FlushSessionResponse{}}

	flushParent(context.Background(), nullLogger{}, client, "rn-inv", 10*time.Second)

	require.NotNil(t, client.gotReq)
	assert.Equal(t, "rn-inv", client.gotReq.GetParentInvocationId())
	assert.InDelta(t, float64(10*time.Second), float64(client.gotDeadline), float64(time.Second))
}

func TestFlushParent_RPCErrorIsSwallowed(t *testing.T) {
	client := &fakeFlushClient{err: errors.New("unavailable")}

	assert.NotPanics(t, func() {
		flushParent(context.Background(), nullLogger{}, client, "rn-inv", time.Second)
	})
}
