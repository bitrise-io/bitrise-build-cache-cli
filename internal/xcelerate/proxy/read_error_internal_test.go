//go:build unit

package proxy

import (
	"context"
	"errors"
	"testing"
	"time"

	utilsMocks "github.com/bitrise-io/go-utils/v2/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestHandleReadError_ClientDisconnectsAreRateLimited(t *testing.T) {
	logger := &utilsMocks.Logger{}
	logger.On("TDebugf", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	logger.On("TWarnf", mock.Anything, mock.Anything, mock.Anything).Return()
	p := &Proxy{logger: logger}
	rec := &recorder{global: newSessionState()}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	disconnect := func() {
		p.handleReadError(ctx, rec, opLoad, "key", status.Error(codes.Canceled, "context canceled"))
	}

	for range 10 {
		disconnect()
	}

	logger.AssertNumberOfCalls(t, "TWarnf", 1)
	logger.AssertNumberOfCalls(t, "TDebugf", 10)
	assert.Zero(t, rec.global.getStats().errors)
	assert.Empty(t, rec.global.getStats().firstError)
	assert.LessOrEqual(t, p.lastDisconnectLog.Load(), time.Now().UnixNano())

	p.lastDisconnectLog.Store(time.Now().Add(-disconnectLogInterval).UnixNano())
	disconnect()

	logger.AssertNumberOfCalls(t, "TWarnf", 2)
}

func TestHandleReadError_LiveClientKeepsTheErrorLine(t *testing.T) {
	cases := map[cacheOp]string{
		opGet:      "Get error: %s",
		opLoad:     "Load error: %s",
		opGetValue: "GetValue error: %s",
	}

	for op, wantFormat := range cases {
		t.Run(string(op), func(t *testing.T) {
			logger := &utilsMocks.Logger{}
			logger.On("TErrorf", mock.Anything, mock.Anything).Return()
			p := &Proxy{logger: logger}
			rec := &recorder{global: newSessionState()}
			err := errors.New("failed to download data: boom")

			p.handleReadError(context.Background(), rec, op, "key", err)

			logger.AssertCalled(t, "TErrorf", wantFormat, err)
			assert.Equal(t, int64(1), rec.global.getStats().errors)
		})
	}
}
