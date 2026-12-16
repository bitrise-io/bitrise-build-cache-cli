//go:build unit

package activitylog

import (
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcactivitylog/slf"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcactivitylog/slf/slftest"
)

// The tree walk must keep every Build and Command field the flat walk already got right.
func TestDecodeTree_MatchesFlat_RealSample(t *testing.T) {
	gz, err := os.ReadFile(filepath.Join("..", "..", "..", "xcactivitylog", "testdata", "sample.xcactivitylog"))
	require.NoError(t, err)

	assertTreeMatchesFlat(t, gz)
}

// assertTreeMatchesFlat decodes gz's tree directly, so a decode error fails rather than falling back.
func assertTreeMatchesFlat(t *testing.T, gz []byte) {
	t.Helper()

	body := gunzip(t, gz)

	tree, err := decodeTree(body)
	require.NoError(t, err)
	flat, err := parse(body)
	require.NoError(t, err)

	assert.Equal(t, flat.Build, tree.Build)
	assert.Equal(t, flatFields(flat.Commands), flatFields(tree.Commands))
}

func gunzip(t *testing.T, gz []byte) []byte {
	t.Helper()

	r, err := gzip.NewReader(bytes.NewReader(gz))
	require.NoError(t, err)
	body, err := io.ReadAll(r)
	require.NoError(t, err)

	return body
}

type flatCommand struct {
	Signature string
	StartedAt time.Time
	Duration  time.Duration
}

func flatFields(cmds []Command) []flatCommand {
	out := make([]flatCommand, 0, len(cmds))
	for _, c := range cmds {
		out = append(out, flatCommand{Signature: c.Signature, StartedAt: c.StartedAt, Duration: c.Duration})
	}

	return out
}

// A log out of the section layout is read as the flat walk reads it.
func TestReadBody_FallsBackToFlat(t *testing.T) {
	gz := slftest.TreeLog(t, slftest.Section{
		Class:   "IDEActivityLogSection",
		Title:   "Build App",
		Started: 812533954,
		Stopped: 812533964,
		Children: []slftest.Section{
			{Title: "Compile A", Signature: "SwiftCompile A", Started: 812533955, Stopped: 812533956, Trailing: []int64{0, 0}},
			{Title: "Link", Signature: "Ld App", Started: 812533957, Stopped: 812533958},
		},
	})
	body := gunzip(t, gz)

	log, err := readBody(body)
	require.NoError(t, err)
	require.ErrorIs(t, log.Fallback, slf.ErrLayout)

	flat, err := parse(body)
	require.NoError(t, err)
	require.Len(t, flat.Commands, 2)
	for i := range flat.Commands {
		flat.Commands[i].Parent = NoParent
	}
	flat.Fallback = log.Fallback
	assert.Equal(t, flat, log)

	for _, cmd := range log.Commands {
		assert.Equal(t, Command{Signature: cmd.Signature, StartedAt: cmd.StartedAt, Duration: cmd.Duration, Parent: NoParent}, cmd)
	}
}
