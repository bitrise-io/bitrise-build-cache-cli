//go:build unit

package buildanalyzer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSplitAtTasks(t *testing.T) {
	before, after, err := splitAtTasks([]byte(`{"build":{},"tasks":null,"x":1}`))
	require.NoError(t, err)
	assert.JSONEq(t, `{"build":{},"tasks":[],"x":1}`, string(before)+"[]"+string(after))

	for _, encoded := range []string{`{"build":{}}`, `{"tasks":[],"x":1}`, `{"tasks":null,"y":{"tasks":null}}`} {
		_, _, err := splitAtTasks([]byte(encoded))
		assert.Error(t, err, encoded)
	}
}
