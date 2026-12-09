package xcode_app

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
)

// ToolchainID is shared with the TOOLCHAINS xcconfig setting so SwiftBuild
// resolves the same bundle.
const (
	ToolchainID                          = paths.XcodeToolchainBundleID
	ToolchainDisplayName                 = "Bitrise Build Cache"
	ToolchainCompatibilityVersion        = 2
	ToolchainCompatibilityVersionDisplay = "Xcode 15.0 or later"
	ToolchainInfoPlistFile               = "ToolchainInfo.plist"
)

var toolchainSymlinkedUsrDirs = []string{"lib", "libexec", "include", "share"} //nolint:gochecknoglobals // immutable layout data

// trampolinedBins is the set of usr/bin entries that get a trampoline copy
// instead of a symlink. SwiftBuild only invokes these three with the toolchain
// prefix; every other entry stays as a real-toolchain symlink so SwiftBuild's
// clang-stat-cache / ld / llvm-cas / bitcode_strip lookups keep resolving.
var trampolinedBins = map[string]struct{}{ //nolint:gochecknoglobals // immutable layout data
	"swiftc": {},
	"clang":  {},
	"swift":  {},
}

// ToolchainOverrideBuildSettingsKeys mirrors the doctor check; see
// toolchainOverrideBuildSettings for the source map.
//
//nolint:gochecknoglobals // derived from toolchainOverrideBuildSettings
var ToolchainOverrideBuildSettingsKeys = func() []string {
	m := toolchainOverrideBuildSettings("x", "y")
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	return keys
}()

func toolchainOverrideBuildSettings(proxySocketPath, pluginPath string) map[string]any {
	// Two injection paths share the same virtual namespace so CAS keys match:
	// the wrapper writes -fdepscan-prefix-map argv (clang only), and this
	// toolchain plist writes CLANG_/SWIFT_OTHER_PREFIX_MAPPINGS. The CLANG_*
	// pair matches the wrapper 1:1; the SWIFT_* pair has no wrapper counterpart
	// and was spike-validated on Xcode 26.3 (xcodebuild CLI; IDE paths rely on
	// the same build-setting expansion). Ordering is narrowest-first so a
	// DerivedData path under $HOME, or a PROJECT_TEMP_DIR under DerivedData,
	// hits the narrower rule first regardless of clang's match strategy.
	// $(SRCROOT) is per-target where the wrapper's ProjectDir is workspace-wide
	// — for multi-project workspaces CAS keys diverge between the two paths;
	// acceptable until we need to unify.
	prefixMappings := []string{
		"$(PROJECT_TEMP_DIR)=/^obj",
		"$(DERIVED_DATA_DIR)=/^dd",
		"$(SRCROOT)=/^src",
		"$(HOME)=/^home",
	}

	return map[string]any{
		"CLANG_ENABLE_COMPILE_CACHE":            "YES",
		"CLANG_ENABLE_MODULES":                  "YES",
		"CLANG_ENABLE_PREFIX_MAPPING":           "YES",
		"CLANG_OTHER_PREFIX_MAPPINGS":           prefixMappings,
		"COMPILATION_CACHE_ENABLE_CACHING":      "YES",
		"COMPILATION_CACHE_ENABLE_PLUGIN":       "YES",
		"COMPILATION_CACHE_PLUGIN_PATH":         pluginPath,
		"COMPILATION_CACHE_REMOTE_SERVICE_PATH": proxySocketPath,
		"SWIFT_ENABLE_COMPILE_CACHE":            "YES",
		"SWIFT_ENABLE_PREFIX_MAPPING":           "YES",
		"SWIFT_OTHER_PREFIX_MAPPINGS":           prefixMappings,
	}
}

// RenderToolchainInfoPlist builds a ToolchainInfo.plist carrying the
// compile-cache OverrideBuildSettings.
func RenderToolchainInfoPlist(proxySocketPath, pluginPath string) ([]byte, error) {
	if proxySocketPath == "" {
		return nil, errors.New("proxy socket path is empty")
	}
	if pluginPath == "" {
		return nil, errors.New("CAS plugin path is empty")
	}

	return []byte(marshalToolchainPlist(ToolchainID, ToolchainDisplayName, toolchainOverrideBuildSettings(proxySocketPath, pluginPath))), nil
}

// InstallToolchain writes a thin toolchain bundle that shadows
// defaultToolchainPath via symlinks and carries CAS OverrideBuildSettings.
// Idempotent.
//
// defaultToolchainPath is the resolved Xcode path used only to enumerate
// entries at install time. The symlink targets are rooted at the xcode-select
// anchor (`/var/db/xcode_select_link/Toolchains/XcodeDefault.xctoolchain`), so
// `xcode-select -s` to a different Xcode after activate retargets our
// toolchain automatically.
//
// When trampolinePath is non-empty and executable, {swiftc, clang, swift} are
// copies of that binary (ad-hoc code-signed) instead of anchor-rooted symlinks;
// every other usr/bin entry stays as a symlink.
func InstallToolchain(ctx context.Context, installPath, defaultToolchainPath, proxySocketPath, pluginPath, trampolinePath string) error {
	if installPath == "" {
		return errors.New("install path is empty")
	}
	if defaultToolchainPath == "" {
		return errors.New("default toolchain path is empty")
	}

	if err := os.RemoveAll(installPath); err != nil {
		return fmt.Errorf("clean existing toolchain bundle %s: %w", installPath, err)
	}
	if err := os.MkdirAll(installPath, 0o755); err != nil {
		return fmt.Errorf("create toolchain bundle dir %s: %w", installPath, err)
	}

	body, err := RenderToolchainInfoPlist(proxySocketPath, pluginPath)
	if err != nil {
		return fmt.Errorf("render ToolchainInfo.plist: %w", err)
	}
	plistPath := filepath.Join(installPath, ToolchainInfoPlistFile)
	if err := os.WriteFile(plistPath, body, 0o644); err != nil { //nolint:gosec // plist must be readable by Xcode
		return fmt.Errorf("write %s: %w", plistPath, err)
	}

	anchorToolchainPath := paths.XcodeSelectLinkDefaultToolchainPath()

	if err := installUsrBinEntries(ctx, installPath, defaultToolchainPath, anchorToolchainPath, trampolinePath); err != nil {
		return err
	}
	if err := symlinkTopLevelUsrDirs(installPath, defaultToolchainPath, anchorToolchainPath); err != nil {
		return err
	}
	if err := symlinkDeveloperDir(installPath, defaultToolchainPath, anchorToolchainPath); err != nil {
		return err
	}

	return nil
}

// UninstallToolchain removes the bundle and the discovery symlink, but only
// drops the symlink when it still points at installPath (so we don't clobber
// a foreign bundle that reused the same name).
func UninstallToolchain(installPath, toolchainsLinkPath string) error {
	if toolchainsLinkPath != "" {
		if target, err := os.Readlink(toolchainsLinkPath); err == nil && target == installPath {
			if err := os.Remove(toolchainsLinkPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("remove toolchain link %s: %w", toolchainsLinkPath, err)
			}
		}
	}

	if installPath == "" {
		return nil
	}

	if err := os.RemoveAll(installPath); err != nil {
		return fmt.Errorf("remove toolchain bundle %s: %w", installPath, err)
	}

	return nil
}

// ToolchainInstalled reports whether a usable toolchain bundle is in place:
// the discovery symlink points at the install path AND the install path
// carries a ToolchainInfo.plist. Either absent → not installed. Used by the
// xcconfig writer to decide whether `TOOLCHAINS = <id>` is safe to emit.
func ToolchainInstalled(installPath, toolchainsLinkPath string) bool {
	if installPath == "" || toolchainsLinkPath == "" {
		return false
	}

	target, err := os.Readlink(toolchainsLinkPath)
	if err != nil || target != installPath {
		return false
	}

	if _, err := os.Stat(filepath.Join(installPath, ToolchainInfoPlistFile)); err != nil {
		return false
	}

	return true
}

// LinkToolchain creates the discovery symlink. Replaces an existing symlink
// (stale pointer); refuses to clobber a non-symlink the user put there.
func LinkToolchain(installPath, toolchainsLinkPath string) error {
	if toolchainsLinkPath == "" {
		return errors.New("toolchains link path is empty")
	}
	if installPath == "" {
		return errors.New("install path is empty")
	}

	if err := os.MkdirAll(filepath.Dir(toolchainsLinkPath), 0o755); err != nil {
		return fmt.Errorf("create toolchains link dir %s: %w", filepath.Dir(toolchainsLinkPath), err)
	}

	if info, err := os.Lstat(toolchainsLinkPath); err == nil {
		if info.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("toolchains link path %s exists and is not a symlink; refusing to replace", toolchainsLinkPath)
		}
		if err := os.Remove(toolchainsLinkPath); err != nil {
			return fmt.Errorf("replace existing toolchains link %s: %w", toolchainsLinkPath, err)
		}
	}

	if err := os.Symlink(installPath, toolchainsLinkPath); err != nil {
		return fmt.Errorf("symlink %s -> %s: %w", toolchainsLinkPath, installPath, err)
	}

	return nil
}

// installUsrBinEntries copies trampolinePath over {swiftc, clang, swift};
// symlinks everything else to the xcode-select anchor.
func installUsrBinEntries(ctx context.Context, installPath, defaultToolchainPath, anchorToolchainPath, trampolinePath string) error {
	srcBin := filepath.Join(defaultToolchainPath, "usr", "bin")
	anchorBin := filepath.Join(anchorToolchainPath, "usr", "bin")
	dstBin := filepath.Join(installPath, "usr", "bin")

	if err := os.MkdirAll(dstBin, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", dstBin, err)
	}

	entries, err := os.ReadDir(srcBin)
	if err != nil {
		return fmt.Errorf("read default toolchain usr/bin %s: %w", srcBin, err)
	}

	trampolineReady := trampolinePath != "" && isExecutable(trampolinePath)

	for _, e := range entries {
		src := filepath.Join(anchorBin, e.Name())
		dst := filepath.Join(dstBin, e.Name())

		if _, ok := trampolinedBins[e.Name()]; ok && trampolineReady {
			if err := installTrampolineCopy(ctx, trampolinePath, dst); err != nil {
				return err
			}

			continue
		}

		if err := os.Symlink(src, dst); err != nil {
			return fmt.Errorf("symlink %s -> %s: %w", dst, src, err)
		}
	}

	return nil
}

func installTrampolineCopy(ctx context.Context, trampolinePath, dst string) error {
	src, err := os.Open(trampolinePath) //nolint:gosec // trampolinePath comes from paths.TrampolineBinary
	if err != nil {
		return fmt.Errorf("open trampoline %s: %w", trampolinePath, err)
	}
	defer func() { _ = src.Close() }()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return fmt.Errorf("open trampoline dst %s: %w", dst, err)
	}

	if _, err := io.Copy(out, src); err != nil {
		_ = out.Close()

		return fmt.Errorf("copy trampoline to %s: %w", dst, err)
	}

	if err := out.Close(); err != nil {
		return fmt.Errorf("close trampoline dst %s: %w", dst, err)
	}

	codesignTrampoline(ctx, dst)

	return nil
}

// codesignTrampoline runs an ad-hoc code-sign on the installed shim. macOS
// refuses to launch an unsigned binary from the toolchain bundle, so this is
// not optional. Failures are swallowed because codesign is absent on non-mac
// test runs where the install still needs to succeed structurally.
func codesignTrampoline(ctx context.Context, path string) {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second) //nolint:mnd // ample for a local codesign
	defer cancel()
	//nolint:gosec // fixed binary + path from our own install
	cmd := exec.CommandContext(cctx, "/usr/bin/codesign", "--sign", "-", "--force", "--timestamp=none", path)
	_ = cmd.Run()
}

func isExecutable(path string) bool {
	fi, err := os.Stat(path)
	if err != nil {
		return false
	}

	return fi.Mode().IsRegular() && (fi.Mode().Perm()&0o111) != 0
}

func symlinkTopLevelUsrDirs(installPath, defaultToolchainPath, anchorToolchainPath string) error {
	for _, name := range toolchainSymlinkedUsrDirs {
		src := filepath.Join(defaultToolchainPath, "usr", name)
		if _, err := os.Stat(src); errors.Is(err, fs.ErrNotExist) {
			continue
		}

		dst := filepath.Join(installPath, "usr", name)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return fmt.Errorf("create %s: %w", filepath.Dir(dst), err)
		}
		anchorSrc := filepath.Join(anchorToolchainPath, "usr", name)
		if err := os.Symlink(anchorSrc, dst); err != nil {
			return fmt.Errorf("symlink %s -> %s: %w", dst, anchorSrc, err)
		}
	}

	return nil
}

func symlinkDeveloperDir(installPath, defaultToolchainPath, anchorToolchainPath string) error {
	src := filepath.Join(defaultToolchainPath, "Developer")
	if _, err := os.Stat(src); errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	dst := filepath.Join(installPath, "Developer")
	anchorSrc := filepath.Join(anchorToolchainPath, "Developer")
	if err := os.Symlink(anchorSrc, dst); err != nil {
		return fmt.Errorf("symlink %s -> %s: %w", dst, anchorSrc, err)
	}

	return nil
}

// marshalToolchainPlist is hand-written because encoding/xml does not emit the
// DOCTYPE Xcode's plist parser requires. Nil overrideSettings omits the key.
func marshalToolchainPlist(id, displayName string, overrideSettings map[string]any) string {
	keys := make([]string, 0, len(overrideSettings))
	for k := range overrideSettings {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b strings.Builder
	b.WriteString(xml.Header)
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">`)
	b.WriteString("\n")
	b.WriteString(`<plist version="1.0">` + "\n")
	b.WriteString("<dict>\n")
	writeKey(&b, "Identifier")
	writeString(&b, id)
	writeKey(&b, "DisplayName")
	writeString(&b, displayName)
	writeKey(&b, "CompatibilityVersion")
	fmt.Fprintf(&b, "\t<integer>%d</integer>\n", ToolchainCompatibilityVersion)
	writeKey(&b, "CompatibilityVersionDisplayString")
	writeString(&b, ToolchainCompatibilityVersionDisplay)
	if overrideSettings != nil {
		writeKey(&b, "OverrideBuildSettings")
		b.WriteString("\t<dict>\n")
		for _, k := range keys {
			b.WriteString("\t\t<key>")
			b.WriteString(xmlEscape(k))
			b.WriteString("</key>\n")
			writeOverrideValue(&b, overrideSettings[k])
		}
		b.WriteString("\t</dict>\n")
	}
	b.WriteString("</dict>\n</plist>\n")

	return b.String()
}

func writeOverrideValue(b *strings.Builder, v any) {
	switch val := v.(type) {
	case string:
		b.WriteString("\t\t<string>")
		b.WriteString(xmlEscape(val))
		b.WriteString("</string>\n")
	case []string:
		b.WriteString("\t\t<array>\n")
		for _, s := range val {
			b.WriteString("\t\t\t<string>")
			b.WriteString(xmlEscape(s))
			b.WriteString("</string>\n")
		}
		b.WriteString("\t\t</array>\n")
	default:
		panic(fmt.Sprintf("toolchain plist writer: unsupported value type %T", v))
	}
}

func writeKey(b *strings.Builder, key string) {
	b.WriteString("\t<key>")
	b.WriteString(xmlEscape(key))
	b.WriteString("</key>\n")
}

func writeString(b *strings.Builder, s string) {
	b.WriteString("\t<string>")
	b.WriteString(xmlEscape(s))
	b.WriteString("</string>\n")
}

func xmlEscape(s string) string {
	var buf strings.Builder
	_ = xml.EscapeText(&buf, []byte(s))

	return buf.String()
}
