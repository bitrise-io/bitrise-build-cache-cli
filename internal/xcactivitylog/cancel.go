package xcactivitylog

import (
	"bytes"
	"path/filepath"
	"regexp"
	"strings"
)

// CancelState is the root section's wasCancelled flag; any layout mismatch yields the zero value CancelUnknown.
type CancelState int

const (
	CancelUnknown CancelState = iota
	CancelNotCancelled
	CancelCancelled
)

const cancelWindowBytes = 32

// Root tail: wasCancelled#isQuiet#wasFetchedFromCache#, nil subtitle/location/commandDetailDesc, uniqueIdentifier (== filename stem).
//
//nolint:gochecknoglobals // compiled once, read-only
var (
	rootFlagsRegexp = regexp.MustCompile(`\D([01])#([01])#([01])#$`)
	logStemRegexp   = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)
)

func readCancelState(body []byte, path string) CancelState {
	stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	if !logStemRegexp.MatchString(stem) {
		return CancelUnknown
	}

	anchor := []byte(`#---36"` + stem)
	idx := bytes.Index(body, anchor)
	if idx < 0 || bytes.Contains(body[idx+len(anchor):], anchor) {
		return CancelUnknown
	}

	m := rootFlagsRegexp.FindSubmatch(body[max(0, idx-cancelWindowBytes) : idx+1])
	if m == nil {
		return CancelUnknown
	}

	if m[1][0] == '1' {
		return CancelCancelled
	}

	return CancelNotCancelled
}
