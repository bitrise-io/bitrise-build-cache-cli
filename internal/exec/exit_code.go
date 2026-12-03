package exec

import (
	"os"
	"syscall"
)

// ShellExitCode reports a process killed by signal N as 128+N, as a shell does, instead of ExitCode's -1.
func ShellExitCode(state *os.ProcessState) int {
	if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal())
	}

	return state.ExitCode()
}
