//go:build unit

package xcactivitylog_test

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcactivitylog"
)

const metricsIdentifier = "com.apple.dt.ActivityLogSectionAttachment.BuildOperationMetrics"

func carrier(payload string) string {
	return carrierWithLen(payload, len(payload))
}

func carrierWithLen(payload string, n int) string {
	return fmt.Sprintf(`%d"%s1#0#%d*%s`, len(metricsIdentifier), metricsIdentifier, n, payload)
}

func TestReadCompilationCacheMetrics_Attachment(t *testing.T) {
	const note = `20"0 hits / 4 cacheable tasks (0%)`

	cases := []struct {
		name        string
		body        string
		wantOutcome xcactivitylog.Outcome
		wantHits    int
		wantTotal   int
		wantDebug   string
		noDebug     string
	}{
		{
			name:        "only hits",
			body:        `SLF013#` + carrier(`{"counters":{"swiftCacheHits":65}}`) + `0#1@`,
			wantOutcome: xcactivitylog.OutcomeOK, wantHits: 65, wantTotal: 65,
			wantDebug: "from 1 BuildOperationMetrics attachment(s), 0 rejected",
		},
		{
			name:        "only misses",
			body:        carrier(`{"counters":{"clangCacheMisses":1,"swiftCacheMisses":84}}`),
			wantOutcome: xcactivitylog.OutcomeOK, wantHits: 0, wantTotal: 85,
		},
		{
			name:        "clang and swift, unknown counters and taskCounters ignored",
			body:        carrier(`{"counters":{"clangCacheHits":3,"clangCacheMisses":1,"swiftCacheHits":5,"swiftCacheMisses":1,"otherCounter":99},"taskCounters":{"CompileC":{"cacheHits":3}}}`),
			wantOutcome: xcactivitylog.OutcomeOK, wantHits: 8, wantTotal: 10,
		},
		{
			name:        "delimiter bytes inside the JSON payload",
			body:        carrier(`{"taskCounters":{"a#1*\"b@":{"cacheHits":2}},"counters":{"swiftCacheHits":2}}`) + `0#`,
			wantOutcome: xcactivitylog.OutcomeOK, wantHits: 2, wantTotal: 2,
		},
		{
			name: "several carriers summed",
			body: carrier(`{"counters":{"swiftCacheHits":2,"swiftCacheMisses":1}}`) + `0#1@noise` +
				carrier(`{"counters":{"clangCacheHits":1,"clangCacheMisses":2}}`),
			wantOutcome: xcactivitylog.OutcomeOK, wantHits: 3, wantTotal: 6,
			wantDebug: "from 2 BuildOperationMetrics attachment(s), 0 rejected",
		},
		{
			name: "several carriers not compared against the first operation's note",
			body: `2 hits / 3 cacheable tasks` + carrier(`{"counters":{"swiftCacheHits":2,"swiftCacheMisses":1}}`) +
				`1 hit / 3 cacheable tasks` + carrier(`{"counters":{"clangCacheHits":1,"clangCacheMisses":2}}`),
			wantOutcome: xcactivitylog.OutcomeOK, wantHits: 3, wantTotal: 6,
			wantDebug: "from 2 BuildOperationMetrics attachment(s), 0 rejected",
			noDebug:   "disagrees",
		},
		{
			name: "only accepted carriers counted, exact-header rejects reported",
			body: "1" + carrier(`{"counters":{"swiftCacheHits":7}}`) +
				fmt.Sprintf(`63"%s1#x`, metricsIdentifier) +
				carrier(`{"counters":[1]}`) +
				carrier(`{"counters":{"swiftCacheHits":2}}`),
			wantOutcome: xcactivitylog.OutcomeOK, wantHits: 2, wantTotal: 2,
			wantDebug: "from 1 BuildOperationMetrics attachment(s), 2 rejected",
		},
		{
			name:        "attachment wins over a disagreeing note",
			body:        note + carrier(`{"counters":{"swiftCacheHits":3,"swiftCacheMisses":1}}`),
			wantOutcome: xcactivitylog.OutcomeOK, wantHits: 3, wantTotal: 4,
			wantDebug: "attachment 3/4 disagrees with note 0/4",
		},
		{
			name:        "malformed JSON falls back to note",
			body:        carrier(`{"counters":{"swiftCacheHits":`) + note,
			wantOutcome: xcactivitylog.OutcomeOK, wantHits: 0, wantTotal: 4,
			wantDebug: "note fallback (0 attachment(s) with zero counts, 1 rejected)",
		},
		{
			name:        "nothing to read is unparsed",
			body:        "random SLF noise",
			wantOutcome: xcactivitylog.OutcomeUnparsed,
			wantDebug:   "no cache metrics (0 attachment(s) with zero counts, 0 rejected)",
		},
		{
			name:        "zero-count carrier without note is unparsed",
			body:        carrier(`{"counters":{"swiftCacheHitz":5}}`),
			wantOutcome: xcactivitylog.OutcomeUnparsed,
			wantDebug:   "no cache metrics (1 attachment(s) with zero counts, 0 rejected)",
		},
		{
			name:        "rejected carrier leaves a note of another operation uncompared",
			body:        carrier(`{"counters":[1]}`) + note + carrier(`{"counters":{"swiftCacheHits":3,"swiftCacheMisses":1}}`),
			wantOutcome: xcactivitylog.OutcomeOK, wantHits: 3, wantTotal: 4,
			wantDebug: "from 1 BuildOperationMetrics attachment(s), 1 rejected",
			noDebug:   "disagrees",
		},
		{
			name:        "malformed JSON without note is unparsed",
			body:        carrier(`{"counters":[1,2]}`),
			wantOutcome: xcactivitylog.OutcomeUnparsed,
			wantDebug:   "no cache metrics (0 attachment(s) with zero counts, 1 rejected)",
		},
		{
			name:        "zero total falls back to note",
			body:        carrier(`{"counters":{"swiftCacheHitz":5}}`) + note,
			wantOutcome: xcactivitylog.OutcomeOK, wantHits: 0, wantTotal: 4,
			wantDebug: "note fallback (1 attachment(s) with zero counts, 0 rejected)",
		},
		{
			name:        "wrong identifier length prefix ignored",
			body:        fmt.Sprintf(`62"%s1#0#33*{"counters":{"swiftCacheHits":7}}`, metricsIdentifier),
			wantOutcome: xcactivitylog.OutcomeUnparsed,
		},
		{
			name:        "digit before length prefix ignored",
			body:        "1" + carrier(`{"counters":{"swiftCacheHits":7}}`),
			wantOutcome: xcactivitylog.OutcomeUnparsed,
		},
		{
			name:        "identifier mentioned inside another string ignored",
			body:        fmt.Sprintf(`120"see 63"%s for details {"counters":{"swiftCacheHits":7}}`, metricsIdentifier) + note,
			wantOutcome: xcactivitylog.OutcomeOK, wantHits: 0, wantTotal: 4,
		},
		{
			name:        "payload length past end of body ignored",
			body:        carrierWithLen(`{"counters":{"swiftCacheHits":7}}`, 500),
			wantOutcome: xcactivitylog.OutcomeUnparsed,
		},
		{
			name:        "payload length shorter than JSON ignored",
			body:        carrierWithLen(`{"counters":{"swiftCacheHits":7}}`, 20),
			wantOutcome: xcactivitylog.OutcomeUnparsed,
		},
		{
			name:        "truncated framing ignored",
			body:        fmt.Sprintf(`63"%s1#0#`, metricsIdentifier),
			wantOutcome: xcactivitylog.OutcomeUnparsed,
		},
		{
			name:        "int truncated at end of body ignored",
			body:        fmt.Sprintf(`63"%s1#0#33`, metricsIdentifier),
			wantOutcome: xcactivitylog.OutcomeUnparsed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := &bytes.Buffer{}
			logger := log.NewLogger(log.WithOutput(buf), log.WithDebugLog(true))
			path := writeGzipped(t, t.TempDir(), "a.xcactivitylog", []byte(tc.body))

			m, err := xcactivitylog.ReadCompilationCacheMetricsWithLogger(path, logger)
			require.NoError(t, err)
			assert.Equal(t, tc.wantOutcome, m.Outcome)
			assert.Equal(t, tc.wantHits, m.Hits)
			assert.Equal(t, tc.wantTotal, m.Total)
			assert.Contains(t, buf.String(), tc.wantDebug)
			if tc.noDebug != "" {
				assert.NotContains(t, buf.String(), tc.noDebug)
			}
		})
	}
}

func TestReadCompilationCacheMetrics_RealFixtureParity(t *testing.T) {
	cases := []struct {
		fixture   string
		wantHits  int
		wantTotal int
		wantHash  string
	}{
		{fixture: "sample.xcactivitylog", wantHits: 65, wantTotal: 65, wantHash: "edd98fcade2eb33aa542593a7cd8b696"},
		// Nuke build, Xcode 27.2 (MacOSX27.2 SDK), SLF v13; clang + swift misses.
		{fixture: "nuke-xcode27.2.xcactivitylog", wantHits: 0, wantTotal: 85, wantHash: "aa9ccd877f32332a658e475ae8d30b1c"},
	}

	variants := []struct {
		name      string
		from, to  string
		wantDebug string
	}{
		{name: "both sources", wantDebug: "from 1 BuildOperationMetrics attachment(s), 0 rejected"},
		{name: "note scrubbed", from: "cacheable", to: "cachexxxx", wantDebug: "from 1 BuildOperationMetrics attachment(s), 0 rejected"},
		{name: "attachment scrubbed", from: "BuildOperationMetrics", to: "BuildOperationMetricz", wantDebug: "diagnostic note fallback (0 attachment(s) with zero counts, 0 rejected)"},
	}

	for _, tc := range cases {
		body := readFixture(t, tc.fixture)

		for _, v := range variants {
			t.Run(tc.fixture+"/"+v.name, func(t *testing.T) {
				variant := body
				if v.from != "" {
					require.Contains(t, string(body), v.from)
					variant = bytes.ReplaceAll(body, []byte(v.from), []byte(v.to))
				}

				buf := &bytes.Buffer{}
				logger := log.NewLogger(log.WithOutput(buf), log.WithDebugLog(true))
				path := writeGzipped(t, t.TempDir(), "a.xcactivitylog", variant)

				m, err := xcactivitylog.ReadCompilationCacheMetricsWithLogger(path, logger)
				require.NoError(t, err)
				assert.Equal(t, xcactivitylog.OutcomeOK, m.Outcome)
				assert.Equal(t, tc.wantHits, m.Hits)
				assert.Equal(t, tc.wantTotal, m.Total)
				assert.Equal(t, tc.wantHash, m.BuildDescriptionHash)
				assert.Contains(t, buf.String(), v.wantDebug)
				assert.NotContains(t, buf.String(), "disagrees")
			})
		}
	}
}

func TestReadMetricsFromManifest_AttachmentOnly(t *testing.T) {
	buf := &bytes.Buffer{}
	logger := log.NewLogger(log.WithOutput(buf))

	manifestDir, manifestPath := newManifestFixture(t)
	writeGzipped(t, manifestDir, "AAAA.xcactivitylog", []byte(carrier(`{"counters":{"clangCacheHits":6,"swiftCacheMisses":2}}`)))

	m := xcactivitylog.ReadMetricsFromManifest(manifestPath, "AAAA.xcactivitylog", logger)
	assert.Equal(t, xcactivitylog.OutcomeOK, m.Outcome)
	assert.Equal(t, 6, m.Hits)
	assert.Equal(t, 8, m.Total)
	assert.InDelta(t, float32(0.75), m.HitRate, 0.001)
	assert.Empty(t, buf.String())
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()

	f, err := os.Open(filepath.Join("testdata", name))
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })

	gz, err := gzip.NewReader(f)
	require.NoError(t, err)

	body, err := io.ReadAll(gz)
	require.NoError(t, err)

	return body
}
