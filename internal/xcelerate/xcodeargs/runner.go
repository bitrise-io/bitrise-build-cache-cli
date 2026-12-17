package xcodeargs

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bitrise-io/go-utils/v2/log"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/xcelerate"
	execpkg "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/exec"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcactivitylog"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcelerate/xcodeversion"
)

type RunStats struct {
	StartTime        time.Time
	Success          bool
	Error            error
	ExitCode         int
	DurationMS       int64
	XcodeVersion     string
	XcodeBuildNumber string
	CacheStats       CompCacheStats
	// Signal killed xcodebuild; 0 if it exited or never started.
	Signal syscall.Signal
}

// Exit ends the wrapper as xcodebuild ended, by its killing signal too: xcodebuild dies by SIGTERM but exits 75 on SIGINT.
func (s *RunStats) Exit() {
	execpkg.DieBy(s.Signal)
	os.Exit(s.ExitCode)
}

type CompCacheStats struct {
	Hits       int64
	TotalTasks int64
	// CASErrors is what the compiler saw, which the proxy's own error count can't
	// replace: a lookup that never reaches the proxy is a CAS error here and
	// nothing there. Anomalous at any count — a cold cache misses cleanly.
	CASErrors int64
}

type DefaultRunner struct {
	logger             log.Logger
	config             xcelerate.Config
	logFile            io.Writer
	outputDrainTimeout time.Duration
}

// defaultOutputDrainTimeout bounds reading xcodebuild's output after it exits.
const defaultOutputDrainTimeout = 5 * time.Second

const shutdownGracePeriod = 15 * time.Second

const maxLineSize = 10 * 1024 * 1024

var casErrorLineRegex = regexp.MustCompile(`(?i)\bCAS error\b`)

type loglineCapturer func(line string)

func NewRunner(logger log.Logger, config xcelerate.Config, logFile io.Writer) *DefaultRunner {
	return &DefaultRunner{
		config:  config,
		logger:  logger,
		logFile: logFile,
	}
}

// Run adds env to the inherited environment.
//
// nolint: gosec
func (runner *DefaultRunner) Run(ctx context.Context, args []string, env []string) RunStats {
	xcodePath := runner.config.OriginalXcodebuildPath
	if xcodePath == "" {
		runner.logger.Warnf("no xcelerate xcode path specified, using default")
		xcodePath = xcelerate.DefaultXcodePath
	}

	runStats := RunStats{
		StartTime: time.Now(),
	}

	if err := runner.determineXcodeVersionAndBuildNumber(ctx, xcodePath, &runStats); err != nil {
		runner.logger.TErrorf("Failed to determine xcode version and build number: %+v", err)
	}

	runner.logger.TInfof("Running xcodebuild command: %s", strings.Join(append([]string{xcodePath}, args...), " "))

	capturer := runner.hitRateCapturer(&runStats)

	var outputMu sync.Mutex
	stdout := runner.newLineWriter(os.Stdout, &outputMu, capturer)
	stderr := runner.newLineWriter(os.Stderr, &outputMu, capturer)

	innerCmd := exec.CommandContext(ctx, xcodePath, args...)
	if len(env) > 0 {
		innerCmd.Env = append(os.Environ(), env...)
	}
	innerCmd.Stdin = os.Stdin
	innerCmd.Stdout = stdout
	innerCmd.Stderr = stderr
	innerCmd.WaitDelay = cmp.Or(runner.outputDrainTimeout, defaultOutputDrainTimeout)

	var waited time.Time
	stopInterrupt, err := runner.startWithInterruptForwarding(ctx, innerCmd)
	if err == nil {
		err = innerCmd.Wait()
		waited = time.Now()
		stopInterrupt()
		runner.logWaitAfterLastOutput(waited, stdout, stderr)
	}
	stdout.flush()
	stderr.flush()

	ended := time.Now()
	if stdout.cut || stderr.cut {
		runner.logger.Warnf("xcodebuild output still open %s after it exited; the rest was dropped", innerCmd.WaitDelay)
	}
	// The drain timer starts at xcodebuild's reaping; Wait reports it only on success, and an EOF racing it leaves no cut.
	if stdout.cut || stderr.cut || errors.Is(err, exec.ErrWaitDelay) {
		ended = waited.Add(-innerCmd.WaitDelay)
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}

	runStats.DurationMS = ended.Sub(runStats.StartTime).Milliseconds()
	if err != nil {
		runStats.Error = err
		runStats.Success = false

		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			runStats.ExitCode = execpkg.ShellExitCode(exitError.ProcessState)
			runStats.Signal = execpkg.TermSignal(exitError.ProcessState)
		} else {
			runStats.ExitCode = 1
		}
	} else {
		runStats.Success = true
	}

	return runStats
}

// logWaitAfterLastOutput must run after Wait, which joins the output copiers that set lastWrite.
func (runner *DefaultRunner) logWaitAfterLastOutput(waited time.Time, writers ...*lineWriter) {
	var last time.Time
	for _, w := range writers {
		if w.lastWrite.After(last) {
			last = w.lastWrite
		}
	}

	if !last.IsZero() {
		runner.logger.TDebugf("Finished waiting for xcodebuild %s after its last output", waited.Sub(last).Round(time.Millisecond))
	}
}

func (runner *DefaultRunner) hitRateCapturer(runStats *RunStats) loglineCapturer {
	return func(line string) {
		if casErrorLineRegex.MatchString(line) {
			runStats.CacheStats.CASErrors++
		}

		if !strings.HasPrefix(line, "note:") {
			return
		}

		matches := xcactivitylog.HitRateRegexp.FindStringSubmatch(line)
		if len(matches) >= 3 {
			hit := matches[1]
			if hitInt, err := strconv.ParseInt(hit, 10, 64); err == nil {
				runStats.CacheStats.Hits = hitInt
			} else {
				runner.logger.Warnf("Failed to parse cache stats hit count: %s", hit)
			}

			total := matches[2]
			if totalInt, err := strconv.ParseInt(total, 10, 64); err == nil {
				runStats.CacheStats.TotalTasks = totalInt
			} else {
				runner.logger.Warnf("Failed to parse cache stats total tasks: %s", total)
			}
		}
	}
}

func (runner *DefaultRunner) newLineWriter(terminal io.Writer, mu *sync.Mutex, capture loglineCapturer) *lineWriter {
	return &lineWriter{
		terminal:   terminal,
		logFile:    runner.logFile,
		capture:    capture,
		timestamps: runner.config.XcodebuildTimestamps && !runner.config.Silent,
		mu:         mu,
	}
}

// startWithInterruptForwarding starts cmd and forwards it the first termination signal until stop.
func (runner *DefaultRunner) startWithInterruptForwarding(ctx context.Context, cmd *exec.Cmd) (func(), error) {
	// Trapped before Start: a signal between Start and Notify would kill the wrapper and could orphan xcodebuild.
	sig := make(chan os.Signal, 1)
	sigs := trappableSignals()
	if len(sigs) > 0 {
		signal.Notify(sig, sigs...)
	}
	signal.Stop(postRunQuit)

	// Each hand-over overlaps, so a SIGQUIT during one never reaches Go's own handler.
	restore := func() {
		if slices.Contains(sigs, os.Signal(syscall.SIGQUIT)) {
			exitOnPostRunQuit()
		}
		signal.Stop(sig)
	}

	if err := cmd.Start(); err != nil {
		restore()

		return nil, err //nolint:wrapcheck // reported as xcodebuild's own launch error
	}

	ctx, cancelForward := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)

		runner.forwardSignals(ctx, cmd.Process, sig)
	}()

	return func() {
		restore()
		cancelForward()
		<-done
	}, nil
}

// trappableSignals leaves out a signal the wrapper started ignoring, as SIGHUP under nohup, so xcodebuild inherits the ignore.
func trappableSignals() []os.Signal {
	var sigs []os.Signal
	for _, s := range []os.Signal{syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT} {
		if !signal.Ignored(s) {
			sigs = append(sigs, s)
		}
	}

	return sigs
}

// forwardSignals forwards the first signal to process, drops later ones while it lives, and re-raises one on the wrapper once it is reaped.
func (runner *DefaultRunner) forwardSignals(ctx context.Context, process *os.Process, sig chan os.Signal) {
	forwarded := false
	for {
		code, ok := nextSignal(ctx, sig)
		if !ok {
			return
		}

		probe := code
		if forwarded {
			probe = syscall.Signal(0)
		}

		err := process.Signal(probe)
		if errors.Is(err, os.ErrProcessDone) {
			// A first signal lands here too if xcodebuild was reaped first, ending the wrapper before its post-run work.
			signal.Stop(sig)
			if s, ok := code.(syscall.Signal); ok {
				reraise(s)
			}

			return
		}

		if forwarded {
			continue
		}
		forwarded = true

		go runner.killAfterGracePeriod(ctx, process)

		runner.logger.TInfof("Signalling xcodebuild to terminate with code: %s", code.String())
		if err != nil {
			runner.logger.Errorf("Graceful shutdown failed: %+v", err)
		}
	}
}

// reraise ends the wrapper by s, or with a shell's 128+s where it cannot die by s.
func reraise(s syscall.Signal) {
	execpkg.DieBy(s)
	os.Exit(128 + int(s))
}

//nolint:gochecknoglobals
var (
	postRunQuit     = make(chan os.Signal, 1)
	postRunQuitOnce sync.Once
)

// exitOnPostRunQuit ends the wrapper by 131 on a SIGQUIT after a run, which Go's own handler would turn into a dump and exit 2.
func exitOnPostRunQuit() {
	postRunQuitOnce.Do(func() {
		go func() {
			<-postRunQuit
			reraise(syscall.SIGQUIT)
		}()
	})
	signal.Notify(postRunQuit, syscall.SIGQUIT)
}

// nextSignal prefers a pending signal over cancellation, so one caught while stop runs still ends the wrapper.
func nextSignal(ctx context.Context, sig <-chan os.Signal) (os.Signal, bool) {
	select {
	case code := <-sig:
		return code, true
	case <-ctx.Done():
	}

	select {
	case code := <-sig:
		return code, true
	default:
		return nil, false
	}
}

func (runner *DefaultRunner) killAfterGracePeriod(ctx context.Context, process *os.Process) {
	grace := time.NewTimer(shutdownGracePeriod)
	defer grace.Stop()

	select {
	case <-ctx.Done():
		return
	case <-grace.C:
	}

	// Stop comes only after the output drain, so the process may be long reaped.
	err := process.Kill()
	if errors.Is(err, os.ErrProcessDone) {
		return
	}

	runner.logger.Errorf("Graceful shutdown timed out... forcing exit.")
	if err != nil {
		runner.logger.Errorf("Failed to kill process: %+v", err)
	}
}

func (runner *DefaultRunner) determineXcodeVersionAndBuildNumber(ctx context.Context, xcodebuild string, runStats *RunStats) error {
	runner.logger.TDebugf("Checking xcodebuild version and build number: %s -version", xcodebuild)

	cmdFunc := func(name string, args ...string) (string, error) {
		out, err := exec.CommandContext(ctx, name, args...).Output()

		return string(out), err
	}

	version, buildNumber, err := xcodeversion.Resolve(ctx, xcodebuild, cmdFunc)
	if err != nil {
		return fmt.Errorf("resolve xcode version: %w", err)
	}

	runStats.XcodeVersion = version
	runStats.XcodeBuildNumber = buildNumber

	return nil
}

type lineWriter struct {
	terminal   io.Writer
	logFile    io.Writer
	capture    loglineCapturer
	timestamps bool
	// mu, shared with the other stream's writer, guards only capture and logFile, so a stalled terminal stalls just its own stream.
	mu        *sync.Mutex
	buf       []byte
	lastWrite time.Time
	// cut is set when the WaitDelay closed the pipe before EOF.
	cut bool
	// forcedBreak marks a line emitted at maxLineSize, so its own newline is not taken for a blank line.
	forcedBreak bool
}

// ReadFrom sees the pipe closed under the output copier, which Wait reports only for a successful run.
func (w *lineWriter) ReadFrom(r io.Reader) (int64, error) {
	n, err := io.Copy(struct{ io.Writer }{w}, r)
	w.cut = errors.Is(err, os.ErrClosed)

	return n, err //nolint:wrapcheck // stands in for the copier's own io.Copy
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.lastWrite = time.Now()
	n := len(p)
	if w.forcedBreak {
		// buf holds a '\r' that may start the forced line's CRLF until the next byte shows whether it does.
		if len(w.buf) == 0 && len(p) > 0 && p[0] == '\r' {
			w.buf = append(w.buf, '\r')
			p = p[1:]
		}
		if len(p) > 0 {
			if p[0] == '\n' {
				w.buf = w.buf[:0]
				p = p[1:]
			}
			w.forcedBreak = false
		}
	}
	w.buf = append(w.buf, p...)

	rest := w.buf
	for {
		i := bytes.IndexByte(rest, '\n')
		if i < 0 {
			break
		}

		w.emit(rest[:i])
		rest = rest[i+1:]
	}

	if len(rest) >= maxLineSize {
		w.emit(rest)
		rest = nil
		w.forcedBreak = true
	}

	w.buf = append(w.buf[:0], rest...)

	return n, nil
}

// flush emits an unterminated last line; a '\r' held after a forced break ends that line, as a trailing '\r' does any line.
func (w *lineWriter) flush() {
	if len(w.buf) > 0 && !w.forcedBreak {
		w.emit(w.buf)
		w.buf = w.buf[:0]
	}
}

func (w *lineWriter) emit(raw []byte) {
	line := string(bytes.TrimSuffix(raw, []byte{'\r'}))
	text := line + "\n"
	if w.timestamps {
		text = fmt.Sprintf("[%s] %s\n", time.Now().Format("15:04:05"), line)
	}

	w.mu.Lock()
	w.capture(line)
	if w.logFile != nil {
		_, _ = io.WriteString(w.logFile, text)
	}
	w.mu.Unlock()

	_, _ = io.WriteString(w.terminal, text)
}
