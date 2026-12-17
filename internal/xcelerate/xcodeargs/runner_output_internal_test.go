//go:build unit

package xcodeargs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/config/xcelerate"
)

const (
	outputChildEnv      = "XCODEARGS_OUTPUT_CHILD"
	outputHandoffEnv    = "XCODEARGS_OUTPUT_HANDOFF"
	outputLines         = 50
	hitRateLine         = "note: 7 hits / 9 cacheable tasks"
	casErrorLine        = "warning: CAS error: deadlineExceeded(connectionError: nil)"
	childPIDFile        = "child.pid"
	firstLineLoggedFile = "first-line-logged"
	lastLineLoggedFile  = "last-line-logged"
)

// The log holds the first line until the child is reaped: the rest, still in the pipe, arrives only if Run reads to EOF.
func TestRun_ReadsAllOutputOfAnExitedCommand(t *testing.T) {
	if os.Getenv(outputChildEnv) == "lines" {
		handoff := os.Getenv(outputHandoffEnv)
		_ = os.WriteFile(filepath.Join(handoff, childPIDFile), []byte(strconv.Itoa(os.Getpid())), 0o600)
		fmt.Fprintln(os.Stdout, "line 0")
		waitForFile(filepath.Join(handoff, firstLineLoggedFile))
		for i := 1; i < outputLines; i++ {
			fmt.Fprintf(os.Stdout, "line %d\n", i)
			fmt.Fprintln(os.Stdout, casErrorLine)
			fmt.Fprintln(os.Stderr, casErrorLine)
		}
		fmt.Fprintln(os.Stdout, hitRateLine)
		os.Exit(0)
	}

	handoff := t.TempDir()
	t.Setenv(outputChildEnv, "lines")
	t.Setenv(outputHandoffEnv, handoff)
	logFile := &lineLog{onFirstWrite: func() {
		pid, err := os.ReadFile(filepath.Join(handoff, childPIDFile))
		assert.NoError(t, err)
		assert.NoError(t, os.WriteFile(filepath.Join(handoff, firstLineLoggedFile), nil, 0o600))
		waitReaped(t, string(pid))
	}}

	stats := newChildRunner(t, logFile).Run(t.Context(), []string{"-test.run=^" + t.Name() + "$"})

	require.NoError(t, stats.Error)
	want := make([]string, 0, outputLines+1)
	for i := range outputLines {
		want = append(want, fmt.Sprintf("line %d", i))
	}
	want = append(want, hitRateLine)
	lines := logFile.lines()
	assert.Equal(t, want, without(lines, casErrorLine))
	assert.Len(t, lines, len(want)+2*(outputLines-1))
	assert.Equal(t, int64(7), stats.CacheStats.Hits)
	assert.Equal(t, int64(9), stats.CacheStats.TotalTasks)
	assert.Equal(t, int64(2*(outputLines-1)), stats.CacheStats.CASErrors, "both streams count into the same stats")
}

func TestRun_ReturnsWhenADescendantHoldsTheOutputOpen(t *testing.T) {
	if os.Getenv(outputChildEnv) == "holder" {
		holdOutputAndExit(0, hitRateLine)
	}

	run := runHoldingOutput(t, "holder", hitRateLine)

	assert.Less(t, run.elapsed, 5*time.Second, "Run must stop reading the output after the drain timeout")
	require.NoError(t, run.stats.Error, "a held-open output must not fail a successful build")
	assert.True(t, run.stats.Success)
	assert.Equal(t, int64(7), run.stats.CacheStats.Hits)
	assert.Len(t, run.logs.warnings, 1, "the dropped output must be reported")
	assert.GreaterOrEqual(t, run.logs.waitAfterLastOutput(t), heldOutputDrainTimeout)
	run.assertDurationLeavesOutTheDrain(t)
}

// Wait reports the drain timeout only for a successful run.
func TestRun_WarnsAboutDroppedOutputOfAFailedCommand(t *testing.T) {
	const failedLine = "** BUILD FAILED **"
	if os.Getenv(outputChildEnv) == "failing-holder" {
		holdOutputAndExit(65, failedLine)
	}

	run := runHoldingOutput(t, "failing-holder", failedLine)

	assert.Equal(t, 65, run.stats.ExitCode)
	require.Len(t, run.logs.warnings, 1, "the dropped output must be reported")
	assert.Contains(t, run.logs.warnings[0], "output still open")
	run.assertDurationLeavesOutTheDrain(t)
}

func TestLineWriter_SplitsWritesIntoLines(t *testing.T) {
	var out bytes.Buffer
	var captured []string
	w := &lineWriter{terminal: &out, capture: func(line string) { captured = append(captured, line) }, mu: &sync.Mutex{}}

	for _, chunk := range []string{"first\r", "\nsec", "ond\n\nlast"} {
		n, err := w.Write([]byte(chunk))
		require.NoError(t, err)
		assert.Equal(t, len(chunk), n)
	}
	assert.Equal(t, []string{"first", "second", ""}, captured)

	w.flush()
	assert.Equal(t, []string{"first", "second", "", "last"}, captured)
	assert.Equal(t, "first\nsecond\n\nlast\n", out.String())
}

func TestLineWriter_TimestampsOnlyTheWrittenLine(t *testing.T) {
	var out, logFile bytes.Buffer
	var captured []string
	w := &lineWriter{terminal: &out, logFile: &logFile, capture: func(line string) { captured = append(captured, line) }, timestamps: true, mu: &sync.Mutex{}}

	_, err := w.Write([]byte(hitRateLine + "\n"))
	require.NoError(t, err)

	assert.Equal(t, []string{hitRateLine}, captured)
	assert.Regexp(t, `^\[\d{2}:\d{2}:\d{2}\] `+regexp.QuoteMeta(hitRateLine)+"\n$", out.String())
	assert.Equal(t, out.String(), logFile.String())
}

func TestLineWriter_AStalledTerminalDoesNotStallTheOtherStream(t *testing.T) {
	const bound = 5 * time.Second
	var mu sync.Mutex
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	stdoutTerminal := &gatedWriter{entered: make(chan struct{}, 1), release: release, out: make(chanWriter, 1)}
	stderrTerminal, logFile := make(chanWriter, 1), make(chanWriter, 2)
	stdout := &lineWriter{terminal: stdoutTerminal, logFile: logFile, capture: func(string) {}, mu: &mu}
	stderr := &lineWriter{terminal: stderrTerminal, logFile: logFile, capture: func(string) {}, mu: &mu}

	go func() { _, _ = stdout.Write([]byte("out\n")) }()
	receive(t, stdoutTerminal.entered, bound)
	go func() { _, _ = stderr.Write([]byte("err\n")) }()

	assert.Equal(t, "err\n", receive(t, stderrTerminal, bound))
	for line := ""; line != "err\n"; {
		line = receive(t, logFile, bound)
	}

	unblock()
	assert.Equal(t, "out\n", receive(t, stdoutTerminal.out, bound))
}

type chanWriter chan string

func (c chanWriter) Write(p []byte) (int, error) {
	c <- string(p)

	return len(p), nil
}

// gatedWriter holds every Write until release is closed.
type gatedWriter struct {
	entered chan struct{}
	release <-chan struct{}
	out     chanWriter
}

func (g *gatedWriter) Write(p []byte) (int, error) {
	g.entered <- struct{}{}
	<-g.release

	return g.out.Write(p)
}

func receive[T any](t *testing.T, c <-chan T, bound time.Duration) T {
	t.Helper()

	select {
	case v := <-c:
		return v
	case <-time.After(bound):
		require.FailNow(t, "nothing received", "within %s", bound)

		var zero T

		return zero
	}
}

func TestLineWriter_EmitsAnUnterminatedLineOnceItReachesMaxLineSize(t *testing.T) {
	var lengths []int
	w := &lineWriter{terminal: io.Discard, capture: func(line string) { lengths = append(lengths, len(line)) }, mu: &sync.Mutex{}}

	_, err := w.Write(bytes.Repeat([]byte{'a'}, maxLineSize-1))
	require.NoError(t, err)
	assert.Empty(t, lengths)

	_, err = w.Write([]byte("a"))
	require.NoError(t, err)
	_, err = w.Write([]byte("b\n"))
	require.NoError(t, err)
	assert.Equal(t, []int{maxLineSize, 1}, lengths)
}

func TestLineWriter_EndsAMaxLineSizeLineAtItsOwnNewlineHoweverTheWritesSplitIt(t *testing.T) {
	for _, tc := range []struct {
		writes []string
		want   []int
	}{
		{writes: []string{"\n\nb\n"}, want: []int{maxLineSize, 0, 1}},
		{writes: []string{"\r\n\r\nb\r\n"}, want: []int{maxLineSize, 0, 1}},
		{writes: []string{"\r", "\nb\n"}, want: []int{maxLineSize, 1}},
		{writes: []string{"\r\n", "b\n"}, want: []int{maxLineSize, 1}},
		{writes: []string{"\r", "x\n"}, want: []int{maxLineSize, 2}},
		{writes: []string{"\r", "\r\nb\n"}, want: []int{maxLineSize, 1, 1}},
		{writes: []string{"\r"}, want: []int{maxLineSize}},
	} {
		t.Run(fmt.Sprintf("%q", tc.writes), func(t *testing.T) {
			split := lengthsAfterAMaxLineSizeLine(t, tc.writes...)

			assert.Equal(t, tc.want, split)
			assert.Equal(t, lengthsAfterAMaxLineSizeLine(t, strings.Join(tc.writes, "")), split, "the write boundaries changed the lines")
		})
	}
}

// lengthsAfterAMaxLineSizeLine flushes after the writes, so a '\r' still held is counted too.
func lengthsAfterAMaxLineSizeLine(t *testing.T, writes ...string) []int {
	t.Helper()

	var lengths []int
	w := &lineWriter{terminal: io.Discard, capture: func(line string) { lengths = append(lengths, len(line)) }, mu: &sync.Mutex{}}

	_, err := w.Write(bytes.Repeat([]byte{'a'}, maxLineSize))
	require.NoError(t, err)
	for _, p := range writes {
		n, err := w.Write([]byte(p))
		require.NoError(t, err)
		assert.Equal(t, len(p), n)
	}
	w.flush()

	return lengths
}

const heldOutputDrainTimeout = 500 * time.Millisecond

// holdOutputAndExit leaves a descendant holding stdout open and exits with code once lastLine is logged, so the drain timer starts right after it.
func holdOutputAndExit(code int, lastLine string) {
	holder := exec.CommandContext(context.Background(), "sleep", "30")
	holder.Stdout = os.Stdout
	if err := holder.Start(); err != nil {
		os.Exit(3)
	}
	fmt.Fprintf(os.Stdout, "holder %d\n", holder.Process.Pid)
	fmt.Fprintln(os.Stdout, lastLine)
	waitForFile(filepath.Join(os.Getenv(outputHandoffEnv), lastLineLoggedFile))
	os.Exit(code)
}

type heldOutputRun struct {
	stats   RunStats
	logs    *recordingLog
	elapsed time.Duration
	// exited is when the stand-in was let exit; it is reaped only after.
	exited time.Time
}

// runHoldingOutput runs the calling test's holdOutputAndExit stand-in as xcodebuild.
func runHoldingOutput(t *testing.T, child, lastLine string) heldOutputRun {
	t.Helper()

	handoff := t.TempDir()
	t.Setenv(outputChildEnv, child)
	t.Setenv(outputHandoffEnv, handoff)
	// A race-enabled child otherwise sleeps 1s between its last line and its exit.
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	var run heldOutputRun
	logFile := &lineLog{onLine: func(line string) {
		if line == lastLine {
			run.exited = time.Now()
			assert.NoError(t, os.WriteFile(filepath.Join(handoff, lastLineLoggedFile), nil, 0o600))
		}
	}}
	runner := newChildRunner(t, logFile)
	runner.outputDrainTimeout = heldOutputDrainTimeout
	run.logs = &recordingLog{Logger: runner.logger}
	runner.logger = run.logs

	start := time.Now()
	run.stats = runner.Run(t.Context(), []string{"-test.run=^" + t.Name() + "$"})
	run.elapsed = time.Since(start)
	killHolder(t, logFile)

	return run
}

func (run heldOutputRun) assertDurationLeavesOutTheDrain(t *testing.T) {
	t.Helper()

	assert.LessOrEqual(t, time.Duration(run.stats.DurationMS)*time.Millisecond, run.elapsed-heldOutputDrainTimeout, "the duration must leave out the output drain")
	assert.GreaterOrEqual(t, run.stats.DurationMS, run.exited.Sub(run.stats.StartTime).Milliseconds(), "the duration must not end before xcodebuild exits")
}

// newChildRunner runs this test binary as xcodebuild.
func newChildRunner(t *testing.T, logFile *lineLog) *DefaultRunner {
	t.Helper()
	// Run leaves the post-run SIGQUIT exit armed, which would cost a hung test binary its SIGQUIT dump.
	t.Cleanup(func() { signal.Stop(postRunQuit) })

	return &DefaultRunner{
		logger:  log.NewLogger(),
		config:  xcelerate.Config{OriginalXcodebuildPath: os.Args[0]},
		logFile: logFile,
	}
}

// lineLog is unlocked: Run serializes the lines of both streams.
type lineLog struct {
	buf          bytes.Buffer
	once         sync.Once
	onFirstWrite func()
	onLine       func(line string)
}

func (l *lineLog) Write(p []byte) (int, error) {
	if l.onFirstWrite != nil {
		l.once.Do(l.onFirstWrite)
	}
	if l.onLine != nil {
		l.onLine(strings.TrimSuffix(string(p), "\n"))
	}

	return l.buf.Write(p) //nolint:wrapcheck // bytes.Buffer
}

func (l *lineLog) lines() []string {
	return strings.Split(strings.TrimSuffix(l.buf.String(), "\n"), "\n")
}

// recordingLog records the debug and warning lines Run logs from its own goroutine.
type recordingLog struct {
	log.Logger

	lines    []string
	warnings []string
}

func (l *recordingLog) TDebugf(format string, v ...any) {
	l.lines = append(l.lines, fmt.Sprintf(format, v...))
}

func (l *recordingLog) Warnf(format string, v ...any) {
	l.warnings = append(l.warnings, fmt.Sprintf(format, v...))
}

func (l *recordingLog) waitAfterLastOutput(t *testing.T) time.Duration {
	t.Helper()

	re := regexp.MustCompile(`^Finished waiting for xcodebuild (\S+) after its last output$`)
	for _, line := range l.lines {
		if m := re.FindStringSubmatch(line); m != nil {
			d, err := time.ParseDuration(m[1])
			require.NoError(t, err)

			return d
		}
	}
	t.Fatalf("no wait-after-last-output line in %q", l.lines)

	return 0
}

// killHolder kills the descendant a stand-in reported holding its output open.
func killHolder(t *testing.T, logFile *lineLog) {
	t.Helper()

	for _, line := range logFile.lines() {
		if pid, ok := strings.CutPrefix(line, "holder "); ok {
			n, err := strconv.Atoi(pid)
			require.NoError(t, err)
			_ = syscall.Kill(n, syscall.SIGKILL)
		}
	}
}

func without(lines []string, substr string) []string {
	var kept []string
	for _, line := range lines {
		if !strings.Contains(line, substr) {
			kept = append(kept, line)
		}
	}

	return kept
}

// waitReaped returns once pid is gone, plus a moment for whatever follows its reaping.
func waitReaped(t *testing.T, pid string) {
	t.Helper()

	n, err := strconv.Atoi(pid)
	if err != nil {
		t.Errorf("child pid %q: %v", pid, err)

		return
	}

	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if errors.Is(syscall.Kill(n, 0), syscall.ESRCH) {
			time.Sleep(50 * time.Millisecond)

			return
		}
	}

	t.Error("the child was not reaped")
}

// writePIDFile renames the pid into place, so a reader polling for the file never reads it empty.
func writePIDFile(path string, pid int) {
	tmp := path + ".tmp"
	if os.WriteFile(tmp, []byte(strconv.Itoa(pid)), 0o600) != nil || os.Rename(tmp, path) != nil {
		os.Exit(3)
	}
}

func waitForFile(path string) {
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(path); err == nil {
			return
		}
	}

	os.Exit(5)
}
