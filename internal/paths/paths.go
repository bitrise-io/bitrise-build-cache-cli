// Package paths centralises the on-disk locations the CLI reads and writes.
// One package so the layout under ~/.local/state/bitrise-build-cache stays
// consistent across versioncheck, refresh, and the
// future Xcelerate / ccache state dirs.
package paths

import (
	"fmt"
	"os"
	"path/filepath"
)

// Relative dirs under $HOME.
const (
	// StateDirRelative is the shared per-user state root.
	StateDirRelative = ".local/state/bitrise-build-cache"

	// LaunchAgentsDirRelative is macOS's per-user LaunchAgents location.
	LaunchAgentsDirRelative = "Library/LaunchAgents"

	// SystemdUserDirRelative is Linux's per-user systemd unit dir.
	SystemdUserDirRelative = ".config/systemd/user"

	// BitriseRootRelative is the shared per-user dir under $HOME holding the cache root + stable CLI binary.
	BitriseRootRelative = ".bitrise"

	// XcelerateRootRelative is the per-user Xcelerate config root (~/.bitrise-xcelerate).
	XcelerateRootRelative = ".bitrise-xcelerate"

	// XcodeAppOverrideXCConfigFileName is the override xcconfig under XcelerateRoot
	// written by `activate xcode` and consumed by `xcode link`.
	XcodeAppOverrideXCConfigFileName = "xcode-app.xcconfig"

	// XcodeToolchainBundleID doubles as the TOOLCHAINS xcconfig value.
	XcodeToolchainBundleID = "io.bitrise.cas.xctoolchain"

	xcodeToolchainSubdir = "toolchain"

	// XcodeToolchainsLinkDirRelative is the per-user dir Xcode scans for toolchain bundles.
	XcodeToolchainsLinkDirRelative = "Library/Developer/Toolchains"

	// XcodeSelectLinkPath is the active-Xcode anchor symlink `xcode-select -s` maintains.
	XcodeSelectLinkPath = "/var/db/xcode_select_link"

	// AppleCASPluginRelative is the stock CAS plugin's position inside a developer dir.
	AppleCASPluginRelative = "usr/lib/libToolchainCASPlugin.dylib"

	// XcodeAppSiblingXCConfigFileName is the xcconfig `xcode link` writes next to a
	// .xcodeproj when a build configuration has no baseConfigurationReference.
	XcodeAppSiblingXCConfigFileName = ".bitrise-build-cache.xcconfig"

	// BitriseBuildCacheDirRelative is the repo-local config dir committed alongside the source
	// tree, holding files such as the persisted xcode-{build,test}.json invocation specs.
	BitriseBuildCacheDirRelative = ".bitrise-build-cache"

	// ProxySocketName is the xcelerate proxy unix-socket filename (lives under the OS temp dir).
	ProxySocketName = "xcelerate-proxy.sock"

	// ProxyPidFileName is the xcelerate proxy pid file written into XcelerateRoot.
	ProxyPidFileName = "proxy.pid"

	// CcacheSocketName is the ccache IPC unix-socket filename (lives under the OS temp dir).
	CcacheSocketName = "ccache-ipc.sock"

	// xcelerateStateRelative is the per-user xcelerate state root.
	xcelerateStateRelative = ".local/state/xcelerate"

	// xcelerateLogsSubdir is the per-user xcelerate log dir under XcelerateStateDir.
	xcelerateLogsSubdir = "logs"

	// xcelerateEnrichmentSubdir holds every persisted-state artefact the
	// enrichment watcher and retry queue share.
	xcelerateEnrichmentSubdir = "enrichment"

	// xcelerateSessionsSubdir holds per-connection sidecar JSON files the
	// proxy writes on close, consumed by the enrichment side.
	xcelerateSessionsSubdir = "sessions"

	// xcelerateWrapperlessSubdir holds the wrapperless pipeline's on-disk
	// fallbacks (slim-PUT retry queue, etc).
	xcelerateWrapperlessSubdir = "wrapperless"

	// wrapperlessPendingSlimFilename is the NDJSON ledger the slim emitter
	// appends to on PUT failure; drained by Emitter's background retrier.
	wrapperlessPendingSlimFilename = "pending-slim.ndjson"

	// wrapperlessPendingEnrichedFilename is the NDJSON ledger the enriched
	// emitter appends to on PUT failure; drained alongside the slim ledger.
	wrapperlessPendingEnrichedFilename = "pending-enriched.ndjson"

	// wrapperlessHandledManifestsFilename is the NDJSON ledger of
	// LogStoreManifest uniqueIdentifiers the DDWatcher has already
	// emitted. Mirrors enrichment's handled-manifests file in shape but
	// is scoped to the wrapperless flow's own set so the two cannot
	// collide across restarts.
	wrapperlessHandledManifestsFilename = "handled-manifests.ndjson"

	// xcelerateBuildAnalyzerPriorSubdir holds the build analyzer's pre-build build.db copies.
	xcelerateBuildAnalyzerPriorSubdir = "build-analyzer-prior"

	// buildAnalyzerCapturesSubdir holds a dir per copy taken; buildAnalyzerKeptSubdir a slot per DerivedData.
	buildAnalyzerCapturesSubdir = "captures"
	buildAnalyzerKeptSubdir     = "kept"

	// BuildAnalyzerKeptOwnerFileName in a kept slot holds the DerivedData's path, dated to the copy.
	BuildAnalyzerKeptOwnerFileName = "derived-data"

	// handledManifestsFilename is the NDJSON append-only log of xcactivitylog UUIDs
	// the Watcher has already emitted, so a proxy restart doesn't replay historic manifests.
	handledManifestsFilename = "handled-manifests.ndjson"

	// ccacheLogsRelative is the per-user ccache log dir.
	ccacheLogsRelative = ".local/state/ccache/logs"

	// invocationsSubdir holds the per-day NDJSON invocation log files.
	invocationsSubdir = "invocations"

	pendingInvocationsFilename = "pending-invocations.ndjson"

	enrichmentHealthFilename = "health.json"

	authRefreshLockFilename = "auth-refresh.lock"

	bazelCredHelperWarnFilename = "bazel-credhelper-warned" //nolint:gosec // marker filename, not a credential

	// bitriseCacheSubdir is the per-tool cache/marker root used by activate, refresh, and child-stats.
	bitriseCacheSubdir = "cache"

	// childStatsLedgerSubdir holds one child-stats ledger dir per parent invocation under BitriseCacheRoot.
	childStatsLedgerSubdir = "invocations"

	invocationParentRecordFilename = "parent.json"

	// xcelerateBinSubdir holds the xcelerate wrapper scripts (xcodebuild / xcrun) and CLI copy.
	xcelerateBinSubdir = "bin"

	// xcelerateToolchainSubdir holds the per-user trampoline cache under XcelerateRoot.
	xcelerateToolchainSubdir = "toolchain"

	// xcelerateConfigFile is the JSON config file written by `activate xcode`.
	xcelerateConfigFile = "config.json"

	// xcodeManagedDerivedDataTool is the per-workspace DD root managed by the wrapper.
	xcodeManagedDerivedDataTool = "xcode-dd"

	// xcodeManagedProjectTempDirTool is the per-workspace PROJECT_TEMP_DIR root managed by the wrapper.
	xcodeManagedProjectTempDirTool = "xcode-ptd"

	xcodeManagedCASTool = "xcode-cas"

	// gradleInitScriptRelative is the per-user gradle init script written by `activate gradle`.
	gradleInitScriptRelative = ".gradle/init.d/bitrise-build-cache.init.gradle.kts"

	// ProjectMarkerFilename is the per-project opt-in file consulted by every tool activator.
	ProjectMarkerFilename = ".bitrise-build-cache.json"

	buildCacheMachineConfigFilename = "config.json"

	// XcodeManagedDerivedDataManifestGlobRelative is the HOME-relative glob matching
	// LogStoreManifest.plist under every wrapper-owned DerivedData workspace-sha.
	XcodeManagedDerivedDataManifestGlobRelative = BitriseRootRelative + "/" + bitriseCacheSubdir + "/" + xcodeManagedDerivedDataTool + "/*/Logs/*/LogStoreManifest.plist"

	// XcodeBuildRequestHashGlobRelative is the DD-interior glob matching the
	// per-build-request `<32-hex>.xcbuilddata` dirs Xcode writes under a
	// DerivedData workspace root. Each ⌘B creates a new entry whose basename
	// (minus suffix) is the build-request hash; the proxy watches these so it
	// can reseat the derived InvocationID per IDE ⌘B.
	XcodeBuildRequestHashGlobRelative = xcodeBuildDataRelative + "/*" + XcodeBuildDataDirSuffix

	// XcodeIndexBuildRequestHashGlobRelative is the index-store sibling of
	// XcodeBuildRequestHashGlobRelative; the live-index build Xcode runs as the
	// user types writes its own XCBuildData dirs under Index.noindex. Watched
	// alongside the build glob so an index-only rebuild still mints a fresh
	// InvocationID.
	XcodeIndexBuildRequestHashGlobRelative = "Index.noindex/" + XcodeBuildRequestHashGlobRelative

	// xcodeBuildDataRelative is the DerivedData-relative dir holding build.db
	// and the per-build-request `<hash>.xcbuilddata` dirs.
	xcodeBuildDataRelative = "Build/Intermediates.noindex/XCBuildData"

	// XcodeBuildDataDirSuffix ends each per-build-request dir under XcodeBuildDataDir.
	XcodeBuildDataDirSuffix = ".xcbuilddata"

	// XcodeBuildManifestFileName is the llbuild manifest in each `<hash>.xcbuilddata` dir.
	XcodeBuildManifestFileName = "manifest.json"

	// XcodeBuildRequestFileName is the build request beside XcodeBuildManifestFileName.
	XcodeBuildRequestFileName = "build-request.json"

	// XcodeProjectSuffix and XcodeWorkspaceSuffix end a build request's containerPath; any other
	// container is a Swift package dir.
	XcodeProjectSuffix   = ".xcodeproj"
	XcodeWorkspaceSuffix = ".xcworkspace"

	// swiftPackageResolvedFileName pins the versions of a Swift package graph's packages.
	swiftPackageResolvedFileName = "Package.resolved"

	// xcodeProjectWorkspaceDirName is the workspace each .xcodeproj embeds.
	xcodeProjectWorkspaceDirName = "project.xcworkspace"

	// xcodeWorkspaceSwiftPMRelative is the workspace-relative dir holding its Package.resolved.
	xcodeWorkspaceSwiftPMRelative = "xcshareddata/swiftpm"

	// XcodeBuildDBFileName is llbuild's database, shared by every build request, directly under XcodeBuildDataDir.
	XcodeBuildDBFileName = "build.db"

	// XcodeBuildDBWALSuffix ends the write-ahead log SQLite keeps beside XcodeBuildDBFileName.
	XcodeBuildDBWALSuffix = "-wal"

	// XcodeBuildDBJournalSuffix ends the rollback journal SQLite keeps beside XcodeBuildDBFileName.
	XcodeBuildDBJournalSuffix = "-journal"

	// xcodeBuildLogsRelative is the DerivedData-relative dir holding build .xcactivitylogs.
	xcodeBuildLogsRelative = "Logs/Build"
)

// The Trampoline* constants below are referenced by the trampoline package via
// string literal — keeps the trampoline binary free of internal/paths imports.

// TrampolineRealpathCachePrefix prefixes xcrun fallback cache files written
// by the trampoline.
const TrampolineRealpathCachePrefix = "bitrise-tc-realpath-"

// TrampolineStartLockFilename names the exclusive flock the trampoline grabs
// before firing an autostart.
const TrampolineStartLockFilename = "bitrise-xcelerate-starting.lock"

// TrampolineRemarkSentinelPrefix prefixes per-proxy-session sentinel files the
// trampoline atomically creates to dedup the engagement remark across shim
// processes.
const TrampolineRemarkSentinelPrefix = "bitrise-xcelerate-remark-"

// TrampolineVisitURLSentinelPrefix prefixes per-InvocationID sentinel files
// the trampoline atomically creates to dedup the Visit URL remark across shim
// processes. Keyed by the derived InvocationID so each distinct xcodebuild /
// Xcode / SWBBuildService anchor gets exactly one URL printed.
const TrampolineVisitURLSentinelPrefix = "bitrise-xcelerate-visit-"

// CLIBinaryName is the on-disk name of the CLI executable.
const CLIBinaryName = "bitrise-build-cache"

// Paths resolves on-disk locations rooted at a single home directory.
type Paths struct {
	Home string
}

// FromHome returns Paths rooted at the supplied home dir.
func FromHome(home string) Paths {
	return Paths{Home: home}
}

// Default returns Paths rooted at the current user's home dir.
func Default() (Paths, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Paths{}, fmt.Errorf("resolve user home dir: %w", err)
	}

	return Paths{Home: home}, nil
}

// StateDir is the absolute path of the per-user state root.
func (p Paths) StateDir() string {
	return filepath.Join(p.Home, StateDirRelative)
}

// StateFile returns the absolute path of a file under StateDir.
func (p Paths) StateFile(name string) string {
	return filepath.Join(p.StateDir(), name)
}

func (p Paths) AuthRefreshLockFile() string {
	return p.StateFile(authRefreshLockFilename)
}

func (p Paths) BazelCredHelperWarnFile() string {
	return p.StateFile(bazelCredHelperWarnFilename)
}

// LaunchAgentsDir is the absolute path of the per-user macOS LaunchAgents dir.
func (p Paths) LaunchAgentsDir() string {
	return filepath.Join(p.Home, LaunchAgentsDirRelative)
}

// SystemdUserDir is the absolute path of the per-user systemd unit dir.
func (p Paths) SystemdUserDir() string {
	return filepath.Join(p.Home, SystemdUserDirRelative)
}

func (p Paths) InvocationsDir() string {
	return filepath.Join(p.StateDir(), invocationsSubdir)
}

func (p Paths) InvocationsFile(day string) string {
	return filepath.Join(p.InvocationsDir(), day+".ndjson")
}

func (p Paths) PendingInvocationsFile() string {
	return filepath.Join(p.XcelerateEnrichmentDir(), pendingInvocationsFilename)
}

func (p Paths) EnrichmentHealthFile() string {
	return filepath.Join(p.XcelerateEnrichmentDir(), enrichmentHealthFilename)
}

// PlistPath returns the per-user LaunchAgent plist path for the given label.
func (p Paths) PlistPath(label string) string {
	return filepath.Join(p.LaunchAgentsDir(), label+".plist")
}

// UnitPath returns the systemd --user unit file path for the given name.
func (p Paths) UnitPath(unitName string) string {
	return filepath.Join(p.SystemdUserDir(), unitName+".service")
}

// BitriseRoot is the absolute path of the per-user ~/.bitrise dir.
func (p Paths) BitriseRoot() string {
	return filepath.Join(p.Home, BitriseRootRelative)
}

// BitriseCacheRoot is the per-user cache root ~/.bitrise/cache.
func (p Paths) BitriseCacheRoot() string {
	return filepath.Join(p.BitriseRoot(), bitriseCacheSubdir)
}

// BitriseCacheDir is the per-tool cache/marker dir under ~/.bitrise/cache.
func (p Paths) BitriseCacheDir(tool string) string {
	return filepath.Join(p.BitriseCacheRoot(), tool)
}

// ChildStatsLedgerRoot holds one child-stats ledger dir per parent invocation.
func (p Paths) ChildStatsLedgerRoot() string {
	return p.BitriseCacheDir(childStatsLedgerSubdir)
}

// InvocationParentRecordFile is the wrapper's parent record inside parentID's child-stats ledger dir.
func (p Paths) InvocationParentRecordFile(parentID string) string {
	return filepath.Join(p.ChildStatsLedgerRoot(), parentID, invocationParentRecordFilename)
}

// MachineConfigFile is the absolute path of the machine-wide build-cache config file.
func (p Paths) MachineConfigFile() string {
	return filepath.Join(p.BitriseCacheRoot(), buildCacheMachineConfigFilename)
}

func (p Paths) MachineConfigTempFile() string {
	return filepath.Join(p.BitriseCacheRoot(), "."+buildCacheMachineConfigFilename+".tmp")
}

// BitriseCacheFile returns a file path under BitriseCacheDir(tool).
func (p Paths) BitriseCacheFile(tool, name string) string {
	return filepath.Join(p.BitriseCacheDir(tool), name)
}

// XcelerateRoot is the absolute path of ~/.bitrise-xcelerate.
func (p Paths) XcelerateRoot() string {
	return filepath.Join(p.Home, XcelerateRootRelative)
}

// XcelerateConfigFile returns ~/.bitrise-xcelerate/config.json.
func (p Paths) XcelerateConfigFile() string {
	return filepath.Join(p.XcelerateRoot(), xcelerateConfigFile)
}

// XcelerateBinDir returns ~/.bitrise-xcelerate/bin.
func (p Paths) XcelerateBinDir() string {
	return filepath.Join(p.XcelerateRoot(), xcelerateBinSubdir)
}

// XcelerateBinFile returns a file path under XcelerateBinDir.
func (p Paths) XcelerateBinFile(name string) string {
	return filepath.Join(p.XcelerateBinDir(), name)
}

// TrampolineBinary returns the cached universal trampoline path for a CLI
// version under ~/.bitrise-xcelerate/toolchain/.
func (p Paths) TrampolineBinary(cliVersion string) string {
	return filepath.Join(p.XcelerateRoot(), xcelerateToolchainSubdir, "trampoline-"+cliVersion+"-universal")
}

// XcodeAppOverrideXCConfigFile returns ~/.bitrise-xcelerate/xcode-app.xcconfig.
func (p Paths) XcodeAppOverrideXCConfigFile() string {
	return filepath.Join(p.XcelerateRoot(), XcodeAppOverrideXCConfigFileName)
}

// XcodeToolchainBundleDir is the install path (~/.bitrise-xcelerate/toolchain/<id>).
func (p Paths) XcodeToolchainBundleDir() string {
	return filepath.Join(p.XcelerateRoot(), xcodeToolchainSubdir, XcodeToolchainBundleID)
}

// XcodeToolchainsLinkPath is the discovery symlink (~/Library/Developer/Toolchains/<id>).
func (p Paths) XcodeToolchainsLinkPath() string {
	return filepath.Join(p.Home, XcodeToolchainsLinkDirRelative, XcodeToolchainBundleID)
}

// ProxySocketPath returns the xcelerate proxy unix-socket path under the supplied temp dir.
func (p Paths) ProxySocketPath(tempDir string) string {
	return filepath.Join(tempDir, ProxySocketName)
}

// CcacheSocketPath returns the ccache IPC unix-socket path under the supplied temp dir.
func (p Paths) CcacheSocketPath(tempDir string) string {
	return filepath.Join(tempDir, CcacheSocketName)
}

// XcelerateStateDir returns ~/.local/state/xcelerate.
func (p Paths) XcelerateStateDir() string {
	return filepath.Join(p.Home, xcelerateStateRelative)
}

// XcelerateLogDir returns ~/.local/state/xcelerate/logs.
func (p Paths) XcelerateLogDir() string {
	return filepath.Join(p.XcelerateStateDir(), xcelerateLogsSubdir)
}

// XcelerateEnrichmentDir returns ~/.local/state/xcelerate/enrichment.
func (p Paths) XcelerateEnrichmentDir() string {
	return filepath.Join(p.XcelerateStateDir(), xcelerateEnrichmentSubdir)
}

// XcelerateSessionsDir returns ~/.local/state/xcelerate/sessions, where the
// proxy drops per-connection sidecar JSON files on close.
func (p Paths) XcelerateSessionsDir() string {
	return filepath.Join(p.XcelerateStateDir(), xcelerateSessionsSubdir)
}

// XcelerateWrapperlessDir returns ~/.local/state/xcelerate/wrapperless.
func (p Paths) XcelerateWrapperlessDir() string {
	return filepath.Join(p.XcelerateStateDir(), xcelerateWrapperlessSubdir)
}

// WrapperlessPendingSlimPath returns the NDJSON retry file the slim emitter
// appends to after a PUT failure.
func (p Paths) WrapperlessPendingSlimPath() string {
	return filepath.Join(p.XcelerateWrapperlessDir(), wrapperlessPendingSlimFilename)
}

// WrapperlessPendingEnrichedPath returns the NDJSON retry file the enriched
// emitter appends to after a PUT failure.
func (p Paths) WrapperlessPendingEnrichedPath() string {
	return filepath.Join(p.XcelerateWrapperlessDir(), wrapperlessPendingEnrichedFilename)
}

// WrapperlessHandledManifestsPath returns the NDJSON ledger of
// LogStoreManifest uniqueIdentifiers the DDWatcher has already emitted.
// Persisted so a proxy restart within seedStaleGrace of a sealed build does
// not emit a duplicate row for the same user action.
func (p Paths) WrapperlessHandledManifestsPath() string {
	return filepath.Join(p.XcelerateWrapperlessDir(), wrapperlessHandledManifestsFilename)
}

// BuildAnalyzerPriorDir returns ~/.local/state/xcelerate/build-analyzer-prior.
func (p Paths) BuildAnalyzerPriorDir() string {
	return filepath.Join(p.XcelerateStateDir(), xcelerateBuildAnalyzerPriorSubdir)
}

// BuildAnalyzerCapturesDir returns ~/.local/state/xcelerate/build-analyzer-prior/captures.
func (p Paths) BuildAnalyzerCapturesDir() string {
	return filepath.Join(p.BuildAnalyzerPriorDir(), buildAnalyzerCapturesSubdir)
}

// BuildAnalyzerKeptDir returns ~/.local/state/xcelerate/build-analyzer-prior/kept.
func (p Paths) BuildAnalyzerKeptDir() string {
	return filepath.Join(p.BuildAnalyzerPriorDir(), buildAnalyzerKeptSubdir)
}

// HandledManifestsFile returns the NDJSON log the enrichment Watcher uses to
// persist which xcactivitylog UUIDs have already been emitted across restarts.
func (p Paths) HandledManifestsFile() string {
	return filepath.Join(p.XcelerateEnrichmentDir(), handledManifestsFilename)
}

// CcacheLogDir returns ~/.local/state/ccache/logs.
func (p Paths) CcacheLogDir() string {
	return filepath.Join(p.Home, ccacheLogsRelative)
}

// GradleInitScriptFile returns the absolute path of the generated gradle init script.
func (p Paths) GradleInitScriptFile() string {
	return filepath.Join(p.Home, gradleInitScriptRelative)
}

// XcodeManagedDerivedDataDir returns the wrapper-owned DerivedData dir for a given
// workspace-sha, layered under BitriseCacheDir("xcode-dd").
func (p Paths) XcodeManagedDerivedDataDir(workspaceSHA string) string {
	return filepath.Join(p.XcodeManagedDerivedDataRoot(), workspaceSHA)
}

// XcodeManagedDerivedDataRoot returns the parent of every per-workspace DerivedData dir.
func (p Paths) XcodeManagedDerivedDataRoot() string {
	return p.BitriseCacheDir(xcodeManagedDerivedDataTool)
}

// XcodeManagedCASDir returns the shared compilation cache root for cached Xcode builds.
func (p Paths) XcodeManagedCASDir() string {
	return p.BitriseCacheDir(xcodeManagedCASTool)
}

// XcodeManagedProjectTempDir returns the wrapper-owned PROJECT_TEMP_DIR dir for a given
// workspace-sha, layered under BitriseCacheDir("xcode-ptd").
func (p Paths) XcodeManagedProjectTempDir(workspaceSHA string) string {
	return filepath.Join(p.BitriseCacheDir(xcodeManagedProjectTempDirTool), workspaceSHA)
}

// RepoLocalConfigPath returns <repoRoot>/.bitrise-build-cache/<filename>. Repo-rooted, not $HOME-rooted.
func RepoLocalConfigPath(repoRoot, filename string) string {
	return filepath.Join(repoRoot, BitriseBuildCacheDirRelative, filename)
}

// DerivedDataFromManifestPath climbs 3 levels from
// <DD>/Logs/<Build|Test|...>/LogStoreManifest.plist and returns the DD root.
// Returns "" when the input shape doesn't match — callers treat empty as
// "don't filter on DerivedData for this manifest".
func DerivedDataFromManifestPath(manifestPath string) string {
	if manifestPath == "" {
		return ""
	}

	logsDir := filepath.Dir(filepath.Dir(manifestPath))
	if filepath.Base(logsDir) != "Logs" {
		return ""
	}

	return filepath.Dir(logsDir)
}

// XcodeBuildLogsDir returns <derivedData>/Logs/Build.
func XcodeBuildLogsDir(derivedData string) string {
	return filepath.Join(derivedData, xcodeBuildLogsRelative)
}

// XcodeBuildDataDir returns <derivedData>/Build/Intermediates.noindex/XCBuildData.
func XcodeBuildDataDir(derivedData string) string {
	return filepath.Join(derivedData, xcodeBuildDataRelative)
}

// IsXcodeBuildDataHash reports whether s can name a build plan, the `<hash>`
// of a `<hash>.xcbuilddata` dir: 32 lowercase hex digits.
func IsXcodeBuildDataHash(s string) bool {
	const hashLen = 32

	if len(s) != hashLen {
		return false
	}

	for i := range len(s) {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}

	return true
}

// SwiftPackageResolvedFile returns the Package.resolved that pins a build request container's Swift
// packages.
func SwiftPackageResolvedFile(container string) string {
	switch filepath.Ext(container) {
	case XcodeProjectSuffix:
		return filepath.Join(container, xcodeProjectWorkspaceDirName, xcodeWorkspaceSwiftPMRelative, swiftPackageResolvedFileName)
	case XcodeWorkspaceSuffix:
		return filepath.Join(container, xcodeWorkspaceSwiftPMRelative, swiftPackageResolvedFileName)
	default:
		return filepath.Join(container, swiftPackageResolvedFileName)
	}
}

// XcodeSelectLinkCASPluginPath returns the CAS plugin dylib rooted at the
// xcode-select active-Xcode anchor. Independent of $HOME, so it is package-level
// rather than a Paths method.
func XcodeSelectLinkCASPluginPath() string {
	return filepath.Join(XcodeSelectLinkPath, AppleCASPluginRelative)
}

// XcodeSelectLinkDefaultToolchainPath returns the default toolchain rooted at
// the xcode-select anchor so symlinks and references follow `xcode-select -s`.
func XcodeSelectLinkDefaultToolchainPath() string {
	return filepath.Join(XcodeSelectLinkPath, "Toolchains", "XcodeDefault.xctoolchain")
}

// DirMaker is the subset of utils.OsProxy that EnsureDir needs.
type DirMaker interface {
	MkdirAll(path string, perm os.FileMode) error
}

// EnsureDir creates dir if it is missing. Activation uses it for the log dirs
// the tool's first run would otherwise create lazily, so a freshly activated
// setup doesn't report them as missing before that run.
func EnsureDir(m DirMaker, dir string) error {
	if err := m.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}

	return nil
}
