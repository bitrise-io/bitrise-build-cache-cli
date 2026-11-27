package xcodeargs

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bitrise-io/go-utils/v2/log"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/xcelerate"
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
	logger  log.Logger
	config  xcelerate.Config
	logFile io.Writer
}

var casErrorLineRegex = regexp.MustCompile(`(?i)\bCAS error\b`)

type loglineCapturer func(line string)

func NewRunner(logger log.Logger, config xcelerate.Config, logFile io.Writer) *DefaultRunner {
	return &DefaultRunner{
		config:  config,
		logger:  logger,
		logFile: logFile,
	}
}

// nolint: gosec
func (runner *DefaultRunner) Run(ctx context.Context, args []string) RunStats {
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

	innerCmd := exec.CommandContext(ctx, xcodePath, args...)
	innerCmd.Stdin = os.Stdin
	var wg sync.WaitGroup
	runner.setupOutputPipes(ctx, innerCmd, &wg, capturer)

	stopInterrupt, err := runner.startWithInterruptForwarding(ctx, innerCmd)
	if err == nil {
		err = innerCmd.Wait()
		stopInterrupt()
	}
	wg.Wait()

	duration := time.Since(runStats.StartTime)

	runStats.DurationMS = duration.Milliseconds()
	if err != nil {
		runStats.Error = err
		runStats.Success = false

		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			runStats.ExitCode = exitError.ExitCode()
		} else {
			runStats.ExitCode = 1
		}
	} else {
		runStats.Success = true
	}

	return runStats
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

func (runner *DefaultRunner) setupOutputPipes(ctx context.Context,
	cmd *exec.Cmd,
	wg *sync.WaitGroup,
	capturer loglineCapturer,
) {
	stdOutReader, err := cmd.StdoutPipe()
	if err != nil {
		runner.logger.Errorf("Failed to get stdout pipe: %v", err)
		cmd.Stdout = os.Stdout
	} else {
		wg.Add(1)
		go func() {
			var out io.Writer
			if runner.logFile != nil {
				out = io.MultiWriter(os.Stdout, runner.logFile)
			} else {
				out = os.Stdout
			}
			runner.streamOutput(ctx, stdOutReader, out, capturer)
			wg.Done()
		}()
	}
	stdErrReader, err := cmd.StderrPipe()
	if err != nil {
		runner.logger.Errorf("Failed to get stderr pipe: %v", err)
		cmd.Stderr = os.Stderr
	} else {
		wg.Add(1)
		go func() {
			var out io.Writer
			if runner.logFile != nil {
				out = io.MultiWriter(os.Stderr, runner.logFile)
			} else {
				out = os.Stderr
			}
			runner.streamOutput(ctx, stdErrReader, out, capturer)
			wg.Done()
		}()
	}
}

// startWithInterruptForwarding starts cmd and forwards it the first termination signal until stop restores the default handling.
func (runner *DefaultRunner) startWithInterruptForwarding(ctx context.Context, cmd *exec.Cmd) (func(), error) {
	// Trapped before Start: a signal between Start and Notify would kill the wrapper and could orphan xcodebuild.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT)

	if err := cmd.Start(); err != nil {
		signal.Stop(sig)

		return nil, err //nolint:wrapcheck // reported as xcodebuild's own launch error
	}

	ctx, cancelForward := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)

		var code os.Signal
		select {
		case <-ctx.Done():
			return
		case code = <-sig:
		}

		// Shutdown signal with grace period of 15 seconds
		shutdownCtx, cancel := context.WithTimeout(ctx, 15*time.Second)

		go func() {
			defer cancel()
			select {
			case <-ctx.Done():
				return
			case <-shutdownCtx.Done():
			}

			if errors.Is(shutdownCtx.Err(), context.DeadlineExceeded) {
				runner.logger.Errorf("Graceful shutdown timed out... forcing exit.")
				killErr := cmd.Process.Kill()
				if killErr != nil {
					runner.logger.Errorf("Failed to kill process: %+v", killErr)
				}
			}
		}()

		runner.logger.TInfof("Signalling xcodebuild to terminate with code: %s", code.String())
		err := cmd.Process.Signal(code)
		if err != nil && !errors.Is(err, os.ErrProcessDone) {
			runner.logger.Errorf("Graceful shutdown failed: %+v", err)
		}
	}()

	return func() {
		signal.Stop(sig)
		cancelForward()
		<-done
	}, nil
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

func (runner *DefaultRunner) streamOutput(ctx context.Context,
	reader io.ReadCloser,
	writer io.Writer,
	capturer loglineCapturer,
) {
	scanner := bufio.NewScanner(reader)
	const maxTokenSize = 10 * 1024 * 1024
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, maxTokenSize)
	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return
		default:
		}

		line := scanner.Text()

		capturer(line)

		if runner.config.XcodebuildTimestamps && !runner.config.Silent {
			timestamp := time.Now().Format("15:04:05")
			line = fmt.Sprintf("[%s] %s", timestamp, line)
		}

		//nolint: errcheck
		fmt.Fprintf(writer, "%s\n", line)
	}

	// ignore error from scanner.Err()
	// when upstream reader is closed, scanner will return an error
	// which is not relevant in this context (command will close them on finish)
	//
	if err := scanner.Err(); err != nil &&
		!errors.Is(err, io.EOF) &&
		!errors.Is(err, context.Canceled) &&
		!errors.Is(err, os.ErrClosed) {
		runner.logger.Errorf("Failed to read from output stream: %v", err)
	}
}
