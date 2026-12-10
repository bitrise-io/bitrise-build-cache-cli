//go:build unit

package xcodeargs

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bitrise-io/go-utils/v2/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	interruptChildEnv = "XCODEARGS_INTERRUPT_CHILD"
	// xcodebuildChild marks a child running as Run's xcodebuild.
	xcodebuildChild = "xcodebuild"
)

// The child stops the interrupt handler and then signals itself: with default
// handling restored it dies from SIGTERM, otherwise the signal is swallowed and
// it exits 0.
func TestStartWithInterruptForwarding_StopRestoresDefaultSignalHandling(t *testing.T) {
	if os.Getenv(interruptChildEnv) == "1" {
		runner := &DefaultRunner{logger: log.NewLogger()}
		cmd := exec.CommandContext(context.Background(), "true")
		stop, err := runner.startWithInterruptForwarding(context.Background(), cmd)
		if err != nil {
			os.Exit(3)
		}
		_ = cmd.Wait()
		stop()

		terminateSelf()
	}

	requireKilledBySIGTERM(t, runInterruptChild(t))
}

// A failed Start must not leave the signals trapped.
func TestStartWithInterruptForwarding_FailedStartRestoresDefaultSignalHandling(t *testing.T) {
	if os.Getenv(interruptChildEnv) == "1" {
		runner := &DefaultRunner{logger: log.NewLogger()}
		cmd := exec.CommandContext(context.Background(), "/nonexistent/xcodebuild")
		if _, err := runner.startWithInterruptForwarding(context.Background(), cmd); err == nil {
			os.Exit(3)
		}

		terminateSelf()
	}

	requireKilledBySIGTERM(t, runInterruptChild(t))
}

// Go's own SIGQUIT handler would dump goroutines and exit 2.
func TestRun_ExitsWith131OnASIGQUITAfterXcodebuildReturns(t *testing.T) {
	switch os.Getenv(interruptChildEnv) {
	case xcodebuildChild:
		os.Exit(0)
	case "1":
		t.Setenv(interruptChildEnv, xcodebuildChild)
		newChildRunner(t, &lineLog{}).Run(context.Background(), []string{"-test.run=^" + t.Name() + "$"})
		signalSelf(syscall.SIGQUIT)
	}

	var exitErr *exec.ExitError
	require.ErrorAs(t, runInterruptChild(t), &exitErr, "the child must not survive the SIGQUIT")
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	require.True(t, ok)
	require.True(t, status.Exited(), "the child must exit, not die by a signal")
	assert.Equal(t, 131, status.ExitStatus())
}

// Ignored in-process: Go installs its SIGQUIT handler over one the parent ignored.
func TestRun_KeepsAnIgnoredSIGQUITIgnoredAfterXcodebuildReturns(t *testing.T) {
	switch os.Getenv(interruptChildEnv) {
	case xcodebuildChild:
		os.Exit(0)
	case "1":
		signal.Ignore(syscall.SIGQUIT)
		t.Setenv(interruptChildEnv, xcodebuildChild)
		newChildRunner(t, &lineLog{}).Run(context.Background(), []string{"-test.run=^" + t.Name() + "$"})
		if !signal.Ignored(syscall.SIGQUIT) {
			os.Exit(4)
		}
		_ = syscall.Kill(os.Getpid(), syscall.SIGQUIT)
		os.Exit(0)
	}

	require.NoError(t, runInterruptChild(t), "the wrapper must keep ignoring SIGQUIT after the run")
}

// The child signals itself while forwarding, so a broken trap kills the child, not the test binary.
func TestStartWithInterruptForwarding_ForwardsTheSignalToTheCommand(t *testing.T) {
	if os.Getenv(interruptChildEnv) == "1" {
		runner := &DefaultRunner{logger: log.NewLogger()}
		cmd := exec.CommandContext(context.Background(), "sleep", "30")
		stop, err := runner.startWithInterruptForwarding(context.Background(), cmd)
		if err != nil {
			os.Exit(3)
		}

		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		err = cmd.Wait()
		stop()

		exitZeroIfKilledBy(err, syscall.SIGTERM)
	}

	require.NoError(t, runInterruptChild(t), "the command must die from the forwarded SIGTERM while the wrapper survives it")
}

// An earlier run's post-run SIGQUIT exit must not outlive the next start.
func TestStartWithInterruptForwarding_ForwardsSIGQUITAfterAnEarlierRun(t *testing.T) {
	if os.Getenv(interruptChildEnv) == "1" {
		runner := &DefaultRunner{logger: log.NewLogger()}
		earlier := exec.CommandContext(context.Background(), "true")
		stop, err := runner.startWithInterruptForwarding(context.Background(), earlier)
		if err != nil {
			os.Exit(3)
		}
		_ = earlier.Wait()
		stop()

		// Inherited, so the SIGQUIT leaves no core; a ulimit inside the command could run after the signal lands.
		if syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{}) != nil {
			os.Exit(3)
		}
		cmd := exec.CommandContext(context.Background(), "sleep", "30")
		stop, err = runner.startWithInterruptForwarding(context.Background(), cmd)
		if err != nil {
			os.Exit(3)
		}

		_ = syscall.Kill(os.Getpid(), syscall.SIGQUIT)
		err = cmd.Wait()
		stop()

		exitZeroIfKilledBy(err, syscall.SIGQUIT)
	}

	require.NoError(t, runInterruptChild(t), "the command must die from the forwarded SIGQUIT while the wrapper survives it")
}

// A signal that lands after xcodebuild is reaped, while a descendant holds its output open, ends the wrapper.
func TestRun_SignalWhileDrainingOutputEndsTheWrapper(t *testing.T) {
	const holderPIDFile = "holder.pid"
	handoff := os.Getenv(outputHandoffEnv)

	switch os.Getenv(interruptChildEnv) {
	case xcodebuildChild:
		holder := exec.CommandContext(context.Background(), "sleep", "30")
		holder.Stdout = os.Stdout
		if err := holder.Start(); err != nil {
			os.Exit(3)
		}
		_ = os.WriteFile(filepath.Join(handoff, holderPIDFile), []byte(strconv.Itoa(holder.Process.Pid)), 0o600)
		writePIDFile(filepath.Join(handoff, childPIDFile), os.Getpid())
		os.Exit(0)
	case "1":
		t.Setenv(interruptChildEnv, xcodebuildChild)
		runner := newChildRunner(t, &lineLog{})
		runner.outputDrainTimeout = 10 * time.Second
		go func() {
			pidFile := filepath.Join(handoff, childPIDFile)
			waitForFile(pidFile)
			pid, err := os.ReadFile(pidFile)
			if _, perr := strconv.Atoi(string(pid)); err != nil || perr != nil {
				os.Exit(6)
			}
			waitReaped(t, string(pid))
			_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		}()
		runner.Run(context.Background(), []string{"-test.run=^" + t.Name() + "$"})
		os.Exit(0)
	}

	handoff = t.TempDir()
	t.Setenv(outputHandoffEnv, handoff)
	t.Cleanup(func() {
		if pid, err := os.ReadFile(filepath.Join(handoff, holderPIDFile)); err == nil {
			if n, err := strconv.Atoi(string(pid)); err == nil {
				_ = syscall.Kill(n, syscall.SIGKILL)
			}
		}
	})

	start := time.Now()
	requireKilledBySIGTERM(t, runInterruptChild(t))
	assert.Less(t, time.Since(start), 8*time.Second, "the signal must end the wrapper before the drain timeout")
}

// With SIGHUP ignored on entry, as under nohup, a hangup to the process group ends neither the wrapper nor xcodebuild.
func TestStartWithInterruptForwarding_KeepsAnInheritedSIGHUPIgnore(t *testing.T) {
	const (
		readyFile   = "ready"
		hupSentFile = "hup-sent"
	)

	if os.Getenv(interruptChildEnv) == "1" {
		handoff := os.Getenv(outputHandoffEnv)
		runner := &DefaultRunner{logger: log.NewLogger()}
		// Single-threaded, so a hangup is acted on before the stand-in can see the file and exit.
		cmd := exec.CommandContext(context.Background(), "sh", "-c", `for i in $(seq 1000); do [ -e "$0" ] && exit 0; sleep 0.01; done; exit 1`, filepath.Join(handoff, hupSentFile)) //nolint:gosec // fixed script, passed a temp path
		stop, err := runner.startWithInterruptForwarding(context.Background(), cmd)
		if err != nil {
			os.Exit(3)
		}
		_ = os.WriteFile(filepath.Join(handoff, readyFile), nil, 0o600)

		err = cmd.Wait()
		stop()
		if err != nil {
			os.Exit(4)
		}
		os.Exit(0)
	}

	handoff := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	// Not nohup: macOS nohup exits 127 when it cannot detach from the console, e.g. under tmux.
	cmd := exec.CommandContext(ctx, "sh", "-c", `trap "" HUP; exec "$0" "$@"`, os.Args[0], "-test.run=^"+t.Name()+"$") //nolint:gosec // re-executes this test binary
	cmd.Env = append(os.Environ(), interruptChildEnv+"=1", outputHandoffEnv+"="+handoff)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	captureOutput(t, cmd)
	require.NoError(t, cmd.Start())

	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(handoff, readyFile))

		return err == nil
	}, 10*time.Second, 5*time.Millisecond)
	require.NoError(t, syscall.Kill(-cmd.Process.Pid, syscall.SIGHUP))
	require.NoError(t, os.WriteFile(filepath.Join(handoff, hupSentFile), nil, 0o600))

	require.NoError(t, cmd.Wait(), "the wrapper and xcodebuild must both outlive the hangup")
}

func TestRun_ReportsAnXcodebuildKilledBySIGTERMAs143(t *testing.T) {
	if os.Getenv(interruptChildEnv) == xcodebuildChild {
		terminateSelf()
	}

	t.Setenv(interruptChildEnv, xcodebuildChild)

	stats := newChildRunner(t, &lineLog{}).Run(t.Context(), []string{"-test.run=^" + t.Name() + "$"})

	require.Error(t, stats.Error)
	assert.False(t, stats.Success)
	assert.Equal(t, 143, stats.ExitCode)
	assert.Equal(t, syscall.SIGTERM, stats.Signal)
}

// A shell stops a command sequence at a child killed by SIGINT, but not at one exiting 130.
func TestRunStatsExit_DiesByTheSIGINTThatKilledXcodebuild(t *testing.T) {
	switch os.Getenv(interruptChildEnv) {
	case xcodebuildChild:
		signalSelf(syscall.SIGINT)
	case "1":
		t.Setenv(interruptChildEnv, xcodebuildChild)
		stats := newChildRunner(t, &lineLog{}).Run(context.Background(), []string{"-test.run=^" + t.Name() + "$"})
		stats.Exit()
	}

	var exitErr *exec.ExitError
	require.ErrorAs(t, runInterruptChild(t), &exitErr)
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	require.True(t, ok)
	require.True(t, status.Signaled(), "the wrapper must die by the signal, not exit %d", status.ExitStatus())
	assert.Equal(t, syscall.SIGINT, status.Signal())
}

func TestRun_ReportsAnXcodebuildExitCodeAsItIs(t *testing.T) {
	if os.Getenv(interruptChildEnv) == xcodebuildChild {
		os.Exit(65)
	}

	t.Setenv(interruptChildEnv, xcodebuildChild)
	runner := newChildRunner(t, &lineLog{})
	logs := &recordingLog{Logger: runner.logger}
	runner.logger = logs

	stats := runner.Run(t.Context(), []string{"-test.run=^" + t.Name() + "$"})

	require.Error(t, stats.Error)
	assert.False(t, stats.Success)
	assert.Equal(t, 65, stats.ExitCode)
	assert.Zero(t, stats.Signal)
	assert.Empty(t, logs.warnings, "nothing held the output open")
}

// Signals after the forwarded one are dropped while the command still runs.
func TestStartWithInterruptForwarding_DropsLaterSignalsWhileTheCommandRuns(t *testing.T) {
	const (
		termsFile = "terms"
		doneFile  = "done"
	)

	if os.Getenv(interruptChildEnv) == "1" {
		handoff := os.Getenv(outputHandoffEnv)
		runner := &DefaultRunner{logger: log.NewLogger()}
		// Waits on a background sleep, so each TERM's trap runs as it lands instead of once at the end.
		cmd := exec.CommandContext(context.Background(), "sh", "-c", `trap 'echo TERM >> "$0"' TERM; echo ready; until [ -e "$1" ]; do sleep 0.01 & wait $!; done`, //nolint:gosec // fixed script, passed temp paths
			filepath.Join(handoff, termsFile), filepath.Join(handoff, doneFile))
		ready, err := cmd.StdoutPipe()
		if err != nil {
			os.Exit(3)
		}
		stop, err := runner.startWithInterruptForwarding(context.Background(), cmd)
		if err != nil {
			os.Exit(3)
		}
		if _, err := bufio.NewReader(ready).ReadString('\n'); err != nil {
			os.Exit(3)
		}

		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		waitForFile(filepath.Join(handoff, termsFile))
		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		// Nothing shows the forwarder took the second signal, which must happen before Wait reaps the command.
		time.Sleep(time.Second)
		_ = os.WriteFile(filepath.Join(handoff, doneFile), nil, 0o600)
		if err := cmd.Wait(); err != nil {
			os.Exit(4)
		}
		stop()
		os.Exit(0)
	}

	handoff := t.TempDir()
	t.Setenv(outputHandoffEnv, handoff)

	require.NoError(t, runInterruptChild(t), "the wrapper must survive signals while the command runs")
	terms, err := os.ReadFile(filepath.Join(handoff, termsFile))
	require.NoError(t, err)
	assert.Equal(t, "TERM\n", string(terms), "only the first signal may reach the command")
}

// runInterruptChild re-executes the calling test in a child process with interruptChildEnv set.
func runInterruptChild(t *testing.T) error {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$") //nolint:gosec // re-executes this test binary
	cmd.Env = append(os.Environ(), interruptChildEnv+"=1")
	captureOutput(t, cmd)

	return cmd.Run() //nolint:wrapcheck // asserted by the caller
}

// captureOutput shows a child's output, such as its race report, in a failing test's log.
func captureOutput(t *testing.T, cmd *exec.Cmd) {
	t.Helper()

	out := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	// A descendant left holding the output must not hang the test.
	cmd.WaitDelay = time.Second
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("child output:\n%s", out.String())
		}
	})
}

// lockedBuffer lets a test that failed before Wait read output exec may still be copying.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p) //nolint:wrapcheck // bytes.Buffer
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// exitZeroIfKilledBy exits 0 if err reports a death by s, else 4.
func exitZeroIfKilledBy(err error, s syscall.Signal) {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signal() == s {
			os.Exit(0)
		}
	}
	os.Exit(4)
}

// terminateSelf sends this process SIGTERM and exits 0 if it survives.
func terminateSelf() {
	signalSelf(syscall.SIGTERM)
}

// signalSelf sends this process s and exits 0 if it survives.
func signalSelf(s syscall.Signal) {
	_ = syscall.Kill(os.Getpid(), s)
	time.Sleep(5 * time.Second)
	os.Exit(0)
}

func requireKilledBySIGTERM(t *testing.T, err error) {
	t.Helper()

	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, "the child must not exit cleanly")
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	require.True(t, ok)
	assert.True(t, status.Signaled())
	assert.Equal(t, syscall.SIGTERM, status.Signal())
}
