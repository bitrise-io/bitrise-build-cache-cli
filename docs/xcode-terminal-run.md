# Run xcodebuild from the terminal

The `bitrise-build-cache xcode build` and `bitrise-build-cache xcode test` subcommands
run xcodebuild through the Bitrise Build Cache wrapper without you having to remember
the argv shape (workspace / scheme / destination / configuration). They are for local
development on macOS — CI keeps calling the wrapper directly with the full argv.

## Discovery

Each run resolves an invocation spec in three steps, in order:

1. **Repo-local config file.** `<repoRoot>/.bitrise-build-cache/xcode-build.json` for
   `xcode build`, or `xcode-test.json` for `xcode test`. If the file has a complete
   spec, it wins.
2. **DerivedData scan.** The wrapper looks at the most recent Xcode build in the
   local DerivedData tree and fills in workspace / project / scheme / configuration
   from what it finds.
3. **Interactive prompt.** Anything still missing is asked on the terminal.

A successful resolution rewrites the config file so subsequent runs skip discovery
and prompt entirely.

## Committed config schema

```json
{
  "workspace": "MyApp.xcworkspace",
  "project": "MyApp.xcodeproj",
  "scheme": "MyApp",
  "configuration": "Debug",
  "destination": "generic/platform=iOS Simulator",
  "extraArgs": ["-quiet"]
}
```

Set exactly one of `workspace` / `project`. If both are set, `workspace` wins on save.
`configuration` is optional. `extraArgs` is appended to the xcodebuild argv verbatim.

## Flags

- `--reconfigure` — delete any cached config file, re-run discovery, and prompt for
  anything still missing.
- `--codesign` — enable codesigning. Off by default. When off, the wrapper appends
  `CODE_SIGNING_ALLOWED=NO CODE_SIGN_IDENTITY= CODE_SIGNING_REQUIRED=NO` so local
  builds don't need signing credentials.

Anything after `--` is passed straight through to `xcodebuild`.

## Compilation cache path

All cached builds use the shared `~/.bitrise/cache/xcode-cas` directory as
`COMPILATION_CACHE_CAS_PATH`, including builds with prefix mapping disabled.
Xcode appends the selected store name, such as `plugin`, to this root. The wrapper
overrides project and xcconfig CAS paths, whether empty or nonempty. An explicit
`COMPILATION_CACHE_CAS_PATH=/path/to/cache` command-line argument takes precedence.
Query actions, disabled caching, and `--cache-skip-flags` do not set this path.

The CAS directory is separate from DerivedData and remains after deactivation.
To test remote-cache replay without local reuse, remove this directory as well
as the build outputs and managed DerivedData before the replay build.

After activating Xcode caching, run `bash scripts/xcode_cmake_smoke_test.sh` on
macOS with Xcode and CMake installed to check CMake compiler detection and C/Swift
target builds with an empty project-level CAS path. The test uses the activated
wrapper and its cache configuration; it does not change activation settings.

## dSYM generation

Compile-cached objects reference module debug info by CAS ID. Xcode runs `dsymutil`
without CAS flags, so it cannot resolve those IDs: a cached archive logs
`warning: 0~<id>: No such file or directory` and produces a smaller dSYM.

`activate xcode` therefore installs `io.bitrise.dsymutil.xctoolchain`, a toolchain
whose only `usr/bin` entry is a `dsymutil` shim; its `usr/lib`, `usr/libexec`,
`usr/include`, `usr/share` and `Developer` link to the `xcode-select` Xcode. For
`archive` and `install` invocations the wrapper puts it first with
`TOOLCHAINS=io.bitrise.dsymutil.xctoolchain $(inherited)` and passes the command-line
CAS store and the command-line (or `xcode-select`) CAS plugin to the shim, which adds
`-cas-plugin-path` and `-cas` to the real `dsymutil` call and logs
`note: Bitrise Build Cache: dsymutil reads compile-cached debug info from <path>`.
If `dsymutil` fails with those flags, the shim logs a note with its first error and
reruns it without them; if the store or plugin is unusable or this `dsymutil` has no
CAS support, it logs why and runs `dsymutil` unchanged.
Compilers still come from the default toolchain; in testing, compile-cache hits
against a cache seeded without the toolchain stayed at the same rate. `TOOLCHAIN_DIR`
does point at the shim toolchain, which an App Intents archive was verified to tolerate.
In those invocations `$(TOOLCHAIN_DIR)/usr/bin/<tool>` references (in a Run Script
phase or an xcconfig) resolve into the shim toolchain and fail; use `xcrun <tool>` or `$(DT_TOOLCHAIN_DIR)`,
or set `BITRISE_BUILD_CACHE_SKIP_DSYMUTIL_SHIM`.

Other actions (`build`, `test`, ...) keep the default toolchain, so a Release `build`
still produces the smaller dSYM. The wrapper also leaves `TOOLCHAINS` alone when the
invocation passes its own toolchain
(`TOOLCHAINS=` or `-toolchain` argument, or `TOOLCHAINS` environment variable), or when
`DEVELOPER_DIR` or the configured `xcodebuild` points at an Xcode other than the
`xcode-select` one. A `TOOLCHAINS` set in the project or an xcconfig still applies
behind the shim, but `dsymutil` then comes from Xcode, not from that toolchain. Set
`BITRISE_BUILD_CACHE_SKIP_DSYMUTIL_SHIM` to any non-empty value when running
`activate xcode` to remove and skip the toolchain; the next activation without it
installs the toolchain again. Activation also skips it when the activated Xcode's
`dsymutil` has no `-cas-plugin-path` option (Xcode 26.6, 27.0 and 27.2 have it).
`--debug` logs why the wrapper did not select it. Re-running `activate xcode` while an
archive runs can fail that build's dSYM step; re-run the build.

## Examples

```bash
# Guided first-run: resolves workspace/scheme/destination, persists to
# .bitrise-build-cache/xcode-build.json, runs `xcodebuild build`.
bitrise-build-cache xcode build

# Reuses the persisted spec.
bitrise-build-cache xcode test

# Forget the persisted spec and reconfigure interactively.
bitrise-build-cache xcode build --reconfigure

# Pass extra xcodebuild flags for this run only (not persisted).
bitrise-build-cache xcode build -- -quiet -showBuildTimingSummary
```

If the config is incomplete and the terminal is non-interactive (no TTY, e.g. piped
output), the command exits with an error naming the config path so you can hand-edit
the missing fields.

## Routing Xcode.app IDE builds (⌘B / ▶) through the proxy

`xcode build` / `xcode test` run xcodebuild via the wrapper, which sets the right
build settings on every invocation. **Xcode.app IDE builds bypass the wrapper** — ⌘B
calls `swiftc` directly via the `SwiftBuild` service.

`activate xcode` writes an override xcconfig at `~/.bitrise-xcelerate/xcode-app.xcconfig`
and installs the Bitrise toolchain as a side effect. `xcode link <project>` wires the
xcconfig into every build configuration of the project (`baseConfigurationReference` in
`project.pbxproj`, the configuration's `file` in `project.xcproj`). Once the toolchain is also
selected in Xcode.app, ⌘B / ▶ routes through the xcelerate-proxy for remote CAS the
same way the CLI wrapper does. macOS only.

```bash
bitrise-build-cache activate xcode                  # writes override xcconfig, installs toolchain
bitrise-build-cache xcode link <path-to-project>    # wires it into the project file
```

Then pick **Xcode → Toolchains → Bitrise Build Cache** in Xcode.app (one-time). The
`TOOLCHAINS` line in the override xcconfig is not enough for IDE builds; see
"SPM targets". Do not pick **Bitrise Build Cache dSYM helper**: it only serves the
CLI wrapper (see "dSYM generation") and carries no CAS settings.

Accepts a `.xcodeproj` or `.xcworkspace`. For a workspace, every referenced
`.xcodeproj` is processed; `Package.swift` references and nested project-of-project
references are skipped. Idempotent — re-run after a path change picks up cleanly.

Both project file formats are handled: `project.pbxproj`, and the JSON `project.xcproj`
Xcode 27.2 writes in its place. A bundle holding both is rejected before anything is
written. In `project.xcproj`, `link` also adds a top-level `files` entry for the sibling,
and fails if a referenced xcconfig sits under `<PRODUCTS>/`, `<SDK>/`, `<DEVELOPER>/` or a
build-setting base, or if an unrelated top-level entry already uses the sibling's name.

If Xcode.app has the project loaded already, quit and relaunch — the include is
not re-read for an already-loaded project.

### Multi-Xcode support

`activate xcode` installs a thin toolchain bundle whose entries symlink into
the active Xcode toolchain through the `xcode-select` anchor
(`/var/db/xcode_select_link/Toolchains/XcodeDefault.xctoolchain`), so
`xcode-select -s` to a different Xcode version keeps working without a
re-activate — the symlinks follow whichever Xcode is active.

Entries are enumerated at install time from the resolved default toolchain,
which is derived as follows:

1. If `xcodebuild` is already discovered as `<DeveloperDir>/usr/bin/xcodebuild`,
   `<DeveloperDir>` is taken from that path.
2. Otherwise fall back to `xcode-select -p`.
3. The default toolchain is `<DeveloperDir>/Toolchains/XcodeDefault.xctoolchain`.

Binary names inside the toolchain's `usr/bin/` are not hardcoded — we enumerate
and symlink whatever's there, so Apple adding or renaming tools inside the bundle
is transparent.

Breaks only if Apple renames `XcodeDefault.xctoolchain`, drops the
`Toolchains/` convention, or `xcode-select` itself breaks. All three are unlikely
over the lifetime of this feature; adjust in `internal/config/xcelerate/toolchain.go`
and `internal/xcode_app/toolchain.go` if they ever change.

### SPM targets

The sibling xcconfig wiring alone does not reach Swift
Package Manager package targets — those build settings resolve in a scope that
does not pick up a project-level xcconfig include. The toolchain bundle's
`OverrideBuildSettings` carries the CAS keys instead.

Xcode applies a toolchain's `OverrideBuildSettings` only when that toolchain is
selected globally: **Xcode → Toolchains** in Xcode.app, or
`TOOLCHAINS=io.bitrise.cas.xctoolchain` in the environment /
`-toolchain io.bitrise.cas.xctoolchain` for `xcodebuild`. The
`TOOLCHAINS = io.bitrise.cas.xctoolchain` line that `activate xcode` writes into the
override xcconfig at most switches the compiler binaries for the project's own
targets; it never applies `OverrideBuildSettings`, so on its own it does not reach
SPM targets.

If the toolchain is not selected, or its install failed or was skipped (non-darwin),
SPM targets in an IDE build fall back to the local compilation cache.

### Verifying

After `activate xcode` + `xcode link` + relaunching Xcode + selecting the toolchain:

```bash
cat ~/.bitrise-xcelerate/xcode-app.xcconfig
# → the settings block (COMPILATION_CACHE_* + TOOLCHAINS)

bitrise-build-cache doctor
# → xcode-app-override: ok (…/xcode-app.xcconfig, proxy socket …)
```

Then Product → Clean Build Folder → ⌘B. Xcode logs a metrics line at the end:

```
CompilationCacheMetrics
note: 130 hits / 130 cacheable tasks (100%)
```

Tail the proxy log to see remote loads live:

```bash
tail -f ~/.local/state/xcelerate/logs/proxy-*.log | grep xcelerate-cas
```

### Reverting

```bash
bitrise-build-cache xcode unlink <path-to-project>   # per project
bitrise-build-cache deactivate xcode                 # removes override xcconfig + toolchain
```

Switch **Xcode → Toolchains** back to the default Xcode toolchain as well.

`unlink` strips the marker block from every xcconfig `link` touched and removes a
sibling file whose only remaining content was the marker. Project references to the
sibling xcconfig are removed — in `project.xcproj` also its `files` entries, nested ones
included, even one that predates `link`. References to the project's own xcconfigs are
left in place and listed in a warning. In `project.xcproj`, a build configuration's reference
that `unlink` cannot resolve is left in place with a warning of its own; if `link` wired it,
remove the include block from that xcconfig by hand.
A `project.xcproj` that Xcode wrote comes back byte for byte, as long as Xcode did not
re-save it between `link` and `unlink`; hand-written shapes (for example a bare
configuration name in a target's list) are restored by meaning, not byte for byte.

### Troubleshooting

- **`xcode-app-override` doctor check warns "override xcconfig missing"** — re-run
  `bitrise-build-cache activate xcode`.
- **Proxy not running** — `activate xcode` does not start it. Run
  `bitrise-build-cache xcelerate start-proxy`.
- **Metrics report 0 hits / 0 cacheable tasks** — settings didn't reach the target
  scope. For Xcode-native targets, re-run `xcode link <path>` and confirm the
  sibling or base xcconfig contains the marker-fenced `#include?` line. For SPM
  package targets, confirm **Xcode → Toolchains** has Bitrise Build Cache selected
  (see "SPM targets").
- **Bitrise Build Cache missing from Xcode → Toolchains** — re-run `activate xcode`,
  check that `TOOLCHAINS = io.bitrise.cas.xctoolchain` appears in
  `~/.bitrise-xcelerate/xcode-app.xcconfig` (it is omitted when the install failed),
  then relaunch Xcode.
