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
	// NotBefore skips the job when LogPath is empty and the newest log predates it.
	NotBefore time.Time
	Scheme    string
	Command   string
	// WALGrace delays the run by walGraceDelay.
	WALGrace bool
	// Timeout bounds the run and the write; zero means 60 s.
	Timeout time.Duration
	// SkipUpload still writes the sidecar.
	SkipUpload bool
}

// Producer runs buildanalyzer.Run off-thread and writes the Report as a
// sidecar. Spawn and Wait are safe on a nil Producer.
type Producer struct {
	Writer *Writer
	// Uploader, when set, also uploads each Report.
	Uploader *Uploader
	Logger   log.Logger

	runFn func(ctx context.Context, logPath string, opts buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error)

	mu     sync.Mutex
	active int
	idle   chan struct{}
}

// NewProducer returns a Producer writing under p.
func NewProducer(p paths.Paths, logger log.Logger) *Producer {
	return &Producer{Writer: NewWriter(p, logger), Logger: logger}
}

// StopUploadsBy cuts off uploads still running at deadline and skips later ones.
func (p *Producer) StopUploadsBy(deadline time.Time) {
	if p != nil && p.Uploader != nil {
		p.Uploader.StopBy(deadline)
	}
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

	target, skip := resolveLog(job)
	if skip != "" {
		p.debugf("Analyzer sidecar skipped id=%s (%s)", job.InvocationID, skip)

		return
	}

	runFn := p.runFn
	if runFn == nil {
		runFn = buildanalyzer.Run
	}

	report, warnings, err := runFn(ctx, target.path, buildanalyzer.RunOptions{
		DerivedDataPath: job.DerivedData,
		Scheme:          job.Scheme,
		Command:         job.Command,
		Partial:         target.partial,
		FallbackPartial: target.fallbackPartial,
	})
	if err != nil {
		p.debugf("Analyzer sidecar: analyze failed: %v", err)

		return
	}

	if report.Partial != "" {
		p.debugf("Analyzer sidecar id=%s is partial (%s)", job.InvocationID, report.Partial)
	}

	for _, w := range warnings {
		p.debugf("Analyzer sidecar warning: %v", w)
	}

	if err := p.Writer.Write(ctx, job.InvocationID, report); err != nil {
		p.debugf("Analyzer sidecar: write failed: %v", err)
	}

	if p.Uploader == nil {
		return
	}

	if job.SkipUpload {
		p.debugf("Invocation details upload skipped id=%s (invocation not saved)", job.InvocationID)

		return
	}

	p.Uploader.Upload(ctx, job.InvocationID, report)
}

// logTarget is the log to analyze and the partial reasons for its Run.
type logTarget struct {
	path            string
	partial         buildanalyzer.PartialReason
	fallbackPartial buildanalyzer.PartialReason
}

// resolveLog returns the log to analyze, or a skip reason.
func resolveLog(job Job) (logTarget, string) {
	derivedData := job.DerivedData
	if derivedData == "" {
		derivedData = buildanalyzer.DerivedDataFromLogPath(job.LogPath)
	}

	if derivedData == "" {
		if job.LogPath == "" {
			return logTarget{}, "no activity log"
		}

		return logTarget{path: job.LogPath}, ""
	}

	newest, err := buildanalyzer.MostRecentActivityLog(derivedData)
	if err != nil {
		return logTarget{}, fmt.Sprintf("list activity logs: %v", err)
	}

	if newest == "" {
		return logTarget{}, "no activity log under " + derivedData
	}

	logPath := job.LogPath
	if logPath == "" {
		logPath = newest
	}

	info, err := os.Stat(logPath)
	if err != nil {
		return logTarget{}, fmt.Sprintf("stat activity log: %v", err)
	}

	if job.LogPath == "" && predates(info.ModTime(), job.NotBefore) {
		return logTarget{}, "newest activity log predates the run"
	}

	target := logTarget{path: logPath}

	switch {
	case filepath.Clean(logPath) != filepath.Clean(newest) || newerBuildDB(derivedData, info.ModTime()):
		target.partial = buildanalyzer.PartialNewerBuildData
	case newerManifest(derivedData, info.ModTime()):
		target.fallbackPartial = buildanalyzer.PartialNewerBuildData
	}

	return target, ""
}

// newerBuildDB reports whether a later build has written build.db, which every build description shares.
func newerBuildDB(derivedData string, logModTime time.Time) bool {
	db, err := buildanalyzer.LocateBuildDB(derivedData)

	return err == nil && modifiedAfter(db, logModTime.Add(buildDBSlack))
}

// newerManifest reports whether a later build has written the newest manifest.
func newerManifest(derivedData string, logModTime time.Time) bool {
	manifest, err := buildanalyzer.LocateManifest(derivedData)

	return err == nil && modifiedAfter(manifest, logModTime)
}

// predates compares a whole-second mtime, as HFS+ stamps, against notBefore's second, and any other mtime exactly.
func predates(mtime, notBefore time.Time) bool {
	if mtime.Nanosecond() == 0 {
		notBefore = notBefore.Truncate(time.Second)
	}

	return mtime.Before(notBefore)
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
