//go:build unit

package activitylog

import "testing"

func AssertTreeMatchesFlat(t *testing.T, gz []byte) {
	t.Helper()

	assertTreeMatchesFlat(t, gz)
}
