//go:build unit

package kv

import (
	"bytes"
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/build_cache/kv/mocks"
)

type getStub func(ctx context.Context) (grpc.ServerStreamingClient[bytestream.ReadResponse], error)

func blockingStream(ctx context.Context) (grpc.ServerStreamingClient[bytestream.ReadResponse], error) {
	return &scriptedStream{ctx: ctx, steps: []streamStep{{block: true}}}, nil
}

func blockingGetFailure(ctx context.Context) (grpc.ServerStreamingClient[bytestream.ReadResponse], error) {
	<-ctx.Done()

	return nil, status.Error(codes.Canceled, "context canceled")
}

func failingStream(ctx context.Context) (grpc.ServerStreamingClient[bytestream.ReadResponse], error) {
	return &scriptedStream{ctx: ctx, steps: []streamStep{{end: status.Error(codes.Unavailable, "transport is closing")}}}, nil
}

type cancelTestRig struct {
	client   *Client
	logger   *countingLogger
	gets     atomic.Int64
	firstGet chan struct{}
}

func newCancelTestRig(t *testing.T, compressed bool, get getStub) *cancelTestRig {
	t.Helper()

	rig := &cancelTestRig{
		logger:   &countingLogger{Logger: log.NewLogger()},
		firstGet: make(chan struct{}),
	}

	client, err := NewClient(NewClientParams{
		Logger: rig.logger,
		BitriseKVClient: &mocks.KVStorageClientMock{
			GetFunc: func(ctx context.Context, _ *bytestream.ReadRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[bytestream.ReadResponse], error) {
				if rig.gets.Add(1) == 1 {
					close(rig.firstGet)
				}

				return get(ctx)
			},
		},
		Compression:       CompressionParams{Enabled: compressed},
		DownloadRetry:     2,
		DownloadRetryWait: 10 * time.Second, // over the tests' 5s bound, so a retry sleep on a dead ctx fails the timing assert
	})
	require.NoError(t, err)

	rig.client = client

	return rig
}

func forEachDownloadPath(t *testing.T, fn func(t *testing.T, compressed bool)) {
	t.Helper()

	for _, compressed := range []bool{false, true} {
		t.Run(map[bool]string{false: "uncompressed", true: "compressed"}[compressed], func(t *testing.T) {
			fn(t, compressed)
		})
	}
}

func TestDownload_ParentCancelDuringAttemptStopsRetrying(t *testing.T) {
	cases := map[string]getStub{
		"stream copy":  blockingStream,
		"initiate get": blockingGetFailure,
	}

	for name, get := range cases {
		t.Run(name, func(t *testing.T) {
			forEachDownloadPath(t, func(t *testing.T, compressed bool) {
				rig := newCancelTestRig(t, compressed, get)

				ctx, cancel := context.WithCancel(failFastContext(t))
				defer cancel()

				go func() {
					<-rig.firstGet
					cancel()
				}()

				started := time.Now()
				err := rig.client.DownloadStream(ctx, &bytes.Buffer{}, "key")

				require.Error(t, err)
				assert.Equal(t, int64(1), rig.gets.Load())
				assert.Less(t, time.Since(started), 5*time.Second)
				assert.Zero(t, rig.logger.warns.Load())
			})
		})
	}
}

func TestDownload_ParentCancelDuringRetryWaitStopsAtOnce(t *testing.T) {
	forEachDownloadPath(t, func(t *testing.T, compressed bool) {
		rig := newCancelTestRig(t, compressed, failingStream)

		ctx, cancel := context.WithCancel(failFastContext(t))
		defer cancel()

		go func() {
			for rig.logger.warns.Load() == 0 && ctx.Err() == nil {
				time.Sleep(time.Millisecond)
			}
			cancel()
		}()

		started := time.Now()
		err := rig.client.DownloadStream(ctx, &bytes.Buffer{}, "key")

		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, int64(1), rig.gets.Load())
		assert.Less(t, time.Since(started), 5*time.Second)
	})
}

func TestDownload_ParentCancelledBeforeCallMakesNoGet(t *testing.T) {
	forEachDownloadPath(t, func(t *testing.T, compressed bool) {
		rig := newCancelTestRig(t, compressed, blockingStream)

		ctx, cancel := context.WithCancel(failFastContext(t))
		cancel()

		err := rig.client.DownloadStream(ctx, &bytes.Buffer{}, "key")

		require.ErrorIs(t, err, context.Canceled)
		assert.Zero(t, rig.gets.Load())
	})
}
