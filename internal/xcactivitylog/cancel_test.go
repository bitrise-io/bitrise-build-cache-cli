//go:build unit

package xcactivitylog_test

import (
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcactivitylog"
)

const (
	cancelLogUUID   = "2DDBC2EC-3E69-4EBE-AAAB-7DD0520BF9F6"
	cancelChildUUID = "4F57BC62-254D-487A-827D-02B6A4A94849"
	cancelHitsNote  = `31"0 hits / 4 cacheable tasks (0%)`
)

// ideCancelLog has the Xcode 27.2 IDE root tail: a closing child section, then nil before the root flags.
func ideCancelLog(flags, uuid, result string) []byte {
	return []byte(`SLF013#21%IDEActivityLogSection1@0#` + cancelHitsNote +
		`-0(0#--0#0#0#0#72"Project Nuke | Configuration Debug | Destination My Mac | SDK macOS 27.2--36"` +
		cancelChildUUID + `-0(0#--` + flags + `---36"` + uuid + result + `-0(0#`)
}

// cliCancelLog has the Xcode 27.2 xcodebuild root tail: the messages array ends right before the root flags.
func cliCancelLog(flags, uuid, result string) []byte {
	return []byte(`SLF013#22%IDECommandLineBuildLog1@0#` + cancelHitsNote +
		`-817898944#18446744073709551615#0#-0#27"com.apple.dt.IDE.diagnostic-6"Notice0(-` +
		flags + `---36"` + uuid + result + `-0(0#`)
}

func TestReadCompilationCacheMetrics_Cancel(t *testing.T) {
	cases := []struct {
		name string
		file string
		body []byte
		want xcactivitylog.CancelState
	}{
		{
			name: "CLI ^C",
			body: cliCancelLog("1#1#0#0#", cancelLogUUID, `13"Build stopped`),
			want: xcactivitylog.CancelCancelled,
		},
		{
			name: "IDE Stop",
			body: ideCancelLog("1#1#0#0#", cancelLogUUID, `13"Build stopped`),
			want: xcactivitylog.CancelCancelled,
		},
		{
			name: "CLI success",
			body: cliCancelLog("0#0#0#0#", cancelLogUUID, `15"Build succeeded`),
			want: xcactivitylog.CancelNotCancelled,
		},
		{
			name: "IDE success",
			body: ideCancelLog("0#0#0#0#", cancelLogUUID, `15"Build succeeded`),
			want: xcactivitylog.CancelNotCancelled,
		},
		{
			name: "CLI failed",
			body: cliCancelLog("1#0#0#0#", cancelLogUUID, `12"Build failed`),
			want: xcactivitylog.CancelNotCancelled,
		},
		{
			name: "three-int layout",
			body: cliCancelLog("1#0#0#", cancelLogUUID, `12"Build failed`),
			want: xcactivitylog.CancelUnknown,
		},
		{
			name: "five-int layout",
			body: ideCancelLog("0#1#1#0#0#", cancelLogUUID, `13"Build stopped`),
			want: xcactivitylog.CancelUnknown,
		},
		{
			name: "lowercase UUID stem",
			file: "2ddbc2ec-3e69-4ebe-aaab-7dd0520bf9f6.xcactivitylog",
			body: cliCancelLog("1#1#0#0#", "2ddbc2ec-3e69-4ebe-aaab-7dd0520bf9f6", `13"Build stopped`),
			want: xcactivitylog.CancelCancelled,
		},
		{
			name: "anchor missing",
			body: []byte(`SLF013#` + cancelHitsNote + `-0(0#--1#1#0#0#`),
			want: xcactivitylog.CancelUnknown,
		},
		{
			name: "anchor names a different UUID",
			body: cliCancelLog("1#1#0#0#", cancelChildUUID, `13"Build stopped`),
			want: xcactivitylog.CancelUnknown,
		},
		{
			name: "stem not a UUID",
			file: "log.xcactivitylog",
			body: cliCancelLog("1#1#0#0#", "log", `13"Build stopped`),
			want: xcactivitylog.CancelUnknown,
		},
		{
			name: "duplicated anchor",
			body: append(
				cliCancelLog("1#1#0#0#", cancelLogUUID, `13"Build stopped`),
				[]byte(`--0#0#0#0#---36"`+cancelLogUUID)...),
			want: xcactivitylog.CancelUnknown,
		},
		{
			name: "flag outside 0/1",
			body: cliCancelLog("1#2#0#0#", cancelLogUUID, `13"Build stopped`),
			want: xcactivitylog.CancelUnknown,
		},
		{
			name: "multi-digit flag",
			body: cliCancelLog("1#10#0#0#", cancelLogUUID, `13"Build stopped`),
			want: xcactivitylog.CancelUnknown,
		},
		{
			name: "multi-digit first int",
			body: cliCancelLog("10#1#0#0#", cancelLogUUID, `13"Build stopped`),
			want: xcactivitylog.CancelUnknown,
		},
		{
			name: "non-nil subtitle",
			body: cliCancelLog(`1#1#0#0#3"sub`, cancelLogUUID, `13"Build stopped`),
			want: xcactivitylog.CancelUnknown,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			file := tc.file
			if file == "" {
				file = cancelLogUUID + ".xcactivitylog"
			}
			path := writeGzipped(t, t.TempDir(), file, tc.body)

			m, err := xcactivitylog.ReadCompilationCacheMetrics(path)
			require.NoError(t, err)
			assert.Equal(t, tc.want, m.Cancel)
			assert.Equal(t, xcactivitylog.OutcomeOK, m.Outcome, "cancel parse must not affect the hit-rate outcome")
		})
	}
}

func TestReadCompilationCacheMetrics_CancelKnownWithoutHitRate(t *testing.T) {
	body := []byte(`SLF013#-0(0#--1#1#0#0#---36"` + cancelLogUUID + `13"Build stopped-0(0#`)
	path := writeGzipped(t, t.TempDir(), cancelLogUUID+".xcactivitylog", body)

	m, err := xcactivitylog.ReadCompilationCacheMetrics(path)
	require.NoError(t, err)
	assert.Equal(t, xcactivitylog.OutcomeUnparsed, m.Outcome)
	assert.Equal(t, xcactivitylog.CancelCancelled, m.Cancel)
}

func TestReadCompilationCacheMetrics_CancelUnknownWhenUnread(t *testing.T) {
	dir := t.TempDir()
	stopped := cliCancelLog("1#1#0#0#", cancelLogUUID, `13"Build stopped`)

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, err := gz.Write(stopped)
	require.NoError(t, err)
	require.NoError(t, gz.Close())

	truncated := filepath.Join(dir, cancelLogUUID+".xcactivitylog")
	require.NoError(t, os.WriteFile(truncated, buf.Bytes()[:buf.Len()-4], 0o644))

	empty := filepath.Join(dir, "00000000-0000-0000-0000-000000000000.xcactivitylog")
	require.NoError(t, os.WriteFile(empty, nil, 0o644))

	cases := map[string]struct {
		path    string
		outcome xcactivitylog.Outcome
	}{
		"truncated gzip": {path: truncated, outcome: xcactivitylog.OutcomeReadError},
		"empty file":     {path: empty, outcome: xcactivitylog.OutcomeEmpty},
		"missing file":   {path: filepath.Join(dir, "11111111-1111-1111-1111-111111111111.xcactivitylog"), outcome: xcactivitylog.OutcomeFileMissing},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			m, _ := xcactivitylog.ReadCompilationCacheMetrics(tc.path)
			assert.Equal(t, tc.outcome, m.Outcome)
			assert.Equal(t, xcactivitylog.CancelUnknown, m.Cancel)
		})
	}
}
