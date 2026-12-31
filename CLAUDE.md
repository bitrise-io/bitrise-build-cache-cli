# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Build & Development Commands

```bash
make check              # Full check: go-generate → lint-fix → test-unit
make test-unit          # Run all unit tests: go test -tags unit -race ./...
make lint               # Run golangci-lint v2
make lint-fix           # Run golangci-lint with auto-fix
make protoc             # Regenerate protobuf code
make govulncheck        # Run vulnerability scanner
make run-xcelerate-proxy # Run xcelerate proxy locally
```

**Running a single test:**
```bash
go test -tags unit -race ./cmd/gradle -run TestFunctionName
```

The `-tags unit` flag is required for all test runs.

## Architecture

This is a Go CLI tool (Cobra-based) that configures build cache for Gradle, Bazel, and Xcode on machines where it runs. The binary name is `bitrise-build-cache`.

### Three-layer package structure

```
cmd/          → Thin cobra wrappers (flags → params, call pkg/)
pkg/          → Public API structs for external Go consumers (steps)
internal/     → Core business logic, config, protocols
```

**Dependency direction:** `cmd/` → `pkg/` → `internal/`. Never the reverse. This allows external Go packages to import `pkg/` without pulling in cobra or command-level code.

**`cmd/` layer:** Each cobra command maps flags to a params struct and calls the corresponding `pkg/` struct. No business logic — just wiring. `main.go` registers commands via blank imports (`_`) and `init()` functions. `cmd/common` holds the root command and shared globals (`IsDebugLogMode`).

**`pkg/` layer — public API for external consumers:**
- `pkg/ccache/` — `StorageHelper` (Start/Stop/HealthCheck/...), `Activator`, `InvocationRegistry`
- `pkg/reactnative/` — `Activator` (Gradle/Xcode/C++ activation), `Runner` (command execution with analytics)
- Exported structs with public methods, no Go `interface` types at the provider side — consumers define their own interfaces for mocking via Go's implicit satisfaction

**`internal/` layer:**
- `internal/config/{gradle,bazel,xcelerate,common}/` — configuration generation, activation logic, file modification
- `internal/ccache/` — IPC server/client, `Socket` struct for storage helper communication
- `internal/xcelerate/` — Xcode compilation caching (proxy server, derived data, arg parsing, analytics)
- `internal/build_cache/kv/` — key-value storage client for the build cache GRPC protocol
- `internal/hash/` — blake3 hashing utilities
- `internal/blobstats/` — per-blob cache transfer distributions (latency/size/throughput histograms + exact throughput percentiles), sent on the analytics invocation as `cacheBlobStats`. Size and throughput boundaries mirror the Gradle plugins' `io.bitrise.gradle.common.CacheBlobStats` (calibrated in gradle-plugins#100) and must move together; **latency deliberately differs** — the CLI uses `4..1024` ms because macOS overflows Gradle's `2..512` scale 1.4-1.7% against Gradle's 0.08%. Boundaries travel in the payload, so a rescale needs no `SchemaVersion` bump; bump that only when a field's meaning changes. `DirectionSnapshot.ProfileLine()` renders the operator-facing Info line (`Proxy download profile:` / `Ccache download profile:`) — latency and size read as bucket bounds via `HistogramSnapshot.PercentileBucket`, since only throughput retains samples. Written by the xcelerate proxy and the ccache IPC server, read by the xcodebuild wrapper (over `GetSessionStats`) and the ccache storage helper (over the `RequestGetBlobStats` IPC call).

  It is also the **single source of truth for the session counters**: the proxy's `hits`/`misses`/`uploads`/byte totals/`errors` and ccache's `CacheEffectiveness` are derived from a snapshot, not tracked in parallel atomics. Add a counter by recording it here, never beside it. `ProtocolCollector` records CAS and KV separately and reports the totals as their exact union (merged from retained samples, so the total percentiles stay exact); `kvHits`/`kvMisses`/`kvUploadBytes` come from its KV side. The two exceptions, both documented at their declaration: ccache's `errors`, which also counts non-transfer protocol failures, and the proxy's `firstError`, which is not a counter.

  Hit-rate precedence is unchanged and deliberate — Xcode's own log-parsed number, then KV, then blobs. A KV lookup is one compilation-cache-key decision while a CAS get fetches a blob that decision already pointed at, so blob-level hit rate overstates. The wrapper-less slim-emit path has no Xcode number, so KV is the only sound signal there.
- `internal/redaction/` — the only seam onto `github.com/bitrise-io/redactor`. Both invocation constructors (`multiplatform.NewInvocation`, xcelerate `analytics.NewInvocation`) open one session per call, keyed by `Credential.WorkspaceID` like the backends, so placeholders match theirs (an empty workspace ID gets a random per-process key). The backends seed declared secrets from the payload envs, which now arrive redacted, so **any payload field a backend masks with declared secrets must go through the invocation's session**. The session-routed fields are `envs`, `command`, `fullCommand`, `repositoryUrl` (backend-masked) and `error` (CLI-only). Session-routed fields stay out of log lines, debug payload lines included: their placeholders are workspace-keyed. Command lines get `Values` (declared secrets only); whole-line signature redaction mangles argv and stays backend-side. Besides each raw value, a payload session registers its trailing-line-break-trimmed and LF-normalised forms (command substitution strips the break), never its single lines. Fails closed: if the redactor can't be built or panics, session-routed fields go out empty. `CacheConfigMetadata.Envs` stays raw. A file the CLI writes for upload (today the xcodebuild wrapper's deploy-dir log) goes through a `LogSession` `LineWriter` (only `NewLogSession` makes one): `RedactBySecretValues` over declared secrets and the CLI token, applied per `Write` to its chunk of complete lines (a partial line is held until its newline or `Close`). The log session uses the Redactor's random per-process key, not the workspace ID: the slug is not secret and the log is uploaded, so slug-keyed placeholders would let readers check guessed values offline. Log placeholders therefore do not match the workspace-keyed payload placeholders. Each declared value is registered with its trailing line breaks removed (whitespace-only values skipped, as bitrise CLI does). A multi-line value also registers its LF-normalised and `\n`-escaped forms, plus each line that is ≥8 chars once trimmed, or every non-blank line when none reaches 8 (registered trimmed), so interleaved, CRLF and re-indented prints are still masked. Fails closed: no redactor means no log file, stderr only; a redaction panic or a failed write drops the rest of the file with one stderr warning.
- `internal/stringmerge/` — merges content into config files using `# [start]/[end] generated-by-bitrise-build-cache` marker blocks
- `internal/paths/` — single source of truth for every on-disk location the CLI reads or writes. Filenames, dir layouts, socket/pid names live as constants in `paths.go`; per-`Paths` methods compose them against a home dir.

**On-disk path placement:**

All filenames, directory layouts, socket names, pid filenames, and env-var keys that resolve to a path go through `internal/paths` (or via a per-package `Resolve...Path` helper that itself uses `paths`). Concretely:

- New filename / dir constant → add to `internal/paths/paths.go` + expose a `Paths` method.
- New env var that overrides a path → exported constant in the consuming package (next to `ccacheconfig.EnvIPCSocketPath`, `xceleratconfig.EnvProxySocketPath`) plus a `Resolve...Path(override, envs, osProxy)` helper. The helper is the single source of resolution for both the writer (`activate`) and any inspector (`doctor`, audits) so they cannot drift.
- Doctor / status / inspector code calls the resolver — never re-implements the env → default chain.
- When you find yourself typing a path literal a second time, route it through `paths` instead.

Acceptable carve-outs: paths inside generated artifact bodies the CLI doesn't itself read/write (e.g. text rendered into a downstream config); paths entirely confined to a test temp dir.

**Protocol Buffers:** `proto/` contains definitions for Bazel remote execution API, KV storage, and LLVM CAS/session protocols. Regenerate with `make protoc`.

**Authentication:** Uses `BITRISE_BUILD_CACHE_AUTH_TOKEN` and `BITRISE_BUILD_CACHE_WORKSPACE_ID` env vars (auto-configured on Bitrise CI). Full layering, types and call chains: **[docs/auth.md](docs/auth.md)** — read it before touching anything under `internal/auth/`. Four invariants, enforced by `make lint-arch`:

- `internal/auth` (L0) imports no internal package.
- `auth.TokenSet` never appears above L4 — consumers get `auth.Credential`.
- Consumers resolve **only** through `internal/auth/live`; never `keychain`/`store`/`oauth` directly (except the login, logout and clear commands).
- No auth package imports `internal/config/common`.

### Patterns for pkg/ structs

- **Exported struct, no interface type:** Export concrete structs with public methods. Consumers define their own interfaces for mocking.
- **Lightweight constructor:** `NewXxx(params)` reads config only — heavy work (GRPC, IPC) happens in methods like `Start()`.
- **DI via exported fields:** For structs that need test injection (e.g. `Activator.Logger`, `Activator.OsProxy`), export the dependency fields. Nil means production default.
- **DI via unexported interface + moq:** For internal details (e.g. analytics hooks), define an unexported interface, implement with a real struct, and use moq to generate test mocks in the internal test package.
- **Section markers:** Use `// Private — ...` comment blocks to visually separate public API from private implementation in files.

## Testing Patterns

- Tests use `testify` (assert/require/mock)
- Each command package has a `setup_test.go` that initializes mock loggers
- Tests use dependency injection for mockable components

### Mock generation with moq

This project uses [moq](https://github.com/matryer/moq) for generating mocks. The binary is at `~/.asdf/installs/golang/1.25.4/bin/moq` (v0.6.0). Run `go generate ./...` to regenerate, or invoke moq directly.

**Important:** Generate mocks as `_test.go` files in the same package to avoid import cycles:
```
//go:generate moq -stub -out client_mock_test.go . Client
```
This keeps the mock test-only (not importable) while allowing internal (`package ccache`) test files to use it without a cycle. Do **not** put mocks in a `mocks/` subdirectory for interfaces that are tested from within the same package.
Omit `-pkg` for same-package mocks (moq mis-resolves it and self-imports same-package types); pass `-pkg` only when the mock goes into a different package (`mocks/` subdir or `<pkg>_test`).

The `-stub` flag makes uncalled methods return zero values instead of panicking.

### cmd/reactnative builder pattern

`cmd/reactnative/activate_react_native.go` uses exported builder functions for testability:
- `BuildGradleActivationFn(activateFn)` — wraps gradle activation, expands `~/.gradle`, sets cache enabled/push enabled
- `BuildXcodeActivationFn(activateFn)` — wraps Xcode activation, sets `DebugLogging`
- `BuildCppActivationFn(activateFn)` — wraps ccache activation with `ccacheconfig.DefaultParams()`
- `BuildStartStorageHelperFn(executableFn, startProcessFn)` — starts the storage helper as a detached process (survives activation)

Production `var defaultXxxFn` wires each builder to the real implementation. Tests pass fakes to the builders.

### internal/ccache package

The ccache IPC proxy (`internal/ccache/`) implements a binary protocol between ccache and the Bitrise build cache:
- `requestProcessor` handles one request per connection: GET (0x00), PUT (0x01), REMOVE (0x02), STOP (0x03), SetInvocationID (0xB1)
- `IpcServer` uses `sync.Once` for lazy `getCapabilities` and a semaphore for concurrency control
- `LoggerFactory func(invocationID string) (log.Logger, error)` creates per-invocation loggers
- `processResultOutcome` constants: `PROCESS_REQUEST_OK`, `PROCESS_REQUEST_MISS`, `PROCESS_REQUEST_SHOULD_STOP`, `PROCESS_REQUEST_ERROR`, `PROCESS_REQUEST_PUSH_DISABLED`
- `sessionState` uses `atomic.Int64` for hit/miss/byte counters
- `keyToPath` supports layouts: `""` or `"flat"` (hex), `"subdirs"` (`ccache/1-xx/rest`), `"bazel"` (`ac/<64hex>`)

#### Important log lines asserted by CI

The `cache-ccache-test` workflow in `gradle-plugins/bitrise.yml` asserts on the following log lines written to `~/.local/state/ccache/logs/ccache-<id>.log`. **Do not change their text without updating the assertions.**

| Log line (exact pattern) | Level | File | What it means |
|---|---|---|---|
| `Server listening on` | Info | `ipc_server.go:Run` | Storage helper started and is accepting connections |
| `[SetInvocationID] parent=` | Debug | `request_processor.go:handleSetInvocationID` | Invocation ID handshake succeeded (requires `--debug` flag) |
| `Server shutting down` | Info | `ipc_server.go:Run` | Storage helper stopped cleanly |
| `[Get - <hex>] OK took` | Debug | `request_processor.go:logCallStats` | A ccache GET hit (remote cache hit) |

These are annotated with `// CI: asserted by cache-ccache-test workflow` in the source.

## Benchmark Phasing

Benchmark phasing allows measuring build performance with and without cache. The phase is queried from the Bitrise API during activation and affects both Gradle and Xcode builds.

**API:** `GET /build-cache/{workspaceID}/invocations/{buildTool}/command_benchmark_status` (in `internal/config/common/benchmark.go`). The `buildTool` is `gradle` or `xcode`. Query params identify the build: `app_slug` + `workflow_name` (Bitrise CI) or `external_app_id` + `external_workflow_name` (external CI).

**Phases:**
- **baseline** — cache is disabled, analytics-only mode. Measures build time without cache.
- **warmup** — cache is enabled but may not be fully populated yet. Logs a warning about potentially suboptimal performance.

**Storage:** The phase is persisted in two ways during activation:
1. `BITRISE_BUILD_CACHE_BENCHMARK_PHASE` env var (exported via envman / GITHUB_ENV / shell RC files)
2. `~/.local/state/xcelerate/benchmark/benchmark-phase.json` (file fallback)

The file I/O is in `internal/config/common/benchmark.go` (`WriteBenchmarkPhaseFile` / `ReadBenchmarkPhaseFile`), shared by both Gradle and Xcode.

**Architecture:** `BenchmarkPhaseProvider` (interface in `internal/config/common/benchmark.go`) is injected into both `TemplateInventory()` (gradle) and `NewConfig()` (xcode). The client is created at the command layer and passed in. The provider is only called when `metadata.CIProvider != ""` (i.e., on CI). Passing `nil` skips the check entirely.

**Gradle flow:** `ApplyBenchmarkPhase()` in `internal/config/gradle/benchmark.go` processes the phase result, exports the env var, writes the file, and overrides `ActivateGradleParams` (disables cache on baseline). Called from `TemplateInventory()` in `activate_for_gradle_params.go`.

**Xcode flow:** `ApplyBenchmarkPhase()` in `internal/config/xcelerate/benchmark.go` processes the phase result, exports the env var, writes the file, and disables `BuildCacheEnabled` on baseline. Called from `NewConfig()` in `config.go`. The xcodebuild wrapper (`cmd/xcode/xcodebuild.go`) reads the phase from the env var (with file fallback) and includes it in the analytics invocation via `CacheConfigMetadata.BenchmarkPhase`.

**Note:** The benchmark phase is intentionally NOT stored in the xcelerate config file (`~/.bitrise-xcelerate/config.json`) — only in the env var and the benchmark phase file, matching the Gradle approach.

## Go Version

The `go` directive in `go.mod` follows the Renovate bumps — currently **1.26.0**.

The former "pin at 1.24" rule is gone: #403 took it to 1.25.0, #408 to 1.25.8 and #447 to 1.26.0, and CI installs a matching toolchain. It was documented as a hard requirement from the step libraries that depend on this CLI, but that constraint was never re-verified as the pin drifted. Before assuming a Go version is safe for those consumers, check them rather than this file.

## Bitrise Workflow Scripts

Inline script steps directly in the `bitrise.yml` / `bitrise_rn_config/bitrise.yml` files when the content is short. Extract to a file under `scripts/` only when the script body exceeds ~10 lines.

## Linting

This project uses golangci-lint v2. Notable rules to follow when generating code:

- **nlreturn**: blank line required before `return` statements (and other block-terminating statements) when preceded by other code. Always add an empty line before `return`, `continue`, `break` in non-trivial blocks.
- **noctx**: use `DialContext` / `CommandContext` / etc. instead of context-free variants (`net.DialTimeout`, `exec.Command`). For intentionally detached processes (e.g. background helpers that must outlive the parent), suppress with `//nolint:noctx // intentionally detached: <reason>`.
- **lostcancel**: always `defer cancel()` immediately after `context.WithCancel` / `WithTimeout` / `WithDeadline`.

## Release Process

See the `/release` skill (`.claude/skills/release/SKILL.md`) for the full end-to-end release process. It covers both gradle-plugin-triggered releases and CLI-only releases.

### GAR mirror of release artifacts (including installer.sh)

The `release` workflow in `bitrise.yml` mirrors three things to a public GAR generic repo (`build-cache-cli-releases` in project `ip-build-cache-prod`, region `us-central1`):

1. The four platform tarballs + the checksums file (consumed by `install/installer.sh`'s `*_URL_GAR` fallback).
2. The pinned `ccache` binaries (consumed by the ccache install flow).
3. **`install/installer.sh` itself**, in two views:
   - `installer.sh:<tag>:installer.sh` — **immutable** pinned copy per release (audit trail; describe-or-upload).
   - `installer.sh:latest-pointer:installer.sh` + `installer.sh:latest-pointer:VERSION` — **mutable** pointers refreshed on every release. The `VERSION` file holds the bare semver and is read by `installer.sh`'s `gar_latest_version()` helper as a tag-resolution fallback when github.com is unreachable. (GAR rejects the literal version_id `latest` as reserved — that's why this view uses `latest-pointer`.)

#### Immutability rule and the documented carve-out

The default rule for this GAR repo is **describe-or-upload, never delete-then-upload** (see `#327` postmortem — race window between delete and upload returns 404 to any consumer hitting the fallback in that window). All binary mirrors and the immutable `installer.sh:<tag>:*` follow this rule.

The **only documented carve-out** is `installer.sh:latest-pointer:*` (installer.sh and VERSION). These are intentionally mutable, refreshed via delete-then-upload on every release. The carve-out is safe here because GAR `latest-pointer` is **only consulted when the primary path (github.com / raw.githubusercontent.com) has already failed** — an already-degraded path, not a hot path that catches the race window during normal operation.

If you add a new artifact, default to the describe-or-upload immutable pattern. Only adopt a mutable `latest-pointer` view if (a) consumers genuinely need "always the newest" without a pin AND (b) the consumer's access pattern is fallback-only, not hot-path.

### R2 mirror of release artifacts (preboot host-VM cache origin)

The `release` workflow also mirrors the four platform tarballs + checksums file to a Cloudflare R2 bucket (`build-cache-cli-releases` in Cloudflare account `a484c7653eeba8c8c00a4bf3967860a3`). Script: `scripts/r2_upload_release_artifacts.sh`. Required Bitrise secrets: `R2_ACCOUNT_ID`, `R2_ACCESS_KEY_ID`, `R2_SECRET_ACCESS_KEY`.

The R2 bucket is the **origin** for the preboot host-VM cache proxy, served on each build VM at `http://${SUBNET_IP}1:59020/build-cache-cli-releases/<tarball>`. That proxy expects a **flat** layout (object key == filename, no `/<tag>/` prefix), so the R2 script uploads under the bare filename. GAR remains as a versioned public fallback for both `installer.sh` consumers and the startup-script's secondary download path; the two mirrors run in parallel and serve different fallback roles.

Idempotency follows the same describe-or-upload rule (`aws s3api head-object` skip-if-present). R2's S3 API rejects AWS CLI v2's default flexible checksums, so the upload script forces `AWS_REQUEST_CHECKSUM_CALCULATION=when_required` / `AWS_RESPONSE_CHECKSUM_VALIDATION=when_required`.

### Automated VM startup-prefix bump

The `bump-prefix` workflow (chained after `verify-release` in the `release-and-verify` pipeline) opens PRs against `bitrise-io/internal-platform-services` bumping the pinned `BITRISE_BUILD_CACHE_CLI_VERSION` and the linux_amd64 / darwin_arm64 sha256 in `systems/instance-management/nomad_startup_script_prefix_build_cache.sh`. That file is the CLI section of the instance-manager startup prefix (ConfigMap key `prefix-build-cache.sh`, mounted by the pool-controller, internal-api and api).

Script: `scripts/prefix_pr_bump.sh`. It bumps `staging` first, then `production`: one PR per branch, merged as `bitrise-ip-bot` once the PR's checks pass (unlike the deployments repo, internal-platform-services has CI on PRs, so the script waits for it). It asserts the diff is exactly `+3/-3` on the pin file, skips a branch where the file does not exist yet or is already at the tag, and leaves the PR open if checks fail. Terraform applies the ConfigMap on merge and Reloader rolls the instance-manager pods; VMs already booted keep their version.

Required Bitrise secret: `IPS_BOT_TOKEN` (GH PAT for the `bitrise-ip-bot` user on `bitrise-io/internal-platform-services`: `contents:write` + `pull_requests:write`, and admin on the repo: `production` requires 1 review that admins may bypass, so the script merges with `gh pr merge --admin`). Slack-alerts on failure; safe to retry without re-cutting the tag.

## Comments in code

Avoid commenting obvious code flows. Avoid adding long comments, be precise and include only what's not obvious from the surrounding context. Avoid bloating existing code with new comments.
Do not describe code flows that can be read from the code itself. Do not document messages (or error strings), they would be duplications. Do not include ticket numbers unless it was a non-trivial production bug. Do not include caller sources, those are discoverable.
