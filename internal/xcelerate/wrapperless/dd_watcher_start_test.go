//go:build unit

package wrapperless

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
)

type fakeEventSource struct {
	events chan Event

	mu        sync.Mutex
	watched   []string
	stopOnce  sync.Once
}

func newFakeEventSource() *fakeEventSource {
	return &fakeEventSource{events: make(chan Event, 16)}
}

func (f *fakeEventSource) Events() <-chan Event { return f.events }

func (f *fakeEventSource) Watch(root string, _ ...EventOp) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.watched = append(f.watched, root)

	return nil
}

func (f *fakeEventSource) Stop() {
	f.stopOnce.Do(func() { close(f.events) })
}

func writeBuildRequest(t *testing.T, root, hex, action, qos string) string {
	t.Helper()

	dir := filepath.Join(root, "Build", "Intermediates.noindex", "XCBuildData", hex+".xcbuilddata")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "build-request.json"),
		[]byte(`{"parameters":{"action":"`+action+`","qos":"`+qos+`"}}`), 0o644))

	return dir
}

func waitForStart(t *testing.T, ch chan Start) Start {
	t.Helper()

	select {
	case s := <-ch:
		return s
	case <-time.After(2 * time.Second):
		t.Fatal("no Start emitted")

		return Start{}
	}
}

func TestDDWatcher_Start_FiresOnPrimaryBuildCreate(t *testing.T) {
	fakeHome := t.TempDir()

	root := filepath.Join(fakeHome, "Library", "Developer", "Xcode", "DerivedData", "Seek-abc")
	hex := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	// Build-request written AFTER Start so the seed walk doesn't pre-fire.
	dir := filepath.Join(root, "Build", "Intermediates.noindex", "XCBuildData", hex+".xcbuilddata")

	src := newFakeEventSource()
	starts := make(chan Start, 4)

	w := &DDWatcher{
		HomeDir:   fakeHome,
		OnStart:   func(s Start) { starts <- s },
		NewSource: func() (DirEventSource, error) { return src, nil },
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, w.Start(ctx))

	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "build-request.json"),
		[]byte(`{"parameters":{"action":"build","qos":""}}`), 0o644))

	src.events <- Event{Path: dir, Op: EventCreate}

	got := waitForStart(t, starts)
	assert.Equal(t, hex, got.BuildRequestHex)
	assert.Equal(t, PrimaryActionBuild, got.Action)
	assert.Equal(t, root, got.DerivedDataPath)

	w.Close()
}

// TestDDWatcher_Start_RejectsSubBuilds verifies the primary-action filter: dark
// build (qos=default) and indexer runs must never emit a Start.
func TestDDWatcher_Start_RejectsSubBuilds(t *testing.T) {
	for _, c := range []struct {
		name, action, qos string
	}{
		{"dark", "build", "default"},
		{"indexer", "indexbuild", "prepareForIndexing"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeHome := t.TempDir()

			root := filepath.Join(fakeHome, "Library", "Developer", "Xcode", "DerivedData", "Seek-"+c.name)
			hex := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
			dir := filepath.Join(root, "Build", "Intermediates.noindex", "XCBuildData", hex+".xcbuilddata")

			src := newFakeEventSource()
			starts := make(chan Start, 4)

			w := &DDWatcher{
				HomeDir:   fakeHome,
				OnStart:   func(s Start) { starts <- s },
				NewSource: func() (DirEventSource, error) { return src, nil },
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			require.NoError(t, w.Start(ctx))

			require.NoError(t, os.MkdirAll(dir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "build-request.json"),
				[]byte(`{"parameters":{"action":"`+c.action+`","qos":"`+c.qos+`"}}`), 0o644))

			src.events <- Event{Path: dir, Op: EventCreate}

			select {
			case got := <-starts:
				t.Fatalf("unexpected Start for %s: %+v", c.name, got)
			case <-time.After(50 * time.Millisecond):
			}

			w.Close()
		})
	}
}

const buildRequestFixtures = "../buildrequest/testdata"

func writeBuildRequestFixture(t *testing.T, xcbuildDataDir, fixture string) {
	t.Helper()

	body, err := os.ReadFile(filepath.Join(buildRequestFixtures, fixture, "build-request.json"))
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(xcbuildDataDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(xcbuildDataDir, "build-request.json"), body, 0o644))
}

func standardXCBuildDataDir(root, hex string) string {
	return filepath.Join(root, "Build", "Intermediates.noindex", "XCBuildData", hex+".xcbuilddata")
}

func archiveXCBuildDataDir(root, scheme, hex string) string {
	return filepath.Join(root, "Build", "Intermediates.noindex", paths.XcodeArchiveIntermediatesDirName, scheme,
		paths.XcodeArchiveIntermediateBuildFilesDirName, "XCBuildData", hex+".xcbuilddata")
}

func TestDDWatcher_Start_ClassifiesRealXcodeRequests(t *testing.T) {
	const hex = "73914a4f8b2ea36cdcca0fda44f2df78"

	for _, c := range []struct {
		name, fixture string
		dir           func(root string) string
		want          PrimaryAction
		wantScheme    string
	}{
		{"archive", "archive", func(r string) string { return archiveXCBuildDataDir(r, "Nuke", hex) }, PrimaryActionArchive, "Nuke"},
		{"archive scheme differs from target", "archive-pkg", func(r string) string { return archiveXCBuildDataDir(r, "PkgProbe", hex) }, PrimaryActionArchive, "PkgProbe"},
		{"analyze", "analyze", func(r string) string { return standardXCBuildDataDir(r, hex) }, PrimaryActionAnalyze, ""},
		{"test", "test", func(r string) string { return standardXCBuildDataDir(r, hex) }, PrimaryActionBuild, ""},
		{"build", "build", func(r string) string { return standardXCBuildDataDir(r, hex) }, PrimaryActionBuild, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeHome := t.TempDir()
			root := filepath.Join(fakeHome, "Library", "Developer", "Xcode", "DerivedData", "Nuke-abc")
			dir := c.dir(root)

			src := newFakeEventSource()
			starts := make(chan Start, 4)

			w := &DDWatcher{
				HomeDir:   fakeHome,
				OnStart:   func(s Start) { starts <- s },
				NewSource: func() (DirEventSource, error) { return src, nil },
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			require.NoError(t, w.Start(ctx))

			writeBuildRequestFixture(t, dir, c.fixture)
			src.events <- Event{Path: dir, Op: EventCreate}

			got := waitForStart(t, starts)
			assert.Equal(t, c.want, got.Action)
			assert.Equal(t, c.wantScheme, got.Scheme)
			assert.Equal(t, root, got.DerivedDataPath)
			assert.Equal(t, hex, got.BuildRequestHex)

			w.Close()
		})
	}
}

func TestDDWatcher_Start_RejectsRealSubBuildRequests(t *testing.T) {
	for _, c := range []struct {
		name, fixture string
		dir           func(root string) string
	}{
		{"ide dark build", "ide-dark-build", func(r string) string { return standardXCBuildDataDir(r, "3c1fabb762b89f5c567b0e8b1e3e2c58") }},
		{"indexbuild", "indexbuild", func(r string) string {
			return filepath.Join(r, "Index.noindex", "Build", "Intermediates.noindex", "XCBuildData", "f47409c7402d68e85471af91e173d476.xcbuilddata")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeHome := t.TempDir()
			root := filepath.Join(fakeHome, "Library", "Developer", "Xcode", "DerivedData", "Nuke-abc")
			dir := c.dir(root)

			src := newFakeEventSource()
			starts := make(chan Start, 4)

			w := &DDWatcher{
				HomeDir:   fakeHome,
				OnStart:   func(s Start) { starts <- s },
				NewSource: func() (DirEventSource, error) { return src, nil },
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			require.NoError(t, w.Start(ctx))

			writeBuildRequestFixture(t, dir, c.fixture)
			src.events <- Event{Path: dir, Op: EventCreate}

			select {
			case got := <-starts:
				t.Fatalf("unexpected Start for %s: %+v", c.name, got)
			case <-time.After(50 * time.Millisecond):
			}

			w.Close()
		})
	}
}

func TestDDWatcher_Start_IgnoresStrayBuildRequest(t *testing.T) {
	fakeHome := t.TempDir()
	root := filepath.Join(fakeHome, "Library", "Developer", "Xcode", "DerivedData", "Nuke-abc")
	dir := filepath.Join(root, "SourcePackages", "checkouts", "foo", "testdata", "build")

	src := newFakeEventSource()
	starts := make(chan Start, 4)

	w := &DDWatcher{
		HomeDir:   fakeHome,
		OnStart:   func(s Start) { starts <- s },
		NewSource: func() (DirEventSource, error) { return src, nil },
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, w.Start(ctx))

	writeBuildRequestFixture(t, dir, "build")
	src.events <- Event{Path: filepath.Join(dir, "build-request.json"), Op: EventCreate}

	select {
	case got := <-starts:
		t.Fatalf("Start emitted for stray build-request.json: %+v", got)
	case <-time.After(50 * time.Millisecond):
	}

	w.Close()
}

// TestDDWatcher_Start_SeedSkipsStaleArchive guards the phantom-row path for the
// archive layout: the stale check must read the real DerivedData root's
// manifest, not one under ArchiveIntermediates.
func TestDDWatcher_Start_SeedSkipsStaleArchive(t *testing.T) {
	fakeHome := t.TempDir()
	root := filepath.Join(fakeHome, "Library", "Developer", "Xcode", "DerivedData", "Nuke-stale-archive")
	writeBuildRequestFixture(t, archiveXCBuildDataDir(root, "Nuke", "73914a4f8b2ea36cdcca0fda44f2df78"), "archive")

	manifest := writeManifest(t, root, "<plist/>")
	info, err := os.Stat(manifest)
	require.NoError(t, err)
	afterManifest := info.ModTime().Add(10 * time.Second)

	src := newFakeEventSource()
	starts := make(chan Start, 4)

	w := &DDWatcher{
		HomeDir:   fakeHome,
		OnStart:   func(s Start) { starts <- s },
		NewSource: func() (DirEventSource, error) { return src, nil },
		Now:       func() time.Time { return afterManifest },
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, w.Start(ctx))

	select {
	case got := <-starts:
		t.Fatalf("Start emitted for stale archive xcbuilddata: %+v", got)
	case <-time.After(200 * time.Millisecond):
	}

	w.Close()
}

func TestDDWatcher_Start_SeedEmitsInFlightArchive(t *testing.T) {
	fakeHome := t.TempDir()
	root := filepath.Join(fakeHome, "Library", "Developer", "Xcode", "DerivedData", "Nuke-live-archive")
	writeBuildRequestFixture(t, archiveXCBuildDataDir(root, "Nuke", "73914a4f8b2ea36cdcca0fda44f2df78"), "archive")

	src := newFakeEventSource()
	starts := make(chan Start, 4)

	w := &DDWatcher{
		HomeDir:   fakeHome,
		OnStart:   func(s Start) { starts <- s },
		NewSource: func() (DirEventSource, error) { return src, nil },
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, w.Start(ctx))

	got := waitForStart(t, starts)
	assert.Equal(t, PrimaryActionArchive, got.Action)
	assert.Equal(t, "Nuke", got.Scheme)
	assert.Equal(t, root, got.DerivedDataPath)

	w.Close()
}

func TestDDWatcher_Start_IgnoresMissingBuildRequest(t *testing.T) {
	fakeHome := t.TempDir()

	root := filepath.Join(fakeHome, "Library", "Developer", "Xcode", "DerivedData", "Seek-abc")
	hex := "dddddddddddddddddddddddddddddddd"
	dir := filepath.Join(root, "Build", "Intermediates.noindex", "XCBuildData", hex+".xcbuilddata")

	src := newFakeEventSource()
	starts := make(chan Start, 4)

	w := &DDWatcher{
		HomeDir:   fakeHome,
		OnStart:   func(s Start) { starts <- s },
		NewSource: func() (DirEventSource, error) { return src, nil },
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, w.Start(ctx))

	// Dir exists but build-request.json is missing — must not emit.
	require.NoError(t, os.MkdirAll(dir, 0o755))

	src.events <- Event{Path: dir, Op: EventCreate}

	select {
	case got := <-starts:
		t.Fatalf("unexpected Start with missing build-request.json: %+v", got)
	case <-time.After(50 * time.Millisecond):
	}

	w.Close()
}

func TestDDWatcher_Start_CloseIdempotent(t *testing.T) {
	w := &DDWatcher{}

	w.Close()
	w.Close()
}

// TestDDWatcher_Start_DeepTreeCreatedAtomically simulates FSEvents delivering a
// single terminal CREATE for an xcbuilddata dir that appeared alongside its
// entire ancestor chain in one mkdir-all. With rjeczalik/notify's recursive
// FSEvents watch there are no intermediate adds to race — the terminal
// CREATE is delivered directly.
func TestDDWatcher_Start_DeepTreeCreatedAtomically(t *testing.T) {
	fakeHome := t.TempDir()

	src := newFakeEventSource()
	starts := make(chan Start, 4)

	w := &DDWatcher{
		HomeDir:   fakeHome,
		OnStart:   func(s Start) { starts <- s },
		NewSource: func() (DirEventSource, error) { return src, nil },
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, w.Start(ctx))

	ddRoot := filepath.Join(fakeHome, "Library", "Developer", "Xcode", "DerivedData")
	root := filepath.Join(ddRoot, "MyApp-abcdefghijklmnopqrstuvwxyz0")
	hex := "ffffffffffffffffffffffffffffffff"
	xcbuilddataDir := filepath.Join(root, "Build", "Intermediates.noindex", "XCBuildData", hex+".xcbuilddata")
	require.NoError(t, os.MkdirAll(xcbuilddataDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(xcbuilddataDir, "build-request.json"),
		[]byte(`{"parameters":{"action":"build","qos":""}}`), 0o644))

	// FSEvents delivers the terminal CREATE directly. No intermediate
	// events are needed because the watchpoint is recursive.
	src.events <- Event{Path: xcbuilddataDir, Op: EventCreate}

	got := waitForStart(t, starts)
	assert.Equal(t, hex, got.BuildRequestHex)
	assert.Equal(t, PrimaryActionBuild, got.Action)
	assert.Equal(t, root, got.DerivedDataPath)

	w.Close()
}

// TestDDWatcher_Start_PreExistingHexDirsSeedOnStart verifies the seed walk
// catches an xcbuilddata dir that exists before Start is called. Without a
// seed walk the proxy would miss any build already running when it started.
func TestDDWatcher_Start_SeedSkipsHandledSiblingManifest(t *testing.T) {
	fakeHome := t.TempDir()
	root := filepath.Join(fakeHome, "Library", "Developer", "Xcode", "DerivedData", "Seek-handled")
	hex := "99999999999999999999999999999999"
	_ = writeBuildRequest(t, root, hex, "build", "")

	manifestPath := filepath.Join(root, "Logs", "Build", "LogStoreManifest.plist")
	require.NoError(t, os.MkdirAll(filepath.Dir(manifestPath), 0o755))
	manifest := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>logs</key><dict>
  <key>UID-HANDLED</key>
  <dict>
    <key>uniqueIdentifier</key><string>UID-HANDLED</string>
    <key>highLevelStatus</key><string>S</string>
    <key>timeStoppedRecording</key><real>9999999688.75</real>
  </dict>
</dict></dict></plist>`
	require.NoError(t, os.WriteFile(manifestPath, []byte(manifest), 0o644))

	storePath := filepath.Join(t.TempDir(), "handled.ndjson")
	store := &HandledManifestStore{Path: storePath}
	require.NoError(t, store.Append(HandledManifest{UUID: "UID-HANDLED", HandledAt: time.Now()}))

	src := newFakeEventSource()
	starts := make(chan Start, 4)

	w := &DDWatcher{
		HomeDir:   fakeHome,
		OnStart:   func(s Start) { starts <- s },
		SeenStore: store,
		NewSource: func() (DirEventSource, error) { return src, nil },
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, w.Start(ctx))

	select {
	case got := <-starts:
		t.Fatalf("Start emitted despite handled sibling manifest: %+v", got)
	case <-time.After(200 * time.Millisecond):
	}

	w.Close()
}

func TestDDWatcher_Start_SeedEmitsWhenManifestHasOpenEntry(t *testing.T) {
	fakeHome := t.TempDir()
	root := filepath.Join(fakeHome, "Library", "Developer", "Xcode", "DerivedData", "Seek-mixed")
	hex := "88888888888888888888888888888888"
	_ = writeBuildRequest(t, root, hex, "build", "")

	manifestPath := filepath.Join(root, "Logs", "Build", "LogStoreManifest.plist")
	require.NoError(t, os.MkdirAll(filepath.Dir(manifestPath), 0o755))
	// One sealed + one open (no highLevelStatus) → cannot skip, live build in progress.
	manifest := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>logs</key><dict>
  <key>UID-SEALED</key>
  <dict>
    <key>uniqueIdentifier</key><string>UID-SEALED</string>
    <key>highLevelStatus</key><string>S</string>
    <key>timeStoppedRecording</key><real>9999999688.75</real>
  </dict>
  <key>UID-RUNNING</key>
  <dict>
    <key>uniqueIdentifier</key><string>UID-RUNNING</string>
    <key>timeStartedRecording</key><real>9999999690.0</real>
  </dict>
</dict></dict></plist>`
	require.NoError(t, os.WriteFile(manifestPath, []byte(manifest), 0o644))

	storePath := filepath.Join(t.TempDir(), "handled.ndjson")
	store := &HandledManifestStore{Path: storePath}
	require.NoError(t, store.Append(HandledManifest{UUID: "UID-SEALED", HandledAt: time.Now()}))

	src := newFakeEventSource()
	starts := make(chan Start, 4)

	w := &DDWatcher{
		HomeDir:   fakeHome,
		OnStart:   func(s Start) { starts <- s },
		SeenStore: store,
		NewSource: func() (DirEventSource, error) { return src, nil },
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, w.Start(ctx))

	select {
	case got := <-starts:
		assert.Equal(t, hex, got.BuildRequestHex)
	case <-time.After(1 * time.Second):
		t.Fatal("Start not emitted despite open sibling manifest entry")
	}

	w.Close()
}

// TestDDWatcher_Start_SeedSkipsStaleCompletedBuild guards the phantom-row path:
// a prior Xcode session's xcbuilddata lingers on disk alongside a sealed
// LogStoreManifest.plist older than startedAt — seed must skip it.
func TestDDWatcher_Start_SeedSkipsStaleCompletedBuild(t *testing.T) {
	fakeHome := t.TempDir()
	root := filepath.Join(fakeHome, "Library", "Developer", "Xcode", "DerivedData", "Seek-stale-start")
	hex := "abcabcabcabcabcabcabcabcabcabc00"
	_ = writeBuildRequest(t, root, hex, "build", "")

	manifestPath := filepath.Join(root, "Logs", "Build", "LogStoreManifest.plist")
	require.NoError(t, os.MkdirAll(filepath.Dir(manifestPath), 0o755))
	require.NoError(t, os.WriteFile(manifestPath, []byte("<plist/>"), 0o644))

	info, err := os.Stat(manifestPath)
	require.NoError(t, err)
	afterManifest := info.ModTime().Add(10 * time.Second)

	src := newFakeEventSource()
	starts := make(chan Start, 4)

	w := &DDWatcher{
		HomeDir:   fakeHome,
		OnStart:   func(s Start) { starts <- s },
		NewSource: func() (DirEventSource, error) { return src, nil },
		Now:       func() time.Time { return afterManifest },
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, w.Start(ctx))

	select {
	case got := <-starts:
		t.Fatalf("Start emitted for stale xcbuilddata: %+v", got)
	case <-time.After(200 * time.Millisecond):
	}

	w.Close()
}

func TestDDWatcher_Start_PreExistingHexDirsSeedOnStart(t *testing.T) {
	fakeHome := t.TempDir()

	root := filepath.Join(fakeHome, "Library", "Developer", "Xcode", "DerivedData", "Seek-preexisting")
	hex := "77777777777777777777777777777777"
	// Pre-populate BEFORE calling Start.
	_ = writeBuildRequest(t, root, hex, "build", "")

	src := newFakeEventSource()
	starts := make(chan Start, 4)

	w := &DDWatcher{
		HomeDir:   fakeHome,
		OnStart:   func(s Start) { starts <- s },
		NewSource: func() (DirEventSource, error) { return src, nil },
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, w.Start(ctx))

	got := waitForStart(t, starts)
	assert.Equal(t, hex, got.BuildRequestHex)
	assert.Equal(t, PrimaryActionBuild, got.Action)
	assert.Equal(t, root, got.DerivedDataPath)

	w.Close()
}

// TestDDWatcher_Start_SeedAndStreamDedup verifies the seen-set gates emission
// across both paths: the seed walk fires once, and a later notify CREATE
// for the same dir must be swallowed.
func TestDDWatcher_Start_SeedAndStreamDedup(t *testing.T) {
	fakeHome := t.TempDir()

	root := filepath.Join(fakeHome, "Library", "Developer", "Xcode", "DerivedData", "Seek-dedup")
	hex := "9999999999999999999999999999aaaa"
	dir := writeBuildRequest(t, root, hex, "build", "")

	src := newFakeEventSource()
	starts := make(chan Start, 4)

	w := &DDWatcher{
		HomeDir:   fakeHome,
		OnStart:   func(s Start) { starts <- s },
		NewSource: func() (DirEventSource, error) { return src, nil },
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, w.Start(ctx))

	// Seed walk fires on Start.
	_ = waitForStart(t, starts)

	// A subsequent CREATE for the same dir must be swallowed by the seen-set.
	src.events <- Event{Path: dir, Op: EventCreate}

	select {
	case got := <-starts:
		t.Fatalf("unexpected duplicate Start: %+v", got)
	case <-time.After(50 * time.Millisecond):
	}

	w.Close()
}

// TestDDWatcher_Start_EmitsOnBuildRequestJSONWriteAfterDirCreate covers the case
// where the xcbuilddata dir CREATE fires before build-request.json lands. The
// initial emitStartOnce hits ErrNotFound and must not mark the seen-set; the
// later CREATE for build-request.json retries against the parent dir and
// emits exactly one Start.
func TestDDWatcher_Start_EmitsOnBuildRequestJSONWriteAfterDirCreate(t *testing.T) {
	fakeHome := t.TempDir()

	root := filepath.Join(fakeHome, "Library", "Developer", "Xcode", "DerivedData", "Seek-late")
	hex := "deadbeefdeadbeefdeadbeefdeadbeef"
	dir := filepath.Join(root, "Build", "Intermediates.noindex", "XCBuildData", hex+".xcbuilddata")

	src := newFakeEventSource()
	starts := make(chan Start, 4)

	w := &DDWatcher{
		HomeDir:   fakeHome,
		OnStart:   func(s Start) { starts <- s },
		NewSource: func() (DirEventSource, error) { return src, nil },
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, w.Start(ctx))

	// Dir exists but build-request.json does not yet — the CREATE for the
	// xcbuilddata dir must not emit.
	require.NoError(t, os.MkdirAll(dir, 0o755))
	src.events <- Event{Path: dir, Op: EventCreate}

	select {
	case got := <-starts:
		t.Fatalf("unexpected Start before build-request.json write: %+v", got)
	case <-time.After(50 * time.Millisecond):
	}

	// build-request.json lands, followed by a CREATE event for the file
	// path itself. The handler retries against the parent dir and emits.
	buildReqPath := filepath.Join(dir, "build-request.json")
	require.NoError(t, os.WriteFile(buildReqPath,
		[]byte(`{"parameters":{"action":"build","qos":""}}`), 0o644))

	src.events <- Event{Path: buildReqPath, Op: EventCreate}

	got := waitForStart(t, starts)
	assert.Equal(t, hex, got.BuildRequestHex)
	assert.Equal(t, PrimaryActionBuild, got.Action)
	assert.Equal(t, root, got.DerivedDataPath)

	// No duplicate emission from any follow-up event.
	select {
	case got := <-starts:
		t.Fatalf("unexpected duplicate Start: %+v", got)
	case <-time.After(50 * time.Millisecond):
	}

	w.Close()
}

func TestDDWatcher_Start_EmitsOnBuildRequestJSONWriteOnly(t *testing.T) {
	fakeHome := t.TempDir()

	root := filepath.Join(fakeHome, "Library", "Developer", "Xcode", "DerivedData", "Seek-writeonly")
	hex := "cafecafecafecafecafecafecafecafe"
	dir := writeBuildRequest(t, root, hex, "build", "")

	src := newFakeEventSource()
	starts := make(chan Start, 4)

	w := &DDWatcher{
		HomeDir:   fakeHome,
		OnStart:   func(s Start) { starts <- s },
		NewSource: func() (DirEventSource, error) { return src, nil },
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, w.Start(ctx))

	// Drain any seed-walk emission for the pre-existing dir.
	select {
	case <-starts:
	case <-time.After(200 * time.Millisecond):
	}

	// Seed set now has the hex. Force re-emission by clearing it so the
	// WRITE-only event genuinely drives the next Start.
	w.seenMu.Lock()
	delete(w.seenHexDirs, dir)
	w.seenMu.Unlock()

	buildReqPath := filepath.Join(dir, "build-request.json")
	src.events <- Event{Path: buildReqPath, Op: EventWrite}

	got := waitForStart(t, starts)
	assert.Equal(t, hex, got.BuildRequestHex)
	assert.Equal(t, PrimaryActionBuild, got.Action)

	w.Close()
}

// TestDDWatcher_Start_InstallsRecursiveWatch asserts the watchpoint is installed
// at the DD root with the .../... recursive suffix — the single piece of
// FSEvents plumbing we rely on instead of the old stair-step add chain.
func TestDDWatcher_Start_InstallsRecursiveWatch(t *testing.T) {
	fakeHome := t.TempDir()

	src := newFakeEventSource()
	w := &DDWatcher{
		HomeDir:   fakeHome,
		NewSource: func() (DirEventSource, error) { return src, nil },
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, w.Start(ctx))
	defer w.Close()

	ddRoot := filepath.Join(fakeHome, "Library", "Developer", "Xcode", "DerivedData")
	want := filepath.Join(ddRoot, "...")

	src.mu.Lock()
	defer src.mu.Unlock()
	assert.Contains(t, src.watched, want,
		"expected recursive watch on %s, got %v", want, src.watched)
}
