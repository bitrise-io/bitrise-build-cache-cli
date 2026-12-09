//go:build unit

package trampoline

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
)

func TestDsymutilCASArgv(t *testing.T) {
	tmp := t.TempDir()
	casPath := filepath.Join(tmp, "xcode-cas", "plugin")
	require.NoError(t, os.MkdirAll(casPath, 0o755))
	pluginPath := filepath.Join(tmp, "libToolchainCASPlugin.dylib")
	require.NoError(t, os.WriteFile(pluginPath, []byte("dylib"), 0o600))

	argv := []string{"dsymutil", "/out/App.app/App", "-o", "/out/App.app.dSYM"}
	wired := []string{"dsymutil", "-cas-plugin-path", pluginPath, "-cas", casPath, "/out/App.app/App", "-o", "/out/App.app.dSYM"}

	for _, tt := range []struct {
		name        string
		argv        []string
		casPath     string
		pluginPath  string
		noCASOption bool
		want        []string
		wantReason  string
	}{
		{name: "wires the handed-over CAS", argv: argv, casPath: casPath, pluginPath: pluginPath, want: wired},
		{name: "no handoff", argv: argv},
		{name: "plugin path missing from handoff", argv: argv, casPath: casPath},
		{name: "CAS dir does not exist", argv: argv, casPath: filepath.Join(tmp, "gone"), pluginPath: pluginPath, wantReason: "CAS path " + filepath.Join(tmp, "gone") + " is not a directory"},
		{name: "plugin does not exist", argv: argv, casPath: casPath, pluginPath: filepath.Join(tmp, "gone.dylib"), wantReason: "CAS plugin " + filepath.Join(tmp, "gone.dylib") + " is not a regular file"},
		{name: "plugin is a directory", argv: argv, casPath: casPath, pluginPath: casPath, wantReason: "CAS plugin " + casPath + " is not a regular file"},
		{name: "dsymutil without CAS support", argv: argv, casPath: casPath, pluginPath: pluginPath, noCASOption: true, wantReason: "dsymutil lacks CAS support or its --help probe failed"},
		{name: "caller's -cas kept", argv: []string{"dsymutil", "-cas", "/mine", "/out/App"}, casPath: casPath, pluginPath: pluginPath},
		{name: "caller's --cas-plugin-path= kept", argv: []string{"dsymutil", "--cas-plugin-path=/p", "/out/App"}, casPath: casPath, pluginPath: pluginPath},
		{name: "caller's -cas-plugin-option kept", argv: []string{"dsymutil", "-cas-plugin-option", "k=v", "/out/App"}, casPath: casPath, pluginPath: pluginPath},
		{name: "no arguments", argv: []string{"dsymutil"}, casPath: casPath, pluginPath: pluginPath},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := map[string]string{
				paths.TrampolineDsymutilCASPathEnv:       tt.casPath,
				paths.TrampolineDsymutilCASPluginPathEnv: tt.pluginPath,
			}
			d := dsymutilDeps{
				getenv:      func(k string) string { return env[k] },
				stat:        os.Stat,
				supportsCAS: func(string) bool { return !tt.noCASOption },
			}

			got, reason := dsymutilCASArgv("/real/dsymutil", tt.argv, d)

			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantReason, reason)
		})
	}
}

func TestHasCASFlag(t *testing.T) {
	for _, args := range [][]string{{"-cas", "x"}, {"--cas=x"}, {"-cas-plugin-path", "x"}, {"-cas-plugin-option=k=v"}} {
		assert.True(t, hasCASFlag(args), "%v", args)
	}
	for _, args := range [][]string{{"/out/cas"}, {"-casual"}, {"--verbose", "-o", "x"}} {
		assert.False(t, hasCASFlag(args), "%v", args)
	}
}

func TestRunDsymutil(t *testing.T) {
	tmp := t.TempDir()
	casPath := filepath.Join(tmp, "plugin")
	require.NoError(t, os.MkdirAll(casPath, 0o755))
	pluginPath := filepath.Join(tmp, "libToolchainCASPlugin.dylib")
	require.NoError(t, os.WriteFile(pluginPath, []byte("dylib"), 0o600))

	argv := []string{"dsymutil", "/out/App", "-o", "/out/App.dSYM"}
	wired := []string{"dsymutil", "-cas-plugin-path", pluginPath, "-cas", casPath, "/out/App", "-o", "/out/App.dSYM"}
	note := "note: Bitrise Build Cache: dsymutil reads compile-cached debug info from " + casPath + "\n"
	execErr := errors.New("exec sentinel")

	for _, tt := range []struct {
		name       string
		handoff    bool
		casPath    string
		runErr     error
		runErrors  bool
		wantRun    []string
		wantExec   []string
		wantErr    error
		wantStderr string
	}{
		{name: "no handoff execs the original argv", wantExec: argv, wantErr: execErr},
		{
			name: "unusable handoff says why and execs the original argv", handoff: true, casPath: filepath.Join(tmp, "gone"),
			wantExec: argv, wantErr: execErr,
			wantStderr: "note: Bitrise Build Cache: dsymutil runs without the build's CAS (CAS path " + filepath.Join(tmp, "gone") + " is not a directory)\n",
		},
		{name: "CAS run succeeds", handoff: true, wantRun: wired, wantStderr: note + "warning: from dsymutil\n"},
		{
			name: "CAS run fails, original argv reruns", handoff: true, runErr: fmt.Errorf("exit status 1"),
			wantRun: wired, wantExec: argv, wantErr: execErr,
			wantStderr: "note: Bitrise Build Cache: dsymutil failed with the build's CAS (exit status 1: failed to open CAS: 'x': Not a directory), rerunning without it\n",
		},
		{
			name: "CAS run exits 0 with errors, original argv reruns", handoff: true, runErrors: true,
			wantRun: wired, wantExec: argv, wantErr: execErr,
			wantStderr: "note: Bitrise Build Cache: dsymutil failed with the build's CAS (exit status 0 with errors: failed to open CAS: 'x': Not a directory), rerunning without it\n",
		},
		{name: "interrupted CAS run does not rerun", handoff: true, runErr: errDsymutilInterrupted, wantRun: wired, wantErr: errDsymutilInterrupted},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := map[string]string{}
			if tt.handoff {
				env[paths.TrampolineDsymutilCASPathEnv] = cmp.Or(tt.casPath, casPath)
				env[paths.TrampolineDsymutilCASPluginPathEnv] = pluginPath
			}
			var ran, execed []string
			stderr := &bytes.Buffer{}
			d := dsymutilDeps{
				getenv:      func(k string) string { return env[k] },
				stat:        os.Stat,
				supportsCAS: func(string) bool { return true },
				run: func(path string, a, _ []string, childStderr io.Writer) error {
					assert.Equal(t, "/real/dsymutil", path)
					ran = a
					_, _ = io.WriteString(childStderr, "warning: from dsymutil\n")
					if tt.runErr != nil || tt.runErrors {
						_, _ = io.WriteString(childStderr, "error: failed to open CAS: 'x': Not a directory\nerror: second\n")
					}

					return tt.runErr
				},
				exec: func(path string, a, _ []string) error {
					assert.Equal(t, "/real/dsymutil", path)
					execed = a

					return execErr
				},
				stderr: stderr,
			}

			err := runDsymutil("/real/dsymutil", argv, nil, d)

			assert.ErrorIs(t, err, tt.wantErr)
			if tt.wantErr == nil {
				assert.NoError(t, err)
			}
			assert.Equal(t, tt.wantRun, ran)
			assert.Equal(t, tt.wantExec, execed)
			assert.Equal(t, tt.wantStderr, stderr.String())
		})
	}
}

func TestRunDsymutilChild_BuffersStderrAndReportsExitStatus(t *testing.T) {
	stderr := &bytes.Buffer{}

	err := runDsymutilChild("/bin/sh", []string{"sh", "-c", "echo 'error: failed to open CAS' >&2; exit 3"}, os.Environ(), stderr)

	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, 3, exitErr.ExitCode())
	assert.Equal(t, "error: failed to open CAS\n", stderr.String())
}

func TestRunDsymutilChild_Signals(t *testing.T) {
	for _, tt := range []struct {
		name     string
		script   string
		wantErr  error
		wantFail bool
	}{
		{name: "child killed by the forwarded signal", script: "kill -TERM $PPID; exec sleep 10", wantErr: errDsymutilInterrupted},
		{name: "child handles the forwarded signal and exits non-zero", script: "trap 'kill $!; exit 1' TERM; sleep 10 >/dev/null 2>&1 & kill -TERM $PPID; wait", wantErr: errDsymutilInterrupted},
		{name: "child killed by a cancel the shim did not see", script: "kill -TERM $$", wantErr: errDsymutilInterrupted},
		{name: "child killed by an unrelated signal", script: "kill -KILL $$", wantFail: true},
		{name: "child ignores the signal and exits 0", script: "trap '' TERM; kill -TERM $PPID; sleep 0.2; exit 0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := runDsymutilChild("/bin/sh", []string{"sh", "-c", tt.script}, os.Environ(), &bytes.Buffer{})

			switch {
			case tt.wantErr != nil:
				require.ErrorIs(t, err, tt.wantErr)
			case tt.wantFail:
				require.Error(t, err)
				assert.NotErrorIs(t, err, errDsymutilInterrupted)
			default:
				require.NoError(t, err)
			}
		})
	}
}

func TestFirstErrorLine(t *testing.T) {
	for _, tt := range []struct {
		name, stderr, want string
	}{
		{name: "bare", stderr: "warning: w\nerror: failed to open CAS: x\r\nerror: second\n", want: "failed to open CAS: x"},
		{name: "indented", stderr: "  error: indented\n", want: "indented"},
		{name: "location prefix", stderr: "/out/App: error: prefixed\n", want: "prefixed"},
		{name: "tool prefix", stderr: "dsymutil: error: tool\n", want: "tool"},
		{name: "warnings only", stderr: "warning: w\nwarning: 0~id: No such file or directory\n"},
		{name: "own notes", stderr: "note: Bitrise Build Cache: dsymutil failed with the build's CAS (exit status 1: failed to open CAS: x), rerunning without it\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, firstErrorLine([]byte(tt.stderr)))
		})
	}
}
