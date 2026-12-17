//go:build unit

package xcode

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	authpkg "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/xcelerate"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/invocations"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcactivitylog/slf/slftest"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/analytics"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/builddb/builddbtest"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/xcodeargs"
	xcodeargsMocks "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/xcodeargs/mocks"
)

// cfEpoch is Core Foundation's reference date, which xcactivitylog times count from.
const cfEpoch = 978307200

// The wrapper's own analytics client carries both PUTs to one server, through a real Producer and a real analysis.
func TestXcodebuildRunner_detailsUpload_endToEnd(t *testing.T) {
	for _, on := range []bool{true, false} {
		t.Run(map[bool]string{true: "on", false: "off"}[on], func(t *testing.T) {
			t.Setenv(xcelerate.EnvDetailsUpload, "")
			t.Setenv("BITRISE_INVOCATION_ID", "")
			srv, requests := newAnalyticsServer(t)
			out := &syncBuffer{}
			logger := log.NewLogger(log.WithOutput(out))
			logger.EnableDebugLog(true)

			home := t.TempDir()
			t.Setenv("HOME", home)
			cacheHome := paths.FromHome(home)
			dd := cacheHome.XcodeManagedDerivedDataDir(workspaceSHA(analyzerTestProjectDir))
			writeAnalyzableBuild(t, dd)

			client, err := analytics.NewClient(srv.URL, func() string { return "token" }, logger)
			require.NoError(t, err)

			sut := &XcodebuildRunner{
				Config:       xcelerate.Config{BuildCacheEnabled: true, DetailsUploadEnabled: on},
				InvocationID: "inv-e2e",
				Logger:       logger,
				CacheLogger:  logger,
				XcodeRunner:  &fakeXcodeRunner{stats: xcodeargs.RunStats{StartTime: time.Now().Add(-time.Minute), Success: true}},
				XcodeArgs: &xcodeargsMocks.XcodeArgsMock{
					HasBuildActionFunc:         func() bool { return true },
					AcceptsDerivedDataPathFunc: func() bool { return true },
					ProjectDirFunc:             func() string { return analyzerTestProjectDir },
					ArgsFunc:                   func(map[string]string) []string { return []string{"build"} },
					SchemeFunc:                 func() string { return "App" },
					ShortCommandFunc:           func() string { return "build [App]" },
				},
				NoXcresult:      true,
				Paths:           cacheHome,
				analyticsClient: client,
				localLogger:     &localInvocationLoggerMock{AppendFunc: func(invocations.Record) error { return nil }},
				resolveCredential: func(context.Context) (authpkg.Credential, authpkg.Origin, error) {
					return authpkg.Credential{}, authpkg.Origin{}, errors.New("no refresh in tests")
				},
			}

			_ = sut.Run(context.Background())

			got := requests()
			require.NotEmpty(t, got)
			assert.Equal(t, "/invocations/inv-e2e", got[0].path, "the invocation PUT comes first")
			if !on {
				assert.Len(t, got, 1, "switch off: no details PUT")
				assert.NotContains(t, out.String(), "Invocation details")
				assert.NotContains(t, out.String(), MsgFinishingBuildAnalysis)

				return
			}

			require.Len(t, got, 2, out.String())
			details := got[1]
			assert.Equal(t, http.MethodPut, details.method)
			assert.Equal(t, "/invocations/inv-e2e/details", details.path)
			assert.Equal(t, "1", details.header.Get("Version"))
			assert.Equal(t, "gzip", details.header.Get("Content-Encoding"))

			body := gunzipBody(t, details.body)
			var envelope struct {
				SchemaVersion int                  `json:"schemaVersion"`
				Report        buildanalyzer.Report `json:"report"`
			}
			require.NoError(t, json.Unmarshal([]byte(body), &envelope))
			assert.Equal(t, 1, envelope.SchemaVersion)
			assert.Equal(t, "App", envelope.Report.Build.Scheme)
			assert.Equal(t, "build [App]", envelope.Report.Build.Command)
			assert.Equal(t, int64(2), envelope.Report.Build.Iteration)
			if u, err := user.Current(); err == nil && len(u.Username) > 2 {
				assert.NotContains(t, body, u.Username)
			}
			assert.NotContains(t, body, home)
			assert.Contains(t, out.String(), "Invocation details uploaded id=inv-e2e")
		})
	}
}

// writeAnalyzableBuild writes under dd a build plan, a log of a build on it stamped now, and build.db at the build's second iteration.
func writeAnalyzableBuild(t *testing.T, dd string) {
	t.Helper()

	const plan = "aa9ccd877f32332a658e475ae8d30b1c"
	finished := float64(time.Now().Add(-time.Second).Unix() - cfEpoch)

	manifest := filepath.Join(paths.XcodeBuildDataDir(dd), plan+paths.XcodeBuildDataDirSuffix, paths.XcodeBuildManifestFileName)
	require.NoError(t, os.MkdirAll(filepath.Dir(manifest), 0o755))
	require.NoError(t, os.WriteFile(manifest, []byte(`{"commands":{"Own":{"tool":"shell","description":"Own task","outputs":["Own.o"]}}}`), 0o600))
	request := `{"containerPath": "` + analyzerTestProjectDir + `/App.xcodeproj"}`
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(manifest), paths.XcodeBuildRequestFileName), []byte(request), 0o600))

	require.NoError(t, os.MkdirAll(paths.XcodeBuildLogsDir(dd), 0o755))
	logPath := filepath.Join(paths.XcodeBuildLogsDir(dd), "build.xcactivitylog")
	require.NoError(t, os.WriteFile(logPath, slftest.BuildLog(t, "Build App", finished-2, finished, []slftest.Section{{
		Title:     "Compile A",
		Signature: "SwiftCompile A.swift (in target 'App' from project 'App')",
		Started:   finished - 2,
		Stopped:   finished - 1,
		UUID:      "ABABABAB-BBBB-CCCC-DDDD-EEEEEEEEEEEE",
	}, slftest.CreateBuildDescription(plan, finished-2)}), 0o600))

	db := filepath.Join(paths.XcodeBuildDataDir(dd), paths.XcodeBuildDBFileName)
	builddbtest.Write(t, db, 2, []builddbtest.Row{{Key: "COwn", BuiltAt: 2, Signature: 42}})
	at := time.Unix(int64(finished)+cfEpoch, 0).Add(-10 * time.Millisecond)
	require.NoError(t, os.Chtimes(db, at, at))
}

type analyticsRequest struct {
	method, path string
	header       http.Header
	body         []byte
}

func newAnalyticsServer(t *testing.T) (*httptest.Server, func() []analyticsRequest) {
	t.Helper()

	var (
		mu   sync.Mutex
		reqs []analyticsRequest
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		mu.Lock()
		reqs = append(reqs, analyticsRequest{method: r.Method, path: r.URL.Path, header: r.Header.Clone(), body: raw})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	return srv, func() []analyticsRequest {
		mu.Lock()
		defer mu.Unlock()

		return slices.Clone(reqs)
	}
}

func gunzipBody(t *testing.T, b []byte) string {
	t.Helper()

	zr, err := gzip.NewReader(bytes.NewReader(b))
	require.NoError(t, err)
	out, err := io.ReadAll(zr)
	require.NoError(t, err)

	return string(out)
}

type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p) //nolint:wrapcheck
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}
