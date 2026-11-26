package analyzersidecar

import (
	"context"
	"fmt"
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

// Job is one analyzer run whose Report lands as InvocationID's sidecar.
type Job struct {
	InvocationID string
	// LogPath is the build's xcactivitylog; empty picks the newest one under DerivedData.
	LogPath     string
	DerivedData string
	Scheme      string
	Command     string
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

	logPath, skip := resolveLogPath(job)
	if skip != "" {
		p.debugf("Analyzer sidecar skipped id=%s (%s)", job.InvocationID, skip)

		return
	}

	runFn := p.runFn
	if runFn == nil {
		runFn = buildanalyzer.Run
	}

	report, warnings, err := runFn(ctx, logPath, buildanalyzer.RunOptions{
		DerivedDataPath: job.DerivedData,
		Scheme:          job.Scheme,
		Command:         job.Command,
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

// resolveLogPath returns the log to analyze, or a skip reason. Run joins the
// DerivedData's newest manifest and build.db, so a log that is no longer the
// newest there would be paired with a later build's data.
func resolveLogPath(job Job) (string, string) {
	derivedData := job.DerivedData
	if derivedData == "" {
		derivedData = buildanalyzer.DerivedDataFromLogPath(job.LogPath)
	}

	if derivedData == "" {
		if job.LogPath == "" {
			return "", "no activity log"
		}

		return job.LogPath, ""
	}

	newest, err := buildanalyzer.MostRecentActivityLog(derivedData)
	if err != nil || newest == "" {
		return "", fmt.Sprintf("no activity log under %s: %v", derivedData, err)
	}

	if job.LogPath != "" && filepath.Clean(job.LogPath) != filepath.Clean(newest) {
		return "", "superseded by " + newest
	}

	return newest, ""
}

func (p *Producer) debugf(format string, args ...any) {
	if p.Logger != nil {
		p.Logger.Debugf(format, args...)
	}
}
