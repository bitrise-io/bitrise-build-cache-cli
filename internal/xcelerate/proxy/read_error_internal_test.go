//go:build unit

package proxy

import (
	"context"
	"errors"
	"testing"

	utilsMocks "github.com/bitrise-io/go-utils/v2/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestHandleReadError_ClientDisconnectsAreRateLimited(t *testing.T) {
	logger := &utilsMocks.Logger{}
	logger.On("TWarnf", mock.Anything, mock.Anything, mock.Anything).Return()
	p := &Proxy{logger: logger}
	rec := &recorder{global: newSessionState()}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	for range 10 {
		p.handleReadError(ctx, rec, opLoad, "key", status.Error(codes.Canceled, "context canceled"))
	}

	logger.AssertNumberOfCalls(t, "TWarnf", 1)
	assert.Zero(t, rec.global.getStats().errors)
	assert.Empty(t, rec.global.getStats().firstError)
}

func TestHandleReadError_LiveClientKeepsTheErrorLine(t *testing.T) {
	logger := &utilsMocks.Logger{}
	logger.On("TErrorf", mock.Anything, mock.Anything).Return()
	p := &Proxy{logger: logger}
	rec := &recorder{global: newSessionState()}
	err := errors.New("failed to download data: boom")

	p.handleReadError(context.Background(), rec, opLoad, "key", err)

	logger.AssertCalled(t, "TErrorf", "Load error: %s", err)
	assert.Equal(t, int64(1), rec.global.getStats().errors)
}
