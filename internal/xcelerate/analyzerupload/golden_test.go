//go:build unit

package analyzerupload

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/analytics"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
)

const (
	goldenHome   = "/Users/fixture-user"
	goldenSecret = "fixture-declared-secret"
)

type goldenCase struct {
	// input is a bare report; empty means the body's own report, which redaction must leave as it is.
	input string
	body  string
}

var goldenCases = map[string]goldenCase{ //nolint:gochecknoglobals
	"full":    {body: "testdata/details_v1_full.json"},
	"partial": {body: "testdata/details_v1_partial.json"},
	"edges":   {input: "testdata/report_edges.json", body: "testdata/details_v1_edges.json"},
}

// Pins the v1 wire shape, as a change detector until the backend consumes it.
func TestPutInvocationDetails_GoldenV1Body(t *testing.T) {
	for name, tc := range goldenCases {
		t.Run(name, func(t *testing.T) {
			var rep buildanalyzer.Report
			if tc.input == "" {
				rep = readGoldenBody(t, tc.body).Report
			} else {
				decodeStrict(t, tc.input, &rep)
			}

			srv, reqs := newGoldenServer(t)
			client, err := analytics.NewClient(srv.URL, nil, log.NewLogger())
			require.NoError(t, err)

			redactor := NewRedactor(map[string]string{EnvSecretKeyList: "FIXTURE_SECRET", "FIXTURE_SECRET": goldenSecret}, goldenHome)
			require.NoError(t, client.PutInvocationDetails(context.Background(), "inv-golden", redactor.Redact(rep)))

			sent := reqs()
			require.Len(t, sent, 1)
			got := sent[0]
			assert.Equal(t, http.MethodPut, got.method)
			assert.Equal(t, "/invocations/inv-golden/details", got.path)
			assert.Equal(t, "1", got.header.Get("Version"))
			assert.Equal(t, "gzip", got.header.Get("Content-Encoding"))

			want, err := os.ReadFile(tc.body)
			require.NoError(t, err)
			assert.JSONEq(t, string(want), gunzip(t, got.body))
		})
	}
}

func TestPutInvocationDetails_StreamsWhatEncodingWould(t *testing.T) {
	for name, tc := range goldenCases {
		t.Run(name, func(t *testing.T) {
			rep := readGoldenBody(t, tc.body).Report
			require.Implements(t, (*interface{ WriteJSON(w io.Writer) error })(nil), rep)
			srv, reqs := newGoldenServer(t)
			client, err := analytics.NewClient(srv.URL, nil, log.NewLogger())
			require.NoError(t, err)

			require.NoError(t, client.PutInvocationDetails(context.Background(), "inv-golden", rep))

			var want bytes.Buffer
			require.NoError(t, json.NewEncoder(&want).Encode(goldenBody{SchemaVersion: 1, Report: rep}))
			sent := reqs()
			require.Len(t, sent, 1)
			assert.Equal(t, want.String(), gunzip(t, sent[0].body))
		})
	}
}

func TestGoldenBodies_SetEveryReportField(t *testing.T) {
	reports := make([]reflect.Value, 0, len(goldenCases))
	for _, tc := range goldenCases {
		reports = append(reports, reflect.ValueOf(readGoldenBody(t, tc.body).Report))
	}

	for path := range reportFields() {
		set := false
		for _, rep := range reports {
			set = set || anyNonZero(rep, strings.Split(path, "."))
		}
		assert.True(t, set, "no golden body sets %s", path)
	}
}

func TestGoldenFixtures_AreAnonymized(t *testing.T) {
	users := regexp.MustCompile(`/Users/[^/"\s]*`)
	files, err := filepath.Glob("testdata/*.json")
	require.NoError(t, err)
	require.NotEmpty(t, files)

	for _, file := range files {
		raw, err := os.ReadFile(file)
		require.NoError(t, err)
		text := string(raw)

		for _, user := range users.FindAllString(text, -1) {
			assert.Equal(t, goldenHome, user, file)
		}
		for _, machine := range []string{"/var/folders/", "/private/tmp", "/tmp/"} {
			assert.NotContains(t, text, machine, file)
		}
	}
}

// The edges report is hand-built, so pin its cut message to the shape cutMessage emits.
func TestGoldenBodies_CutMessagesEndWithASpacedMark(t *testing.T) {
	for name, tc := range goldenCases {
		for _, task := range readGoldenBody(t, tc.body).Report.Tasks {
			for _, d := range task.Diagnostics {
				if kept, ok := strings.CutSuffix(d.Message, "…"); ok {
					assert.True(t, kept == "" || strings.HasSuffix(kept, " "), "%s: %q", name, d.Message)
				}
			}
		}
	}
}

// Private — golden helpers

type goldenBody struct {
	SchemaVersion int                  `json:"schemaVersion"`
	Report        buildanalyzer.Report `json:"report"`
}

type goldenRequest struct {
	method, path string
	header       http.Header
	body         []byte
}

func newGoldenServer(t *testing.T) (*httptest.Server, func() []goldenRequest) {
	t.Helper()

	var (
		mu   sync.Mutex
		reqs []goldenRequest
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		mu.Lock()
		reqs = append(reqs, goldenRequest{method: r.Method, path: r.URL.Path, header: r.Header.Clone(), body: raw})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	return srv, func() []goldenRequest {
		mu.Lock()
		defer mu.Unlock()

		return slices.Clone(reqs)
	}
}

func readGoldenBody(t *testing.T, path string) goldenBody {
	t.Helper()

	var body goldenBody
	decodeStrict(t, path, &body)
	require.Equal(t, 1, body.SchemaVersion, path)

	return body
}

func decodeStrict(t *testing.T, path string, v any) {
	t.Helper()

	raw, err := os.ReadFile(path)
	require.NoError(t, err)

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	require.NoError(t, dec.Decode(v), "%s no longer matches buildanalyzer.Report's JSON tags", path)
}

func gunzip(t *testing.T, b []byte) string {
	t.Helper()

	zr, err := gzip.NewReader(bytes.NewReader(b))
	require.NoError(t, err)
	out, err := io.ReadAll(zr)
	require.NoError(t, err)

	return string(out)
}

// anyNonZero reports whether the field at path is non-zero in v, in any element of each slice on the way.
func anyNonZero(v reflect.Value, path []string) bool {
	if len(path) == 0 {
		return !v.IsZero()
	}

	name, isSlice := strings.CutSuffix(path[0], "[]")
	fields := reflect.VisibleFields(v.Type())
	for _, f := range fields {
		if !hasJSONName(f, name) {
			continue
		}

		field := v.FieldByIndex(f.Index)
		if !isSlice {
			return anyNonZero(field, path[1:])
		}

		for i := range field.Len() {
			if anyNonZero(field.Index(i), path[1:]) {
				return true
			}
		}
	}

	return false
}
