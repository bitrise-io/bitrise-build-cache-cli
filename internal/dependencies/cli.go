package dependencies

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"

	"github.com/bitrise-io/go-utils/v2/log"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/clibin"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
)

const cliModulePath = "github.com/bitrise-io/bitrise-build-cache-cli/v3"

// CLITool returns a Tool that installs the bitrise-build-cache binary
// matching the version embedded in the current binary's module dependencies.
// When the current process IS the CLI binary (e.g. dev builds via `go run`),
// it self-installs by copying the running executable to the install dir.
func CLITool() (Tool, error) {
	version, err := cliVersion()
	if err != nil {
		return Tool{}, fmt.Errorf("determine CLI version: %w", err)
	}

	install := func(ctx context.Context, dir string, logger log.Logger) error {
		return installFromMirrors(
			ctx, dir, logger,
			[]string{
				cliGitHubDownloadURL(version, runtime.GOOS, runtime.GOARCH),
				cliGARDownloadURL(version, runtime.GOOS, runtime.GOARCH),
			},
			paths.CLIBinaryName,
		)
	}

	if isMainCLIBinary() {
		install = func(ctx context.Context, dir string, logger log.Logger) error {
			_, _, err := clibin.InstallCLIAt(ctx, dir, clibin.InstallOpts{}, logger)

			return err //nolint:wrapcheck
		}
	}

	return Tool{
		Name:    paths.CLIBinaryName,
		Version: version,
		Install: install,
	}, nil
}

// isMainCLIBinary reports whether the current process IS the CLI binary
// (as opposed to a step binary that embeds it as a dependency).
func isMainCLIBinary() bool {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}

	return info.Main.Path == cliModulePath
}

func cliVersion() (string, error) {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "", fmt.Errorf("failed to read build info")
	}

	if info.Main.Path == cliModulePath {
		// We ARE the CLI binary. Use the embedded version if available,
		// otherwise return "" — the caller will see IsInstalled() == true
		// and skip installation.
		return strings.TrimPrefix(info.Main.Version, "v"), nil
	}

	// When embedded as a dependency (e.g. in a step binary), find it in Deps.
	for _, dep := range info.Deps {
		if dep.Path == cliModulePath {
			return strings.TrimPrefix(dep.Version, "v"), nil
		}
	}

	return "", fmt.Errorf("module %s not found in build info (main=%s, version=%s)", cliModulePath, info.Main.Path, info.Main.Version)
}

func cliGitHubDownloadURL(version, goos, goarch string) string {
	return fmt.Sprintf(
		"https://github.com/bitrise-io/bitrise-build-cache-cli/releases/download/v%s/%s_%s_%s_%s.tar.gz",
		version, paths.CLIBinaryName, version, goos, goarch,
	)
}

func cliGARDownloadURL(version, goos, goarch string) string {
	pkg := fmt.Sprintf("%s_%s_%s.tar.gz", paths.CLIBinaryName, goos, goarch)
	filename := fmt.Sprintf("%s_%s_%s_%s.tar.gz", paths.CLIBinaryName, version, goos, goarch)

	return garDownloadURL(pkg, version, filename)
}

// installFromMirrors tries each URL in order; returns once one succeeds.
// On total failure the joined error chain is returned.
func installFromMirrors(ctx context.Context, dir string, logger log.Logger, urls []string, binaryName string) error {
	if len(urls) == 0 {
		return fmt.Errorf("no download URLs provided for %s", binaryName)
	}

	errs := make([]error, 0, len(urls))

	for i, url := range urls {
		logger.Debugf("Trying mirror %d/%d: %s", i+1, len(urls), url)

		err := downloadAndExtract(ctx, url, dir, binaryName)
		if err == nil {
			if i > 0 {
				logger.Infof("Installed %s from fallback mirror %d/%d", binaryName, i+1, len(urls))
			}

			return nil
		}

		logger.Debugf("Mirror %d/%d failed: %v", i+1, len(urls), err)
		errs = append(errs, fmt.Errorf("mirror %d (%s): %w", i+1, url, err))
	}

	return fmt.Errorf("all %d mirrors failed for %s: %w", len(urls), binaryName, errors.Join(errs...))
}

func downloadAndExtract(ctx context.Context, url, dir, binaryName string) error {
	resp, err := downloadFile(ctx, url)
	if err != nil {
		return fmt.Errorf("download: %w", err)
	}
	defer resp.Close()

	destPath := filepath.Join(dir, binaryName)
	if err := extractBinaryFromTarGz(resp, binaryName, destPath); err != nil {
		return fmt.Errorf("extract binary: %w", err)
	}

	if err := os.Chmod(destPath, 0o755); err != nil {
		return fmt.Errorf("chmod: %w", err)
	}

	return nil
}

func extractBinaryFromTarGz(r io.Reader, name, destPath string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("create gzip reader: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			return fmt.Errorf("binary %s not found in archive", name)
		}
		if err != nil {
			return fmt.Errorf("read tar entry: %w", err)
		}

		if filepath.Base(header.Name) == name && header.Typeflag == tar.TypeReg {
			f, err := os.Create(destPath)
			if err != nil {
				return fmt.Errorf("create file: %w", err)
			}
			defer f.Close()

			if _, err := io.Copy(f, io.LimitReader(tr, header.Size)); err != nil {
				os.Remove(destPath)

				return fmt.Errorf("write binary: %w", err)
			}

			return nil
		}
	}
}
