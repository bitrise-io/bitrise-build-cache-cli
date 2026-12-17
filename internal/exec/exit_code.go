package exec

import (
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"
)

// TermSignal reports the signal that killed the process, 0 if it exited.
func TermSignal(state *os.ProcessState) syscall.Signal {
	if state == nil {
		return 0
	}

	if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return status.Signal()
	}

	return 0
}

// ShellExitCode reports a process killed by signal N as 128+N, as a shell does, instead of ExitCode's -1.
func ShellExitCode(state *os.ProcessState) int {
	if s := TermSignal(state); s != 0 {
		return 128 + int(s)
	}

	return state.ExitCode()
}

// DieBy ends this process by SIGHUP, SIGINT or SIGTERM, as a shell expects of an interrupted child, and returns for any other signal or one this process ignores.
func DieBy(s syscall.Signal) {
	// Go's own handler turns SIGQUIT, for one, into a goroutine dump and exit 2.
	if !slices.Contains([]syscall.Signal{syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM}, s) || signal.Ignored(s) {
		return
	}

	signal.Reset(s)
	_ = syscall.Kill(os.Getpid(), s)
	// The kill lands asynchronously, and the caller's fallback exit must not beat it.
	time.Sleep(time.Second)
}
