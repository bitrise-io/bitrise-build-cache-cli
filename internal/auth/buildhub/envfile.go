package buildhub

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/auth"
)

// vmEnvFileName is the file in the user's home that instance-manager writes the VM token
// pair to as KEY=value lines, for processes that do not inherit it from the environment.
const vmEnvFileName = ".bitrise-vm.env"

const vmEnvFileMaxSize = 64 * 1024

// Process-wide, as the file only changes when the machine restarts.
var vmEnvFiles sync.Map //nolint:gochecknoglobals

// vmEnvFileVars returns the VM token pair from the env file in the home envs names, read
// once per process. A missing or unreadable file yields no values.
func vmEnvFileVars(envs map[string]string) map[string]string {
	home := envs["HOME"]
	if home == "" {
		return nil
	}

	path := filepath.Join(home, vmEnvFileName)
	if vars, ok := vmEnvFiles.Load(path); ok {
		return vars.(map[string]string) //nolint:forcetypeassert // only this type is stored
	}

	vars, _ := vmEnvFiles.LoadOrStore(path, readVMEnvFile(path))

	return vars.(map[string]string) //nolint:forcetypeassert // only this type is stored
}

func readVMEnvFile(path string) map[string]string {
	vars := map[string]string{}

	file, err := os.Open(path)
	if err != nil {
		return vars
	}
	defer func() { _ = file.Close() }()

	scanner := bufio.NewScanner(io.LimitReader(file, vmEnvFileMaxSize))
	for scanner.Scan() {
		key, value, ok := strings.Cut(scanner.Text(), "=")
		key = strings.TrimSpace(key)
		if ok && (key == auth.EnvVMToken || key == auth.EnvVMTokenURL) {
			vars[key] = strings.TrimSpace(value)
		}
	}

	return vars
}
