//go:build unit && darwin

package proxy

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/proto/llvm/session"
)

func TestWrapperGate_SetSessionOverSocketRecordsCallerProcess(t *testing.T) {
	dir, err := os.MkdirTemp("", "wg")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s.sock")

	raw, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", sock)
	require.NoError(t, err)
	listener := NewPeerListener(raw)
	p, _ := newGateProxy(t, SidecarOptions{Listener: listener})
	go func() { _ = p.Serve(listener) }()
	t.Cleanup(p.grpcServer.Stop)

	conn, err := grpc.NewClient("unix://"+sock, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	_, err = session.NewSessionClient(conn).SetSession(context.Background(), &session.SetSessionRequest{InvocationId: "wrapped"})
	require.NoError(t, err)

	owner := p.wrapperOwner.Load()
	require.NotNil(t, owner)
	assert.Equal(t, os.Getpid(), owner.pid)
	assert.True(t, p.wrapperSessionActive())
}
