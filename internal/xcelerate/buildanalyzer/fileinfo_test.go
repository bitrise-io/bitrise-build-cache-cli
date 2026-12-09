//go:build unit

package buildanalyzer

import (
	"encoding/hex"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// LinkedList.swift's ExistingInput value in Nuke's build.db after a `touch`.
const linkedListAfterHex = "020100000000000000000000000000000000000000a481000000000000220d0000000000002195126b0000000038281d0a000000000000000000000000000000000000000000000000000000000000000000000000"

func mustHex(t *testing.T, s string) []byte {
	t.Helper()

	b, err := hex.DecodeString(s)
	require.NoError(t, err)

	return b
}

func TestDecodeFileInfo_ReadsLlbuildsLayout(t *testing.T) {
	info := decodeFileInfo(mustHex(t, linkedListAfterHex))

	require.NotNil(t, info)
	assert.Equal(t, uint64(0o100644), info.Mode)
	assert.Equal(t, uint64(3362), info.Size)
	assert.Equal(t, time.Unix(1796379937, 169683000).UTC(), info.ModTime)
}

func TestDecodeFileInfo_IsNilForAnyOtherValue(t *testing.T) {
	file := mustHex(t, linkedListAfterHex)
	command := append([]byte{}, file...)
	command[0] = 10 // SuccessfulCommand, one output
	twoOutputs := append(append([]byte{}, file...), file[5:]...)
	twoOutputs[1] = 2

	for name, value := range map[string][]byte{
		"a command's":       command,
		"two files":         twoOutputs,
		"a count that lies": append([]byte{2, 2, 0, 0, 0}, file[5:]...),
		"cut short":         file[:84],
		"a trailing byte":   append(append([]byte{}, file...), 0),
		"a missing file":    {3},
		"a directory's":     {5, 1, 2, 3, 4, 5, 6, 7, 8},
		"none":              nil,
	} {
		assert.Nil(t, decodeFileInfo(value), name)
	}
}

func TestIsMissingInput_OnlyTheBareKindByte(t *testing.T) {
	assert.True(t, isMissingInput([]byte{3}))

	for name, value := range map[string][]byte{
		"an existing file": mustHex(t, linkedListAfterHex),
		"a missing output": {8},
		"a trailing byte":  {3, 0},
		"none":             nil,
	} {
		assert.False(t, isMissingInput(value), name)
	}
}
