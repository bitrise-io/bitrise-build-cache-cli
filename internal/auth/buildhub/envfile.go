package buildhub

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth"
)

// vmEnvFileName is the KEY=value file in the user's home holding the VM token pair.
const vmEnvFileName = ".bitrise-vm.env"

const vmEnvFileMaxSize = 64 * 1024

type vmEnvFile struct {
	modTime time.Time
	size    int64
	vars    map[string]string
}

// Process-wide; an entry is reused only while the file's size and mtime are unchanged.
var vmEnvFiles sync.Map //nolint:gochecknoglobals

// vmEnvFileVars returns the VM token pair from the env file in envs' HOME. A missing or
// unreadable file yields no values and is looked for again on the next call.
func vmEnvFileVars(envs map[string]string) map[string]string {
	home := envs["HOME"]
	if home == "" {
		return nil
	}

	path := filepath.Join(home, vmEnvFileName)
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}

	if cached, ok := vmEnvFiles.Load(path); ok {
		file := cached.(vmEnvFile) //nolint:forcetypeassert // only this type is stored
		if file.size == info.Size() && file.modTime.Equal(info.ModTime()) {
			return file.vars
		}
	}

	vars, ok := readVMEnvFile(path)
	if ok {
		vmEnvFiles.Store(path, vmEnvFile{modTime: info.ModTime(), size: info.Size(), vars: vars})
	}

	return vars
}

// readVMEnvFile yields nothing from a file over the size cap, rather than a pair cut
// short by it.
func readVMEnvFile(path string) (map[string]string, bool) {
	file, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer func() { _ = file.Close() }()

	content, err := io.ReadAll(io.LimitReader(file, vmEnvFileMaxSize+1))
	if err != nil {
		return nil, false
	}

	vars := map[string]string{}
	if len(content) > vmEnvFileMaxSize {
		return vars, true
	}

	for line := range strings.Lines(string(content)) {
		key, value, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if ok && (key == auth.EnvVMToken || key == auth.EnvVMTokenURL) {
			vars[key] = strings.TrimSpace(value)
		}
	}

	return vars, true
}
