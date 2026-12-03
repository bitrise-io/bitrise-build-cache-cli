package reactnative

import (
	"errors"
	"fmt"
	"os"
	"os/exec"

	"github.com/spf13/cobra"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/cmd/common"
	doctorpkg "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/doctor"
	execpkg "github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/exec"
	rnpkg "github.com/bitrise-io/bitrise-build-cache-cli/v3/pkg/reactnative"
)

//nolint:gochecknoglobals
var runCmd = &cobra.Command{
	Use:   "run",
	Short: "Run a process with the provided arguments",
	Long: `Run a process, forwarding all provided arguments directly.

Bitrise Build Cache health checks run around the wrapped command. Pass ` + doctorpkg.NoDoctorFlag + ` before
the command to skip them for one run, or set ` + doctorpkg.EnvSkipDoctor + ` to skip them always.`,
	SilenceUsage:       true,
	DisableFlagParsing: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		r := rnpkg.NewRunner(rnpkg.RunnerParams{
			ExecFn:       defaultExecFn,
			DebugLogging: common.DebugFromFlag(),
		})

		exitCode, err := r.Run(cmd.Context(), args, os.Getenv("BITRISE_INVOCATION_ID"), os.Environ())

		// The post-run hook (local invocation log + BE analytics) has already
		// fired inside Runner.Run by this point, so it's safe to terminate
		// the process. A non-zero child exit is not a wrapper error — the
		// child already wrote its own output — so we skip cobra's error path
		// and end as the child ended.
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitAsChild(exitErr.ProcessState, exitCode)
		}

		if err != nil {
			return err //nolint:wrapcheck // Runner.Run already returns wrapped errors
		}

		if exitCode != 0 {
			os.Exit(exitCode)
		}

		return nil
	},
}

func init() {
	reactNativeCmd.AddCommand(runCmd)
}

// exitAsChild ends the wrapper as the child ended, so a signal that killed the child alone ends the wrapper by it too.
func exitAsChild(state *os.ProcessState, code int) {
	execpkg.DieBy(execpkg.TermSignal(state))
	os.Exit(code)
}

func defaultExecFn(environ []string, name string, cmdArgs ...string) (int, error) {
	cmd := exec.Command(name, cmdArgs...) //nolint:gosec,noctx // exec context intentionally not used: the child process should not be cancelled by the CLI's context
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = environ

	if err := cmd.Run(); err != nil {
		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			return execpkg.ShellExitCode(exitError.ProcessState), err //nolint:wrapcheck // ExitError intentionally propagated so post-run hook sees failure
		}

		return 1, fmt.Errorf("failed to run: %w", err)
	}

	return 0, nil
}
