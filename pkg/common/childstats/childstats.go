// Package childstats implements a local file-based ledger where child
// invocations record their cache hit rates so the parent invocation can
// aggregate them at the end of a wrapper run (e.g. react-native).
//
// The ledger lives under ~/.bitrise/cache/invocations/<parent-id>/
// with one <child-id>.childstats.json file per child invocation. Writes
// are atomic (tmp file + rename). The path contract is stable and
// cross-language: the gradle plugin writes files to the same location.
//
// The .childstats.json suffix leaves the per-parent directory free for
// other per-invocation files without path collisions, e.g. parent.json,
// which the wrapper writes before its child starts (see ParentIndex). A
// late writer (Writer.RequireLedgerDir) never creates the directory: its
// absence means the parent already aggregated and cleaned up.
package childstats

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bitrise-io/go-utils/v2/log"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
)

const (
	// SchemaVersion is the current ledger entry schema version.
	// Readers must tolerate entries with any schema version.
	SchemaVersion = 1

	// BenchmarkPhaseBaseline identifies entries written during a baseline
	// benchmark run (cache disabled). Included in the aggregate at their
	// reported hit rate (typically 0%) and logged so the user can see the
	// baseline drag on the average.
	BenchmarkPhaseBaseline = "baseline"

	// EntryFileSuffix is the suffix used for ledger entry files. The
	// suffix namespaces this ledger so additional per-invocation ledgers
	// can coexist under the same parent directory.
	EntryFileSuffix = ".childstats.json"

	// DefaultSweepTTL is how long a parent ledger directory is kept before
	// Sweep considers it stale. Long enough to outlast any real build;
	// short enough that orphaned dirs (crashed wrappers, aborted steps)
	// do not accumulate forever.
	DefaultSweepTTL = 7 * 24 * time.Hour
)

// Entry is a single child invocation's ledger record.
type Entry struct {
	ChildInvocationID  string  `json:"child_invocation_id"`
	ParentInvocationID string  `json:"parent_invocation_id"`
	BuildTool          string  `json:"build_tool"`
	HitRate            float32 `json:"hit_rate"`
	Hits               int64   `json:"hits,omitempty"`
	Total              int64   `json:"total,omitempty"`
	BenchmarkPhase     string  `json:"benchmark_phase,omitempty"`
	// Failed indicates the child invocation reported a failure. Default is
	// false (no failure) for legacy entries that don't carry the field —
	// writers that can detect failure must set this explicitly.
	Failed        bool      `json:"failed,omitempty"`
	WrittenAt     time.Time `json:"written_at"`
	SchemaVersion int       `json:"schema_version"`
}

// LedgerDir returns the directory for a parent invocation's child entries.
func LedgerDir(parentID string) string {
	return filepath.Join(ledgerRoot(), parentID)
}

// LedgerPath returns the path of a single child entry file.
func LedgerPath(parentID, childID string) string {
	return filepath.Join(LedgerDir(parentID), childID+EntryFileSuffix)
}

// ParentPath returns the path of a parent's ParentRecord.
func ParentPath(parentID string) string {
	return ledgerPaths().InvocationParentRecordFile(parentID)
}

// ParentRecord identifies the wrapper process that hands parentID to its children.
type ParentRecord struct {
	PID         int   `json:"pid"`
	StartTimeMS int64 `json:"start_time_ms"`
}

// WriteParent records rec as the owner of parentID's ledger dir, keeping existing child entries.
func WriteParent(parentID string, rec ParentRecord) error {
	if parentID == "" {
		return nil
	}

	path := ParentPath(parentID)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create ledger dir: %w", err)
	}

	data, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshal parent record: %w", err)
	}

	if err := writeAtomic(dir, filepath.Base(path), data); err != nil {
		return err
	}

	// MkdirAll leaves an existing dir's root untouched; a dot-entry create+remove bumps its mtime for ParentIndex.
	touch, err := os.CreateTemp(filepath.Dir(dir), ".touch-*")
	if err != nil {
		return fmt.Errorf("touch ledger root: %w", err)
	}
	_ = touch.Close()
	_ = os.Remove(touch.Name())

	return nil
}

// ParentIndex maps a live wrapper process to its parent invocation; a reused PID never matches a stale record.
type ParentIndex struct {
	paths paths.Paths
	root  string

	mu        sync.Mutex
	scanned   bool
	scannedAt time.Time
	byProcess map[ParentRecord]string
}

// NewParentIndex returns an index over the ledger root; the first Lookup scans it.
func NewParentIndex() *ParentIndex {
	p := ledgerPaths()

	return &ParentIndex{paths: p, root: ledgerRootIn(p)}
}

// Lookup returns the parent invocation recorded by the process (pid, startTimeMS).
func (x *ParentIndex) Lookup(pid int, startTimeMS int64) (string, bool) {
	if pid <= 0 || startTimeMS == 0 {
		return "", false
	}

	info, err := os.Stat(x.root)
	if err != nil {
		return "", false
	}

	x.mu.Lock()
	defer x.mu.Unlock()

	if !x.scanned || !info.ModTime().Equal(x.scannedAt) {
		x.byProcess = x.scanParents()
		x.scannedAt = info.ModTime()
		x.scanned = true
	}

	id, ok := x.byProcess[ParentRecord{PID: pid, StartTimeMS: startTimeMS}]

	return id, ok
}

func (x *ParentIndex) scanParents() map[ParentRecord]string {
	byProcess := map[ParentRecord]string{}

	entries, err := os.ReadDir(x.root)
	if err != nil {
		return byProcess
	}

	for _, de := range entries {
		if !de.IsDir() || strings.HasPrefix(de.Name(), ".") {
			continue
		}

		data, err := os.ReadFile(x.paths.InvocationParentRecordFile(de.Name())) //nolint:gosec // path is composed from our own ledger root
		if err != nil {
			continue
		}

		var rec ParentRecord
		if err := json.Unmarshal(data, &rec); err != nil || rec.PID <= 0 || rec.StartTimeMS == 0 {
			continue
		}

		byProcess[rec] = de.Name()
	}

	return byProcess
}

// Writer persists ledger entries.
type Writer struct {
	// RequireLedgerDir skips the write instead of creating a missing ledger dir.
	RequireLedgerDir bool
}

// NewWriter returns a Writer.
func NewWriter() *Writer {
	return &Writer{}
}

// Write persists entry atomically to the ledger. A missing or empty
// ParentInvocationID or ChildInvocationID causes Write to return nil
// without creating a file (no-op).
func (w *Writer) Write(entry Entry) error {
	if entry.ParentInvocationID == "" || entry.ChildInvocationID == "" {
		return nil
	}

	if entry.SchemaVersion == 0 {
		entry.SchemaVersion = SchemaVersion
	}

	if entry.WrittenAt.IsZero() {
		entry.WrittenAt = time.Now().UTC()
	}

	dir := LedgerDir(entry.ParentInvocationID)
	if !w.RequireLedgerDir {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create ledger dir: %w", err)
		}
	}

	data, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("marshal entry: %w", err)
	}

	err = writeAtomic(dir, entry.ChildInvocationID+EntryFileSuffix, data)
	if w.RequireLedgerDir && errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return err
}

func writeAtomic(dir, name string, data []byte) error {
	tmp, err := os.CreateTemp(dir, name+".*.tmp")
	if err != nil {
		return fmt.Errorf("create tmp file: %w", err)
	}

	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)

		return fmt.Errorf("write tmp file: %w", err)
	}

	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)

		return fmt.Errorf("close tmp file: %w", err)
	}

	if err := os.Rename(tmpPath, filepath.Join(dir, name)); err != nil {
		_ = os.Remove(tmpPath)

		return fmt.Errorf("rename %s: %w", name, err)
	}

	return nil
}

// ToolSummary holds per-build-tool aggregate stats.
type ToolSummary struct {
	// MeanHitRate is the unweighted mean of hit_rate across the tool's children.
	MeanHitRate float32

	// WeightedHitRate is sum(hits) / sum(total) across the tool's children.
	// Zero when no entry reported Total > 0.
	WeightedHitRate float32

	// TotalHits is the sum of Hits across the tool's children.
	TotalHits int64

	// TotalCount is the sum of Total across the tool's children.
	TotalCount int64

	// Count is the number of entries included for this tool.
	Count int
}

// Summary is the aggregated result of all child entries for one parent.
//
// Two hit-rate views are reported: MeanHitRate is a simple unweighted mean
// of each child's reported hit rate (every child weighs the same). WeightedHitRate
// is the cache-wide ratio sum(hits)/sum(total) (every cacheable call weighs the
// same). They can diverge when children process very different numbers of items.
// Callers are expected to surface both so users can interpret the result.
type Summary struct {
	// MeanHitRate is the unweighted mean of hit_rate across included children.
	MeanHitRate float32

	// WeightedHitRate is sum(hits) / sum(total) across included children.
	// Zero when no entry reported Total > 0.
	WeightedHitRate float32

	// TotalHits is the sum of Hits across included children.
	TotalHits int64

	// TotalCount is the sum of Total across included children.
	TotalCount int64

	// ChildCount is the number of entries included in MeanHitRate.
	ChildCount int

	// BaselineCount is the number of entries included that came from a baseline
	// benchmark run. They are NOT excluded from the mean — surfaced here so the
	// caller can warn the user that baseline runs drag the average down.
	BaselineCount int

	// SkippedCount is the number of entries excluded (malformed only).
	SkippedCount int

	// NoActivityCount is the number of entries excluded because the child
	// did no cacheable work (Total == 0). They are excluded from
	// MeanHitRate / WeightedHitRate / ChildCount / per-tool aggregates so
	// that idle children don't pull the reported hit rate toward 0%.
	NoActivityCount int

	// FailedCount is the number of entries that reported Failed=true. Used
	// by parent wrappers to fail the wrapper invocation when any child
	// failed (e.g. an xcodebuild child errored even though the parent script
	// kept running).
	FailedCount int

	// ByTool breaks down the stats per build tool (gradle, ccache, xcode, ...).
	ByTool map[string]ToolSummary
}

// Aggregator reads a parent's ledger directory and produces a Summary.
type Aggregator struct {
	parentID string

	// Logger receives warnings about malformed entries and info logs about
	// baseline entries included in the aggregate. Nil means silent.
	Logger log.Logger
}

// NewAggregator returns an Aggregator for the given parent invocation ID.
func NewAggregator(parentID string) *Aggregator {
	return &Aggregator{parentID: parentID}
}

// Compute reads all entries under the parent's ledger directory and
// returns the aggregated Summary. Missing directory is not an error —
// Summary is returned empty. Malformed entries are skipped and counted
// in SkippedCount; baseline entries are included with their reported
// hit rate (typically 0%) and counted in BaselineCount.
func (a *Aggregator) Compute() (Summary, error) {
	summary := Summary{ByTool: map[string]ToolSummary{}}

	if a.parentID == "" {
		return summary, nil
	}

	dir := LedgerDir(a.parentID)

	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return summary, nil
		}

		return summary, fmt.Errorf("read ledger dir: %w", err)
	}

	var sum float32
	byToolSums := map[string]float32{}
	byToolCounts := map[string]int{}
	byToolHits := map[string]int64{}
	byToolTotals := map[string]int64{}

	for _, de := range entries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), EntryFileSuffix) {
			continue
		}

		entryPath := filepath.Join(dir, de.Name())

		entry, err := readEntry(entryPath)
		if err != nil {
			summary.SkippedCount++

			if a.Logger != nil {
				a.Logger.Warnf("Skipping malformed child stats entry %s: %v", entryPath, err)
			}

			continue
		}

		// Skip entries with no cacheable work — including them only drags
		// MeanHitRate toward 0% without telling the user anything useful.
		if entry.Total == 0 {
			summary.NoActivityCount++

			if a.Logger != nil {
				a.Logger.Debugf(
					"Excluding child invocation %s (build tool: %s) from aggregate: no cache activity",
					entry.ChildInvocationID, entry.BuildTool,
				)
			}

			continue
		}

		if entry.BenchmarkPhase == BenchmarkPhaseBaseline {
			summary.BaselineCount++

			if a.Logger != nil {
				a.Logger.Infof(
					"Including baseline child invocation %s (build tool: %s, hit rate: %.1f%%) in aggregate",
					entry.ChildInvocationID, entry.BuildTool, entry.HitRate*100,
				)
			}
		}

		sum += entry.HitRate
		summary.ChildCount++
		summary.TotalHits += entry.Hits
		summary.TotalCount += entry.Total

		if entry.Failed {
			summary.FailedCount++
		}

		byToolSums[entry.BuildTool] += entry.HitRate
		byToolCounts[entry.BuildTool]++
		byToolHits[entry.BuildTool] += entry.Hits
		byToolTotals[entry.BuildTool] += entry.Total
	}

	if summary.ChildCount > 0 {
		summary.MeanHitRate = sum / float32(summary.ChildCount)
	}

	if summary.TotalCount > 0 {
		summary.WeightedHitRate = float32(summary.TotalHits) / float32(summary.TotalCount)
	}

	for tool, count := range byToolCounts {
		ts := ToolSummary{
			MeanHitRate: byToolSums[tool] / float32(count),
			TotalHits:   byToolHits[tool],
			TotalCount:  byToolTotals[tool],
			Count:       count,
		}

		if ts.TotalCount > 0 {
			ts.WeightedHitRate = float32(ts.TotalHits) / float32(ts.TotalCount)
		}

		summary.ByTool[tool] = ts
	}

	return summary, nil
}

// Cleanup removes the parent's ledger directory. Safe to call when the
// directory does not exist. Intended to run after Compute, once the
// summary has been consumed.
func (a *Aggregator) Cleanup() error {
	if a.parentID == "" {
		return nil
	}

	if err := os.RemoveAll(LedgerDir(a.parentID)); err != nil {
		return fmt.Errorf("remove ledger dir: %w", err)
	}

	return nil
}

// Sweep removes any parent ledger directory whose most recent modification
// is older than ttl. A missing root directory is not an error. Per-directory
// failures are skipped so one bad entry does not abort the whole sweep.
func Sweep(ttl time.Duration) error {
	root := ledgerRoot()

	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		return fmt.Errorf("read invocations root: %w", err)
	}

	cutoff := time.Now().Add(-ttl)

	for _, de := range entries {
		if !de.IsDir() {
			continue
		}

		info, err := de.Info()
		if err != nil {
			continue
		}

		if info.ModTime().Before(cutoff) {
			_ = os.RemoveAll(filepath.Join(root, de.Name()))
		}
	}

	return nil
}

func ledgerRoot() string {
	return ledgerRootIn(ledgerPaths())
}

func ledgerRootIn(p paths.Paths) string {
	return p.BitriseCacheDir("invocations")
}

func ledgerPaths() paths.Paths {
	return paths.FromHome(os.Getenv("HOME"))
}

func readEntry(path string) (Entry, error) {
	var entry Entry

	f, err := os.Open(path) //nolint:gosec // path is composed from our own ledger dir
	if err != nil {
		return entry, fmt.Errorf("open entry: %w", err)
	}
	defer f.Close()

	data, err := io.ReadAll(f)
	if err != nil {
		return entry, fmt.Errorf("read entry: %w", err)
	}

	if err := json.Unmarshal(data, &entry); err != nil {
		return entry, fmt.Errorf("unmarshal entry: %w", err)
	}

	return entry, nil
}
