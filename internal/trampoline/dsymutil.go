package trampoline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/xcode_app"
)

const DsymutilName = paths.DsymutilBinaryName

const (
	casPluginPathFlag   = xcode_app.DsymutilCASPluginPathFlag
	casPluginOptionFlag = "-cas-plugin-option"
	casFlag             = "-cas"
)

var errDsymutilInterrupted = errors.New("interrupted")

//nolint:gochecknoglobals // fixed signal set shared by Notify and the wait-status check.
var forwardedSignals = []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP}

type dsymutilDeps struct {
	getenv      func(string) string
	stat        func(string) (os.FileInfo, error)
	supportsCAS func(dsymutilPath string) bool
	run         func(path string, argv, env []string, stderr io.Writer) error
	exec        func(path string, argv, env []string) error
	stderr      io.Writer
}

//nolint:gochecknoglobals // production dependency bundle; tests swap atoms.
var defaultDsymutilDeps = dsymutilDeps{
	getenv:      os.Getenv,
	stat:        os.Stat,
	supportsCAS: func(p string) bool { return xcode_app.DsymutilSupportsCAS(context.Background(), p) },
	run:         runDsymutilChild,
	exec:        Exec,
	stderr:      os.Stderr,
}

// RunDsymutil runs the real dsymutil with the build's CAS, which it needs to
// resolve compile-cached module debug info. Without the wrapper's CAS handoff,
// when the CAS is unusable, or when dsymutil fails with it, the original argv runs.
func RunDsymutil(argv, env []string) error {
	realPath, err := ResolveReal(DsymutilName)
	if err != nil {
		return err
	}

	return runDsymutil(realPath, argv, env, defaultDsymutilDeps)
}

func runDsymutil(realPath string, argv, env []string, d dsymutilDeps) error {
	casArgv, skipReason := dsymutilCASArgv(realPath, argv, d)
	if casArgv == nil {
		if skipReason != "" {
			fmt.Fprintf(d.stderr, "note: Bitrise Build Cache: dsymutil runs without the build's CAS (%s)\n", skipReason)
		}

		return d.exec(realPath, argv, env)
	}

	// Held back: Xcode fails a task that prints error: lines even when it exits 0.
	var stderr bytes.Buffer
	err := d.run(realPath, casArgv, env, &stderr)
	if err == nil && firstErrorLine(stderr.Bytes()) != "" {
		err = errors.New("exit status 0 with errors")
	}
	switch {
	case err == nil:
		fmt.Fprintf(d.stderr, "note: Bitrise Build Cache: dsymutil reads compile-cached debug info from %s\n", d.getenv(paths.TrampolineDsymutilCASPathEnv))
		_, _ = d.stderr.Write(stderr.Bytes())

		return nil
	case errors.Is(err, errDsymutilInterrupted):
		return err
	}

	reason := err.Error()
	if msg := firstErrorLine(stderr.Bytes()); msg != "" {
		reason += ": " + msg
	}
	fmt.Fprintf(d.stderr, "note: Bitrise Build Cache: dsymutil failed with the build's CAS (%s), rerunning without it\n", reason)

	return d.exec(realPath, argv, env)
}

// dsymutilCASArgv returns argv with the handed-over CAS flags, or nil and why
// the handoff could not be used; the reason is empty when there was nothing to use.
func dsymutilCASArgv(realPath string, argv []string, d dsymutilDeps) ([]string, string) {
	casPath := d.getenv(paths.TrampolineDsymutilCASPathEnv)
	pluginPath := d.getenv(paths.TrampolineDsymutilCASPluginPathEnv)
	if len(argv) < 2 || casPath == "" || pluginPath == "" || hasCASFlag(argv[1:]) {
		return nil, ""
	}

	switch {
	case !isDir(casPath, d.stat):
		return nil, "CAS path " + casPath + " is not a directory"
	case !isRegularFile(pluginPath, d.stat):
		return nil, "CAS plugin " + pluginPath + " is not a regular file"
	case !d.supportsCAS(realPath):
		return nil, "dsymutil lacks CAS support or its --help probe failed"
	}

	out := make([]string, 0, len(argv)+4) //nolint:mnd // two flag/value pairs
	out = append(out, argv[0], casPluginPathFlag, pluginPath, casFlag, casPath)

	return append(out, argv[1:]...), ""
}

// xcodeErrorLine mirrors the error form of SwiftBuild's GenericOutputParser.
var xcodeErrorLine = regexp.MustCompile(`^(?:[^'"]+: +|[ \t\f\p{Z}]*)error: (.*)$`)

func firstErrorLine(b []byte) string {
	for line := range strings.Lines(string(b)) {
		if m := xcodeErrorLine.FindStringSubmatch(strings.TrimRight(line, "\r\n")); m != nil {
			return m[1]
		}
	}

	return ""
}

func hasCASFlag(args []string) bool {
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimLeft(a, "-"), "=")
		switch "-" + name {
		case casFlag, casPluginPathFlag, casPluginOptionFlag:
			return true
		}
	}

	return false
}

func isDir(path string, stat func(string) (os.FileInfo, error)) bool {
	fi, err := stat(path)

	return err == nil && fi.IsDir()
}

func isRegularFile(path string, stat func(string) (os.FileInfo, error)) bool {
	fi, err := stat(path)

	return err == nil && fi.Mode().IsRegular()
}

func runDsymutilChild(path string, argv, env []string, stderr io.Writer) error {
	cmd := exec.CommandContext(context.Background(), path) //nolint:gosec // resolved toolchain dsymutil
	cmd.Args = argv
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, stderr

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, forwardedSignals...)
	defer signal.Stop(sigs)

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start: %w", err)
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	interrupted := false
	for {
		select {
		case sig := <-sigs:
			interrupted = true
			_ = cmd.Process.Signal(sig)
		case err := <-done:
			if err == nil {
				return nil
			}
			if interrupted || killedByForwardedSignal(err) {
				return errDsymutilInterrupted
			}

			return err //nolint:wrapcheck // *exec.ExitError reads as "exit status N"
		}
	}
}

// killedByForwardedSignal catches a cancel that reached the child (same process group) before the shim saw it.
func killedByForwardedSignal(err error) bool {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return false
	}
	ws, ok := exitErr.Sys().(syscall.WaitStatus)

	return ok && ws.Signaled() && slices.Contains(forwardedSignals, os.Signal(ws.Signal()))
}
