package analyzersidecar

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bitrise-io/go-utils/v2/log"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/utils"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
)

// buildDBGraceDelay gives the build service a moment to finish writing build.db
// after Xcode seals the manifest.
const buildDBGraceDelay = 250 * time.Millisecond

const defaultRunTimeout = 60 * time.Second

// maxConcurrentRuns bounds memory: a run holds its whole log and build.db.
const maxConcurrentRuns = 2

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
	// BuildDBGrace delays the run by buildDBGraceDelay.
	BuildDBGrace bool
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
	slots  chan struct{}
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
	if p.slots == nil {
		p.slots = make(chan struct{}, maxConcurrentRuns)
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

	if job.BuildDBGrace {
		time.Sleep(buildDBGraceDelay)
	}

	timeout := job.Timeout
	if timeout <= 0 {
		timeout = defaultRunTimeout
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	select {
	case p.slots <- struct{}{}:
		defer func() { <-p.slots }()
	case <-ctx.Done():
		p.debugf("Analyzer sidecar id=%s dropped: no free run slot within %s", job.InvocationID, timeout)

		return
	}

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
		DerivedDataPath:   job.DerivedData,
		SnapshotStoreRoot: p.snapshotRoot(),
		Scheme:            job.Scheme,
		Command:           job.Command,
		Partial:           target.partial,
		FallbackPartial:   target.fallbackPartial,
		BuildDBNotAfter:   target.buildDBNotAfter,
	})
	if err != nil {
		p.debugf("Analyzer sidecar id=%s: analyze failed: %s", job.InvocationID, describe(err))

		return
	}

	if report.Partial != "" {
		p.debugf("Analyzer sidecar id=%s is partial (%s)", job.InvocationID, report.Partial)
	}

	for _, w := range warnings {
		p.debugf("Analyzer sidecar id=%s warning: %s", job.InvocationID, describe(w))
	}

	timedOut := slices.ContainsFunc(warnings, func(w error) bool { return errors.Is(w, context.DeadlineExceeded) })
	if timedOut && slices.Contains(report.Unjoined, "build.db") {
		p.infof("Analyzer sidecar id=%s: build.db classification timed out; the report has no execution reasons", job.InvocationID)
	}

	if err := p.Writer.Write(ctx, job.InvocationID, report); err != nil {
		p.debugf("Analyzer sidecar id=%s: write failed: %s", job.InvocationID, describe(err))
	}
}

// describe keeps Go's deadline text out of the logs, where e2e gates read it as a proxy timeout.
func describe(err error) string {
	return strings.ReplaceAll(err.Error(), context.DeadlineExceeded.Error(), "timed out")
}

// logTarget is the log to analyze and the partial reasons for its Run.
type logTarget struct {
	path            string
	partial         buildanalyzer.PartialReason
	fallbackPartial buildanalyzer.PartialReason
	buildDBNotAfter time.Time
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

	target := logTarget{path: logPath, buildDBNotAfter: info.ModTime().Add(buildDBSlack)}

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

func (p *Producer) snapshotRoot() string {
	if p.Writer == nil {
		return ""
	}

	return buildanalyzer.ResolveSnapshotRoot("", utils.AllEnvs(), p.Writer.Paths)
}

func (p *Producer) infof(format string, args ...any) {
	if p.Logger != nil {
		p.Logger.Infof(format, args...)
	}
}

func (p *Producer) debugf(format string, args ...any) {
	if p.Logger != nil {
		p.Logger.Debugf(format, args...)
	}
}
