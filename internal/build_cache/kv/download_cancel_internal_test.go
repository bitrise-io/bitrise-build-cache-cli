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

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/build_cache/kv/mocks"
)

type cancelTestRig struct {
	client   *Client
	logger   *countingLogger
	gets     atomic.Int64
	firstGet chan struct{}
}

// Every attempt blocks until its RPC ctx is done; the long retry wait makes a regression fail on timing, not hang.
func newCancelTestRig(t *testing.T, compressed bool) *cancelTestRig {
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

				return &scriptedStream{ctx: ctx, steps: []streamStep{{block: true}}}, nil
			},
		},
		Compression:       CompressionParams{Enabled: compressed},
		DownloadRetry:     2,
		DownloadRetryWait: 10 * time.Second,
	})
	require.NoError(t, err)

	rig.client = client

	return rig
}

func TestDownload_ParentCancelDuringAttemptStopsRetrying(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		t.Run(map[bool]string{false: "uncompressed", true: "compressed"}[compressed], func(t *testing.T) {
			rig := newCancelTestRig(t, compressed)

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
	}
}

func TestDownload_ParentCancelledBeforeCallMakesNoGet(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		t.Run(map[bool]string{false: "uncompressed", true: "compressed"}[compressed], func(t *testing.T) {
			rig := newCancelTestRig(t, compressed)

			ctx, cancel := context.WithCancel(failFastContext(t))
			cancel()

			err := rig.client.DownloadStream(ctx, &bytes.Buffer{}, "key")

			require.ErrorIs(t, err, context.Canceled)
			assert.Zero(t, rig.gets.Load())
		})
	}
}
