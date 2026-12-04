//go:build unit

package proxy_test

import (
	"context"
	"io"
	"testing"
	"time"

	utilsMocks "github.com/bitrise-io/go-utils/v2/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/proxy/mocks"
	llvmcas "github.com/bitrise-io/bitrise-build-cache-cli/v3/proto/llvm/cas"
	llvmkv "github.com/bitrise-io/bitrise-build-cache-cli/v3/proto/llvm/kv"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/proto/llvm/session"
)

func TestRead_ClientCancelIsNotAnError(t *testing.T) {
	cases := map[string]func(ctx context.Context, cc *grpc.ClientConn){
		"Get": func(ctx context.Context, cc *grpc.ClientConn) {
			_, _ = llvmcas.NewCASDBServiceClient(cc).Get(ctx, &llvmcas.CASGetRequest{CasId: &llvmcas.CASDataID{Id: []byte("k")}})
		},
		"Load": func(ctx context.Context, cc *grpc.ClientConn) {
			_, _ = llvmcas.NewCASDBServiceClient(cc).Load(ctx, &llvmcas.CASLoadRequest{CasId: &llvmcas.CASDataID{Id: []byte("k")}})
		},
		"GetValue": func(ctx context.Context, cc *grpc.ClientConn) {
			_, _ = llvmkv.NewKeyValueDBClient(cc).GetValue(ctx, &llvmkv.GetValueRequest{Key: []byte("k")})
		},
	}

	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			started := make(chan struct{})
			kvClient := &mocks.ClientMock{
				DownloadStreamFunc: func(ctx context.Context, _ io.Writer, _ string) error {
					close(started)
					<-ctx.Done()

					return status.Error(codes.Canceled, "context canceled")
				},
			}

			warned := make(chan struct{})
			logger := &utilsMocks.Logger{}
			logger.On("TWarnf", mock.Anything, mock.Anything, mock.Anything).Run(func(mock.Arguments) { close(warned) }).Return().Once()
			stubLogger(logger)

			cc := newBufconnProxyWithLogger(t, kvClient, logger)

			clientCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go call(clientCtx, cc)

			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("download never started")
			}
			cancel()

			select {
			case <-warned:
			case <-time.After(5 * time.Second):
				t.Fatal("client disconnect was never logged")
			}

			stats, err := session.NewSessionClient(cc).GetSessionStats(context.Background(), &emptypb.Empty{})
			require.NoError(t, err)
			assert.Zero(t, stats.GetErrors())
			assert.Empty(t, stats.GetFirstError())
			logger.AssertNotCalled(t, "TErrorf", mock.Anything, mock.Anything)
		})
	}
}
