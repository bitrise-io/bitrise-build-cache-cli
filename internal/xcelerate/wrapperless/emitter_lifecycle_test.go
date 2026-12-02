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

func TestEmitter_StopWithoutStart(t *testing.T) {
	e := &wrapperless.Emitter{Client: &recordingPutter{}}
	e.Stop()
}

func TestEmitter_DoubleStartDoubleStop(t *testing.T) {
	e := &wrapperless.Emitter{Client: &recordingPutter{}, DrainInterval: time.Hour}
	e.Start(context.Background())
	e.Start(context.Background())
	e.Stop()
	e.Stop()
}
