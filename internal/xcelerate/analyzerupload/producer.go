// Package analyzerupload analyzes an invocation's build and uploads its redacted Report as the invocation's details — see docs/xcode-build-analyzer.md.
package analyzerupload

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/bitrise-io/go-utils/v2/log"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/buildanalyzer/activitylog"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/prefixmap"
)

const (
	defaultAnalysisBudget = 60 * time.Second
	defaultUploadBudget   = 20 * time.Second
	// maxConcurrentJobs bounds memory: a job holds its Report, the redacted copy and the gzipped body until its upload ends.
	maxConcurrentJobs = 2
)

// Budgets bound a job's analysis, counted from Spawn, and its upload, counted from the upload's start; zero or less is 60 s and 20 s.
type Budgets struct {
	Analysis time.Duration
	Upload   time.Duration
}

// Job is one invocation's build to analyze and upload as that invocation's details.
type Job struct {
	// InvocationID is the invocation the host saved; empty skips the job.
	InvocationID string
	// LogPath is the build's xcactivitylog, skipped when missing or Run cannot read it; empty picks the newest under Roots.DerivedDataPath.
	LogPath string
	// NotBefore, when LogPath is empty, skips a newest log that predates it: a previous build's.
	NotBefore time.Time
	// Roots go to Run as they are; Roots.Home, or the process's home when empty, is also the home redaction scrubs.
	Roots   prefixmap.Roots
	Scheme  string
	Command string
}

type runFunc func(ctx context.Context, logPath string, opts buildanalyzer.RunOptions) (buildanalyzer.Report, []error, error)

// Producer analyzes and uploads Jobs off the host's path; a process builds one, which its hosts share. A nil Producer runs nothing; a zero Producer is not usable.
type Producer struct {
	client  detailsPutter
	envs    map[string]string
	home    string
	logger  log.Logger
	budgets Budgets
	runFn   runFunc
	slots   chan struct{}

	// stopCtx ends at StopBy's deadline; every job's analysis, slot wait and upload derive from it.
	stopCtx    context.Context //nolint:containedctx
	stopCancel context.CancelFunc

	mu        sync.Mutex
	active    int
	idle      chan struct{}
	stopAt    time.Time
	stopTimer *time.Timer
}

// NewProducer masks the values of the envs EnvSecretKeyList names in every upload; client and logger must not be nil.
func NewProducer(client detailsPutter, envs map[string]string, logger log.Logger, budgets Budgets) *Producer {
	if budgets.Analysis <= 0 {
		budgets.Analysis = defaultAnalysisBudget
	}
	if budgets.Upload <= 0 {
		budgets.Upload = defaultUploadBudget
	}

	logger.Debugf("Invocation details: masking %d declared secret values", NewRedactor(envs, "").SecretValueCount())

	// Run falls back to the same home for a Job without Roots.Home.
	home, _ := os.UserHomeDir()
	stopCtx, stopCancel := context.WithCancel(context.Background())

	return &Producer{
		client:     client,
		envs:       maps.Clone(envs),
		home:       home,
		logger:     logger,
		budgets:    budgets,
		runFn:      buildanalyzer.Run,
		slots:      make(chan struct{}, maxConcurrentJobs),
		stopCtx:    stopCtx,
		stopCancel: stopCancel,
	}
}

// Spawn analyzes and uploads job on a new goroutine, without blocking; its analysis budget starts now, a wait for a free slot included.
func (p *Producer) Spawn(job Job) {
	if p == nil {
		return
	}

	analysisDeadline := time.Now().Add(p.budgets.Analysis)
	p.begin()

	go p.run(job, analysisDeadline)
}

// Wait blocks until no spawned job is left (true) or ctx ends (false).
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

// Private — one job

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

func (p *Producer) run(job Job, analysisDeadline time.Time) {
	defer p.end()
	defer p.recoverPanic(job.InvocationID)

	id := job.InvocationID
	if id == "" {
		p.logger.Debugf("Invocation details skipped: no invocation ID")

		return
	}

	if p.stopped() {
		p.logSkippedPastDeadline(id)

		return
	}

	logPath, skip := resolveLog(job)
	if skip.class != "" {
		p.logSkipped(id, skip)

		return
	}

	ctx, cancel := context.WithDeadline(p.stopCtx, analysisDeadline)
	defer cancel()

	select {
	case p.slots <- struct{}{}:
		defer func() { <-p.slots }()
	case <-ctx.Done():
	}
	// A slot freeing as the deadline passes can win the select.
	if err := ctx.Err(); err != nil {
		if p.cutOff(err) {
			p.logSkippedPastDeadline(id)
		} else {
			p.logSkipped(id, skipReason{"no free analysis slot", fmt.Sprintf("no free analysis slot within %s", p.budgets.Analysis)})
		}

		return
	}

	start := time.Now()
	report, warnings, err := p.runFn(ctx, logPath, buildanalyzer.RunOptions{Roots: job.Roots, Scheme: job.Scheme, Command: job.Command})
	for _, w := range warnings {
		p.logger.Debugf("Invocation details analysis warning id=%s: %s", id, describe(w))
	}
	switch {
	case p.cutOff(err):
		p.logSkippedPastDeadline(id)

		return
	case err != nil:
		p.logSkipped(id, skipReason{skipAnalysisFailed, "analysis failed: " + describe(err)})

		return
	case report.Partial == buildanalyzer.PartialLogUnreadable:
		p.logSkipped(id, skipReason{skipUnreadable, "the analysis could not read the build log " + logPath})

		return
	case report.Partial == buildanalyzer.PartialLogTimeout:
		p.logSkipped(id, skipReason{skipAnalysisFailed, "the analysis ran out of time reading the build log " + logPath})

		return
	}

	elapsed := time.Since(start).Round(time.Millisecond)
	if report.Partial != "" {
		p.logger.Debugf("Invocation details analyzed id=%s in %s (partial: %s)", id, elapsed, report.Partial)
	} else {
		p.logger.Debugf("Invocation details analyzed id=%s in %s", id, elapsed)
	}

	p.upload(id, report, NewRedactor(p.envs, cmp.Or(job.Roots.Home, p.home)))
}

// recoverPanic keeps the panic value out of the Warn line, as it can hold host paths.
func (p *Producer) recoverPanic(invocationID string) {
	r := recover()
	if r == nil {
		return
	}

	p.logger.Warnf("Invocation details job panicked id=%s", invocationID)
	p.logger.Debugf("Invocation details panic id=%s: %v\n%s", invocationID, r, debug.Stack())
}

// skipReason's class is logged at Info, so it must not name a host path; detail goes to Debug.
type skipReason struct {
	class, detail string
}

func (p *Producer) logSkipped(invocationID string, skip skipReason) {
	p.logger.Infof("Invocation details skipped id=%s: %s", invocationID, skip.class)
	p.logger.Debugf("Invocation details skipped id=%s: %s", invocationID, skip.detail)
}

const (
	skipNoLog          = "no build log"
	skipUnreadable     = "build log missing or unreadable"
	skipAnalysisFailed = "analysis failed"
)

// resolveLog returns the log to analyze, or why the job is skipped.
func resolveLog(job Job) (string, skipReason) {
	dd := job.Roots.DerivedDataPath
	switch {
	case job.LogPath != "":
		if _, err := os.Stat(job.LogPath); err != nil {
			return "", skipReason{skipUnreadable, "stat the build log: " + err.Error()}
		}

		return job.LogPath, skipReason{}
	case dd == "":
		return "", skipReason{skipNoLog, "no build log or DerivedData"}
	}

	newest, err := activitylog.MostRecent(dd)
	switch {
	case err != nil:
		return "", skipReason{skipNoLog, "find the newest build log: " + err.Error()}
	case newest == "":
		return "", skipReason{skipNoLog, "no build log under " + dd}
	}

	info, err := os.Stat(newest)
	switch {
	case err != nil:
		return "", skipReason{skipUnreadable, "stat the newest build log: " + err.Error()}
	case predates(info.ModTime(), job.NotBefore):
		return "", skipReason{"build log predates the build", "the newest build log predates the build: " + newest}
	}

	return newest, skipReason{}
}

// predates compares a whole-second mtime, as HFS+ stamps, against notBefore's second, and any other mtime exactly.
func predates(mtime, notBefore time.Time) bool {
	if mtime.Nanosecond() == 0 {
		notBefore = notBefore.Truncate(time.Second)
	}

	return mtime.Before(notBefore)
}

// describe keeps Go's deadline text out of the logs, where e2e gates read it as a proxy timeout.
func describe(err error) string {
	return strings.ReplaceAll(err.Error(), context.DeadlineExceeded.Error(), "timed out")
}
