package analyzersidecar

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/bitrise-io/go-utils/v2/log"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
)

// walGraceDelay gives build.db's write-ahead log a moment to roll into the
// main DB after Xcode seals the manifest.
const walGraceDelay = 250 * time.Millisecond

const defaultRunTimeout = 60 * time.Second

// buildDBSlack tolerates build.db writes that land just after the log is sealed.
const buildDBSlack = time.Second

// Job is one analyzer run whose Report lands as InvocationID's sidecar.
type Job struct {
	InvocationID string
	// LogPath is the build's xcactivitylog; empty picks the newest one under DerivedData.
	LogPath     string
	DerivedData string
	// NotBefore skips the job when LogPath is empty and the newest log is older, i.e. a previous build's.
	NotBefore time.Time
	Scheme    string
	Command   string
	// WALGrace delays the run by walGraceDelay.
	WALGrace bool
	// Timeout bounds the run and the write; zero means 60 s.
	Timeout time.Duration
}

// Producer runs buildanalyzer.Run off-thread and writes the Report as a
// sidecar. Spawn and Wait are safe on a nil Producer.
type Producer struct {
	Writer *Writer
	Logger log.Logger

	runFn func(ctx context.Context, logPath string, opts buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error)

	mu     sync.Mutex
	active int
	idle   chan struct{}
}

// NewProducer returns a Producer writing under p.
func NewProducer(p paths.Paths, logger log.Logger) *Producer {
	return &Producer{Writer: NewWriter(p, logger), Logger: logger}
}

// Spawn runs job on a new goroutine; Wait observes it until it returns.
func (p *Producer) Spawn(job Job) {
	if p == nil {
		return
	}

	p.begin()

	go func() {
		defer p.end()

		p.run(job)
	}()
}

// Wait blocks until no spawned job is running (true) or ctx ends (false).
func (p *Producer) Wait(ctx context.Context) bool {
	if p == nil {
		return true
	}

	for {
		p.mu.Lock()
		if p.active == 0 {
			p.mu.Unlock()

			return true
		}
		idle := p.idle
		p.mu.Unlock()

		select {
		case <-idle:
		case <-ctx.Done():
			return false
		}
	}
}

func (p *Producer) begin() {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.active == 0 {
		p.idle = make(chan struct{})
	}
	p.active++
}

func (p *Producer) end() {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.active--
	if p.active == 0 {
		close(p.idle)
	}
}

func (p *Producer) run(job Job) {
	defer func() {
		if r := recover(); r != nil {
			p.debugf("Analyzer sidecar panicked, dropping: %v", r)
		}
	}()

	if job.WALGrace {
		time.Sleep(walGraceDelay)
	}

	timeout := job.Timeout
	if timeout <= 0 {
		timeout = defaultRunTimeout
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	logPath, partial, skip := resolveLog(job)
	if skip != "" {
		p.debugf("Analyzer sidecar skipped id=%s (%s)", job.InvocationID, skip)

		return
	}

	if partial != "" {
		p.debugf("Analyzer sidecar id=%s is log-only (%s)", job.InvocationID, partial)
	}

	runFn := p.runFn
	if runFn == nil {
		runFn = buildanalyzer.Run
	}

	report, warnings, err := runFn(ctx, logPath, buildanalyzer.RunOptions{
		DerivedDataPath: job.DerivedData,
		Scheme:          job.Scheme,
		Command:         job.Command,
		Partial:         partial,
	})
	if err != nil {
		p.debugf("Analyzer sidecar: analyze failed: %v", err)

		return
	}

	for _, w := range warnings {
		p.debugf("Analyzer sidecar warning: %v", w)
	}

	if err := p.Writer.Write(ctx, job.InvocationID, report); err != nil {
		p.debugf("Analyzer sidecar: write failed: %v", err)
	}
}

// resolveLog returns the log to analyze and its partial reason, or a skip reason.
func resolveLog(job Job) (string, buildanalyzer.PartialReason, string) {
	derivedData := job.DerivedData
	if derivedData == "" {
		derivedData = buildanalyzer.DerivedDataFromLogPath(job.LogPath)
	}

	if derivedData == "" {
		if job.LogPath == "" {
			return "", "", "no activity log"
		}

		return job.LogPath, "", ""
	}

	newest, err := buildanalyzer.MostRecentActivityLog(derivedData)
	if err != nil {
		return "", "", fmt.Sprintf("list activity logs: %v", err)
	}

	if newest == "" {
		return "", "", "no activity log under " + derivedData
	}

	logPath := job.LogPath
	if logPath == "" {
		logPath = newest
	}

	info, err := os.Stat(logPath)
	if err != nil {
		return "", "", fmt.Sprintf("stat activity log: %v", err)
	}

	if job.LogPath == "" && info.ModTime().Before(job.NotBefore) {
		return "", "", "newest activity log predates the run"
	}

	if filepath.Clean(logPath) != filepath.Clean(newest) || newerBuildData(derivedData, info.ModTime()) {
		return logPath, buildanalyzer.PartialNewerBuildData, ""
	}

	return logPath, "", ""
}

// newerBuildData reports whether a later build has written the manifest or build.db Run would join.
func newerBuildData(derivedData string, logModTime time.Time) bool {
	if manifest, err := buildanalyzer.LocateManifest(derivedData); err == nil && modifiedAfter(manifest, logModTime) {
		return true
	}

	db, err := buildanalyzer.LocateBuildDB(derivedData)

	return err == nil && modifiedAfter(db, logModTime.Add(buildDBSlack))
}

func modifiedAfter(path string, t time.Time) bool {
	if path == "" {
		return false
	}

	info, err := os.Stat(path)

	return err == nil && info.ModTime().After(t)
}

func (p *Producer) debugf(format string, args ...any) {
	if p.Logger != nil {
		p.Logger.Debugf(format, args...)
	}
}
