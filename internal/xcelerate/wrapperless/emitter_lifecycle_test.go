//go:build unit

package wrapperless_test

import (
	"context"
	"testing"
	"time"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/wrapperless"
)

func TestEmitter_StartStopBackToBack(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for range 200 {
		e := &wrapperless.Emitter{Client: &recordingPutter{}, DrainInterval: time.Hour}
		e.Start(ctx)
		e.Stop()
	}
}
