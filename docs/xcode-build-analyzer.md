# Xcode build-data analyzer

Design sketch for a Go-based post-mortem analyzer that fuses the three
on-disk artifacts Xcode drops by default — build.db, llbuild manifest,
and xcactivitylog — into a single structured report covering: the
planned task graph, the executed tasks with their durations, and why
each task ran (cache invalidation reason).

The goal is a Bitrise-side answer to "what actually happened in this
Xcode build and why" without needing XCMetrics, xcpretty, or any Swift
toolchain dependency on the caller side.

The analyzer lands as a stack of slices (ACI-5685): S2 the xcactivitylog
parser, S3 the manifest join, S4–S5 build.db classification and attribution,
S6–S7 snapshots and the historical diff, S8 `xcode analyze`, S9 the
per-invocation sidecar, S10–S12 its hooks in the wrapper, the wrapperless
pipeline and the enricher. This doc describes the whole design; a feature is
available once its slice has merged.

## Goals

- **Planned tasks**: enumerate every task Xcode scheduled for this
  build + its tool (swiftc / clang / ld / …), its full argv, its
  declared inputs and outputs, and the target it belongs to.
- **Executed tasks + time**: for each planned task, did it run this
  build and if so, how long did it take.
- **Dependencies**: full input/output graph joining tasks into a DAG.
- **Execution reason**: when a task re-ran, which dependency key's
  signature changed vs the prior successful build.
- **Failure reason**: the `error:` lines each task emitted, which need the
  nesting-aware walk (ACI-5725) to land on the right task.

Non-goals (v1): semantic diff of signatures ("this .swift file's
interface changed"), real-time streaming, anything that requires
patching the Xcode build system.

The single-snapshot limitation is lifted by Phase B (S6–S7). B.1 ships a
pure-Go `VACUUM INTO` snapshot store under
`~/.local/state/xcelerate/build-analyzer/snapshots/<build-hex>/<iter>-<ts>.db`
with a 10-snapshot retention cap per build-hex. B.2 teaches the analyzer to
auto-pick the earliest snapshot taken in or after the log's finish second
(the post-build capture) and diff signatures against the newest one taken
before it — so the "whose signature changed first since the prior build"
question has a first-class answer. B.3
(orchestration — auto-trigger snapshot on build completion via fsnotify or
EndWatcher) is deferred to the wrapperless-flow integration where the
proxy already watches DerivedData for other reasons.

A Report carries `"partial": "<reason>"` (absent on a full Report) when the
DerivedData may hold another build's data. The manifest is the plan the log's
longest build section names (`buildDescriptionHash`), or the newest plan when it
names none; build.db is shared by every plan.

| Plan | Later build in the DerivedData | `partial` | Manifest joined | build.db joined |
|---|---|---|---|---|
| the log's own, or `--manifest` | no | — | yes | yes |
| the log's own | yes | `newer-build-data` | yes | no |
| named, not in the DerivedData's XCBuildData | either | `build-plan-missing` | no | only `--build-db` |
| none named (newest stands in) | no | — | yes | yes |
| none named (newest stands in) | yes, or the newest plan is newer than the log | `newer-build-data` | no | no |

"Later build" is the build hooks' check: a newer activity log, or a build.db
more than 1 s newer than the log. `xcode analyze` never makes it, so from the
CLI only `build-plan-missing` occurs. The hooks never set an explicit build.db
(`RunOptions.ExplicitBuildDB`), so their `build-plan-missing` reports join no
build.db. The CLI reports `build-plan-missing` on stderr as
`analyze: partial report (build-plan-missing): manifest and build.db not joined`
(`manifest not joined` once a `--build-db` is read), since `pretty` and `dot`
output carry no `partial`. A named plan counts as missing only when the
DerivedData has an XCBuildData directory; a log with no DerivedData, or one
whose DerivedData has no XCBuildData (e.g. a log copied out of DerivedData),
reads as none named.

## Inputs — what Xcode drops on disk for every build

No flags required. Every Xcode build writes these as a side-effect.

### 1. `build.db` — llbuild incremental state

Path on Xcode 26: `~/Library/Developer/Xcode/DerivedData/<Proj>-<hash>/Build/Intermediates.noindex/XCBuildData/build.db`

**Deviation from the original sketch (v2 implementation):** the DB does NOT
live inside the `<build-hex>.xcbuilddata/` directory next to `manifest.json`
— it sits one level up in `XCBuildData/` and the same DB covers every
`.xcbuilddata` sibling (one row per rule-key, with multiple manifests
sharing the row space). `LocateBuildDB` resolves the parent-level path
directly. If a future Xcode moves it back inside the hex directory, update
that locator.

SQLite database. Source of "did this task's signature change since the
last build". Key tables as observed on Xcode 26.x:

- `key_names (id INTEGER PRIMARY KEY, key STRING UNIQUE)` — interned string
  pool for rule keys. The reader joins against this. Keys carry a one-byte
  rule-kind prefix: `C` for a Command rule (manifest-command-keyed), `N`
  for a Node rule (file / virtual node). The classifier looks up Task
  rules as `"C" + Task.ManifestKey` with raw-key fallbacks.
- `rule_results (key_id, value BLOB, signature INTEGER, built_at INTEGER,
  computed_at INTEGER, start REAL, end REAL, dependencies BLOB)`.
  - `built_at` turned out to be **an iteration counter, NOT a timestamp**
    — a small integer that equals `info.iteration` on the build that
    computed the row and stays stuck at an older value for rules carried
    over unchanged. v2 uses this for the ReasonRanThisBuild /
    ReasonSkippedUpToDate split via iteration equality.
  - `start` / `end` are REAL seconds on a clock that is NOT CoreFoundation
    absolute time (observed range ≈ 7.3 million on an Xcode build whose
    activity-log timestamps decoded to a 2026 wall-clock). The reader
    surfaces `start` as `RuleResult.BuiltAtStart` for callers that want
    per-rule ordering within one build, but classification does not depend
    on it — comparing it to the xcactivitylog wall-clock is incorrect.
  - `signature` is an 8-byte INTEGER (int64 / uint64 bit pattern).
- `info (id, version, client_version, iteration)` — one row carrying the
  current build's iteration counter. `info.iteration` drives the
  classifier.
- `rule_dependencies` — **does not exist as a separate table on Xcode 26**.
  The original design sketch (and the public llbuild docs) suggest an
  `(rule_id, dependency_rule_id)` table, but the actual on-disk encoding
  packs the adjacency into the `rule_results.dependencies` BLOB column: a
  concatenated array of little-endian int64 `key_id` values. Length of the
  BLOB divided by 8 gives the dep count; each int64 is a foreign key into
  `key_names`. The post-v3 attribution reader decodes that blob — see the
  v4 notes below.

v2 explicitly does NOT attempt to distinguish
`signature-mismatch-with-prior` from `new-task` — that needs the prior
build's `build.db` snapshot and we only have the current one. The four
buckets v2 ships are the ones that fall out cleanly from a single-snapshot
read.

### 2. `manifest.json` — static planned task graph

Path: `<build-hex>.xcbuilddata/manifest.json`

**Deviation from the original sketch (v1 implementation):** the file is
**JSON**, not YAML, and the filename is `manifest.json`, not
`manifest-*.xcbuild`. Pre-v1 the design doc trusted XCLogParser prose that
hasn't been updated for current Xcode versions. The structural shape
under `commands` still matches llbuild's model.

Top-level shape:

```jsonc
{
  "client": { … },
  "targets": { … },
  "nodes": { … },
  "commands": {
    "<command-key>": { "tool": …, "description": …, "inputs": […], "outputs": […], "args": […], "signature": … }
  }
}
```

- `commands` is a map keyed by llbuild's internal command name (usually a
  priority prefix `P0:::` / `P2:target-<guid>:Debug:` followed by the same
  text that lives in `description`).
- `tool` is llbuild's internal label: `swift-driver-compilation`, `linker`,
  `shell`, `file-copy`, `phony`, `auxiliary-file`, `create-build-directory`,
  `stale-file-removal`, `embed-swift-stdlib`, etc. v1's JoinManifest uses
  this to **override v0's first-word tool heuristic**.
- `description` is the human-readable label that also surfaces as the
  activity-log section signature (modulo the `(in target 'X' from project
  'Y')` suffix that the activity log appends). This is the **primary join
  key** — the design doc's "signature preferred" is backward in practice:
  only a handful of `shell` commands (ClangStatCache, …) carry a `signature`
  field; the rest rely on description matching.
- Orchestration commands (`phony`, `stale-file-removal`,
  `create-build-directory`, target-dependency aggregation nodes) carry a
  bare `{tool, inputs?, outputs?}` subset with no description. v1 skips
  them so the DAG surfaces real tasks only.

The manifest is the authoritative "what Xcode planned to do" input.

### 3. `.xcactivitylog` — executed tasks + timing

Path: `~/Library/Developer/Xcode/DerivedData/<Proj>-<hash>/Logs/Build/<UUID>.xcactivitylog`

Gzipped SLF; current logs start `SLF013#` (format version 13). Source of
"did this plan actually run, and for how long"; per-task outcomes wait on
the nesting-aware walk (see **Failure reason** under Goals). Each executed
command is an `IDEActivityLogCommandInvocationSection` carrying:

- `signature` — becomes `Task.Key`. It matches the manifest command's
  `description` modulo the `(in target 'X' from project 'Y')` suffix, so
  it is the join key.
- `commandDetailDesc` — read only to find the `CreateBuildDescription`
  section, whose `xcbuildSignature` names `BuildDescriptionHash`.
- `timeStartedRecording` / `timeStoppedRecording` — wall-clock.

`internal/xcactivitylog/reader.go` reads CompilationCacheMetrics from the
same format. The analyzer shares no code with it and walks every section
(not a line scanner — SLF payloads trip bufio.Scanner).

## Output

Primary output is a structured JSON report, one object per analyzed
build:

```jsonc
{
  "build": {
    "title": "Build Foo",
    "startedAt": "2026-11-23T10:15:04Z",
    "finishedAt": "2026-11-23T10:17:22Z",
    "duration": 138000000000,
    "buildDescriptionHash": "d3b07384d113edec49eaa6238ad5ff00"
  },
  "tasks": [
    {
      "key": "Ld /Foo.app/Foo normal (in target 'Foo' from project 'Foo')",
      "target": "Foo",
      "tool": "linker",
      "startedAt": "2026-11-23T10:17:21Z",
      "duration": 420000000,
      "ran": true,
      "inputs":  ["path/a.o", "path/b.o"],
      "outputs": ["Foo.app/Foo"],
      "executionReason": "ran-this-build"
    }
  ]
}
```

An optional Graphviz `.dot` renderer takes the same report and emits
the DAG with ran / planned-only tasks color-coded.

Both outputs come from the same internal `Report` struct — adding
another sink (NDJSON, protobuf for a BE push) is a renderer swap, not
a re-parse.

## Data model

A `Report` is one build: `build` (a `BuildMeta`) describes the log's
primary build section, and `tasks` holds one `Task` per command the log
ran, in log order. A Task's `key` is the section signature, which can
repeat within a Report: a target built for two SDKs runs some of its
signatures twice. Each stage fills its own fields; the tables say which
stage sets each.

### Report

| Field | Set by | Meaning |
|---|---|---|
| `build` | log read (S2) | The log's primary build, a `BuildMeta`. |
| `tasks` | log read (S2) | One `Task` per command section in the log, in log order; `null`, not `[]`, when the log has none. |

### BuildMeta

| Field | Set by | Meaning |
|---|---|---|
| `title` | log read (S2) | Title of the log's longest build section, e.g. `Build CasProbe`. |
| `startedAt`, `finishedAt` | log read (S2) | That section's start and stop, UTC. |
| `duration` | log read (S2) | `finishedAt` − `startedAt`, in nanoseconds. |
| `buildDescriptionHash` | log read (S2) | The last plan a `CreateBuildDescription` section names inside the build's window: `XCBuildData/<hash>.xcbuilddata`. Absent when none does. |

### Task

| Field | Set by | Meaning |
|---|---|---|
| `key` | log read (S2) | The section signature. |
| `target` | log read (S2) | The name in the signature's `in target 'X'` clause; absent when there is none. |
| `tool` | log read (S2) | The signature's first word as written (`Ld`, `SwiftCompile`, …): a prose signature gives a prose word (`Create` from `Create build request`), and an escaped space keeps its backslash (`SwiftDriver\`). |
| `startedAt` | log read (S2) | When the section started, UTC. |
| `duration` | log read (S2) | How long it ran, in nanoseconds. |
| `ran` | log read (S2) | True: the log has a section for the task. |

### Example

`ReadReport` on the CasProbe sample log
(`internal/xcactivitylog/testdata/sample.xcactivitylog`), three of its 340
tasks (home and DerivedData paths anonymised):

```jsonc
{
  "build": {
    "title": "Build CasProbe",
    "startedAt": "2026-10-01T07:52:34.738515973Z",
    "finishedAt": "2026-10-01T07:52:40.401641011Z",
    "duration": 5663125038,
    "buildDescriptionHash": "edd98fcade2eb33aa542593a7cd8b696"
  },
  "tasks": [
    {
      "key": "CreateBuildDescription",
      "tool": "CreateBuildDescription",
      "startedAt": "2026-10-01T07:52:34.920847058Z",
      "duration": 87491989,
      "ran": true
    },
    {
      "key": "SwiftCompile normal arm64 /tmp/cas-probe/Source/App.swift (in target 'CasProbe' from project 'CasProbe')",
      "target": "CasProbe",
      "tool": "SwiftCompile",
      "startedAt": "2026-10-01T07:52:40.13738501Z",
      "duration": 221967,
      "ran": true
    },
    {
      "key": "Ld /Users/<user>/Library/Developer/Xcode/DerivedData/CasProbe-<hash>/Build/Products/Debug-iphonesimulator/CasProbe.app/CasProbe normal (in target 'CasProbe' from project 'CasProbe')",
      "target": "CasProbe",
      "tool": "Ld",
      "startedAt": "2026-10-01T07:52:40.311517953Z",
      "duration": 21604061,
      "ran": true
    }
  ]
}
```

### Source records

What each reader returns, and the Report fields it feeds.

| Reader | Record | Feeds |
|---|---|---|
| `activitylog` | `Build` | `build`: `DescriptionHash` → `buildDescriptionHash`, the other fields by name. |
| `activitylog` | `Command` | One `Task`: `Signature` → `key`, with `target` and `tool` read off it; `StartedAt` → `startedAt`; `Duration` → `duration`; `ran` is true. |

The `Command` behind the `Ld` task above:

```go
activitylog.Command{
	Signature: "Ld /Users/<user>/Library/Developer/Xcode/DerivedData/CasProbe-<hash>/Build/Products/Debug-iphonesimulator/CasProbe.app/CasProbe normal (in target 'CasProbe' from project 'CasProbe')",
	StartedAt: time.Date(2026, 10, 1, 7, 52, 40, 311517953, time.UTC),
	Duration:  21604061 * time.Nanosecond,
}
```

## Execution reasons — how we classify

v2 classifies with a single snapshot — the current build's `build.db`. B.2
extends this with a prior snapshot to detect per-rule signature changes and
promote "ran but has no prior rule" into a distinct bucket. The follow-up
review pass introduced `re-evaluated-cached` to split llbuild's "I looked
at this rule" from "I invoked its command". The **six reason values** the
classifier now emits:

| Condition | Reason |
|---|---|
| No `rule_results` row for the task's `C`-prefixed manifest key | `cold` |
| Rule's `built_at` == `info.iteration` AND activity log has a section (`Ran == true`) | `ran-this-build` |
| Rule's `built_at` == `info.iteration` AND activity log has no section (`Ran == false`) | `re-evaluated-cached` |
| Rule's `built_at` == `info.iteration` AND `PriorRules != nil` AND no prior rule for this key | `new-task` |
| Rule's `built_at` < `info.iteration` | `skipped-up-to-date` |
| Rule's `built_at` > `info.iteration` (shouldn't happen, defensive) | `unclassified` |

The `re-evaluated-cached` split matters on warm builds where llbuild
re-evaluates hundreds of rules per build but only a handful actually invoke
work. Treating "rule iteration matches current" as "ran" overcounted ~4x
on IceCubes — `ran-this-build` reads 50 but only 13 commands actually
executed per the activity log.

When `info.iteration` is zero (test fixtures / older schema), v2's fallback
to the activity-log Ran flag as the tiebreaker still applies so warm-build
output stays usable.

**Signature-change detection (B.2):** orthogonal to the bucket. When
`Snapshot.PriorRules != nil` and a matched task's prior rule carries a
different serialized Value BLOB than the current, `Task.SignatureChanged =
true`, `Task.PriorValueHex` / `Task.CurrentValueHex` hold short sha256
fingerprints of the respective Value blobs, and `Task.PriorSignature`
still carries the prior key-identity hash for backwards compatibility.
Note that the raw `signature` column on `rule_results` is a stable
key-identity hash — it does NOT change when a rule's output flips, so we
diff on Value bytes. The UI should render `prior=<PriorValueHex>
now=<CurrentValueHex>`, not `prior=<PriorSignature> now=<Signature>`.

**Upstream-dependency attribution — v4, S5** (see below). The CLI
walks the current snapshot's adjacency to attribute every ran-this-build
task to its minimal upstream-ran causes and surfaces the root-cause set.
This doesn't replace Phase B — on a single snapshot it attributes "which
other re-ran task fed this one", not "whose signature changed first". That
answer still needs the prior build's `build.db`.

**File-change surface (`Report.FileChanges`)**: when a prior snapshot is
available, Classify walks each ran Command's direct Node (file) inputs and
emits `FileChange{NodeKey, DownstreamTaskKey}` entries for Nodes whose
stored Value BLOB differs from the prior snapshot. This answers "which
source file changed and what consumed it" directly; without this surface,
the Command-level sig-diff collapses every change into whatever happens to
sit atop llbuild's chain (usually `ClangStatCache`).

### Value-diff coverage — byte-level (A) and FileInfo (B)

On top of the `SignatureChanged` flag and the sha256 `PriorValueHex` /
`CurrentValueHex` fingerprints, each sig-changed Task also carries four
raw byte-level fields (`PriorValueBytesHex`, `CurrentValueBytesHex`,
`ValueDiffOffset`, `ValueDiffNote`). Byte hex is capped at the first 128
bytes with a trailing `…` sentinel when truncated. The offset / note pair
answers "where does the BLOB start to differ" without pulling the full
record:

```
byte 29: 0x6b52 → 0x8152
byte 37: 0xa892 → 0x0094 (size: 85 → 85 bytes)
sizes differ (171 → 149 bytes); common prefix matches entirely
```

The same four fields are emitted on every `FileChange` so the operator
can eyeball a Node diff too. This path works for ANY rule kind — Command
Values, phony Gate rules, file Nodes — and is cheap enough to always ship.

Beyond byte-diff, `FileChange` also decodes the Node Value BLOB into a
semantic `FileInfo` when both sides parse. The layout was
reverse-engineered from paired Nuke snapshots (+22 bytes to
`ImageTask.swift`) and cross-checked against sibling `.swift` files —
mode and size decode consistently; mtime decodes to a realistic
wall-clock timestamp matching the build run.

| Offset | Field | Confidence |
|--------|-------|------------|
| 0 | `Kind` (always 0x02 on file Nodes) | High — Command Values don't start with 0x02, used as decode gate |
| 1 | `Exists` flag | High |
| 2–20 | opaque reserved (`OpaqueHeadHex`) | Low — zero on every observed sample; shape unverified |
| 21–22 | `Mode` (little-endian uint16) | High — 0x81A4 == 0o100644, matches three sampled files |
| 23–28 | padding (zero on observed samples) | Medium |
| 29–36 | `Size` in bytes (little-endian uint64) | High — +22 matched a known file append |
| 37–44 | `ModTimeSec` (little-endian uint64 unix timestamp) | Medium-High — decoded to realistic wall-clock time for the build run |
| 45–52 | `ModTimeNsec` (little-endian uint64) | Medium — <1e9 on every sample, consistent with `tv_nsec` |
| 53–end | opaque trailer (`OpaqueTailHex`) | Low — zero on observed samples |

The opaque head and tail regions are preserved as hex strings on the
`FileInfo` struct — they're elided from JSON output when all-zero so the
common case stays compact, but a non-zero future sample surfaces to the
operator without a decoder rewrite.

CommandRule Values are only covered by byte-level diff (A). There is no
semantic decode of Command output BLOBs; they're serialized by a
different llbuild path and the byte-level offset / note / hex preview is
all the inspector gets.

## Known limitations / carve-outs

- **Head-of-chain rules excluded from `RootCauseKeys`.** `ClangStatCache`
  (header stat cache, refreshed every build), llbuild's
  `stale-file-removal` and `build-headers-stale-file-removal` fire on
  every build regardless of source edits. Treating them as root causes
  surfaces them for every single compile that consumes their output. The
  `isHeadOfChain` helper in `reason.go` filters them from the aggregate
  `RootCauseKeys` list and from `ChangeCauseKeys`. Task-level `RootCause`
  is still populated (they remain root causes from the raw dep-walk's
  perspective) — only the Report-level aggregate drops them. Extend the
  helper when a new per-build-fired rule is identified.
- **Gate rules walked through transparently.** llbuild inserts phony
  aggregation `Gate target-X:all` rules between targets. They have no
  underlying work and are a dead end for an operator. `ChangeCauseKeys`
  recurses one hop through each direct-upstream Gate (bounded at 3 hops)
  to surface its real Command upstream instead.
- **`ChangeCauseKeys` falls through to nearest ran ancestor.** When the
  direct one-hop walk yields no ran Commands but the transitive walk
  shows some exist, Classify walks further upstream and surfaces the
  frontier of ran ancestors. This keeps the field consistent with
  `UpstreamRanCount` — previously `UpstreamRanCount > 0` could coincide
  with an empty `ChangeCauseKeys`. Walked keys share the same flat list
  shape as direct keys; the field docstring notes keys may be direct OR
  the nearest transitive ran-ancestor.

## Phasing

| Phase | Scope | Slice (ACI-5685) |
|---|---|---|
| **v0** | xcactivitylog → flat list of tasks w/ duration. JSON dump. No manifest. No build.db. | **S2** |
| **v1** | + manifest parse → real planned task graph joined to executed sections. Graphviz dot renderer. | **S3** |
| **v1.1** | Join-time fixups on top of v1: Task.Args populated from the matched manifest Command; description-side normalization widened (`\ ` → ` `, whitespace-run collapse) on both sides of the join so SwiftDriver/CompileSwift rows land; SwiftCompile/SwiftEmitModule/SwiftDriverJobDiscovery activity-log sub-events attribute to the parent `SwiftDriver Compilation <target>` command by target name (its file lists go on the driver's own row, else on its first sub-event); llbuild `P<N>:<scope>:<config>:` priority prefix split off the keys and surfaced as `Task.Priority` + `Task.ManifestKey`, with Dependency edges and dot labels using the stripped form. | **S3** |
| **v2** | + build.db read (`modernc.org/sqlite`, pure Go) → execution-reason classifier populates `Task.ExecutionReason` / `Task.Iteration` / `Task.Signature`. Four buckets: `cold`, `ran-this-build`, `skipped-up-to-date`, `unclassified`. Pretty output gains a one-letter reason column (C/R/S/U); dot renderer thickens node borders for `ran-this-build`. | **S4** |
| **v2.1** | `Task.Iteration int64` replaces the earlier `Task.BuiltAt time.Time` carrier — the llbuild `built_at` column is an iteration counter, not a wall-clock timestamp, so the time.Time rendering (`1970-01-01T00:00:01Z` for iter=1) was actively misleading. `RuleResult.Iteration` now typed accordingly; classification semantics unchanged. | **S4** |
| **v3** | Per-task diagnostics (`--diagnostics` flag, `[E/W/N]` pretty column), read from a task stderr field the SLF walker never filled, so always empty; removed. | **removed** |
| **v4** | + Upstream attribution via the `rule_results.dependencies` BLOB (NOT a separate `rule_dependencies` table — see the build.db notes above). `Snapshot.Deps map[string][]string` carries the full adjacency after Decoder resolves each int64 key_id back to its `key_names` string. `attribution.go` adds `TransitiveCommandDeps` / `DirectCommandDeps` / `UpstreamRanCommands` that walk the `C -> N -> C` two-hop so Command-to-Command edges are first-class. Classify now populates `Task.UpstreamRanCount`, `Task.RootCause`, `Task.ChangeCauseKeys` (truncated at 10 entries + `…` sentinel) and the Report-level `RootCauseKeys` sorted list. Pretty output gains a `*` prefix for root causes and a `U=N` upstream-ran-count column. | **S5** |
| **B.1** | Snapshot primitive. `buildanalyzer.SnapshotBuildDB(derivedData, storeRoot)` copies the live DB via SQLite `VACUUM INTO` under `<storeRoot>/<build-hex>/<iter>-<unix>.db`, pruning to the 10 newest per build-hex. `ResolveSnapshotRoot()` resolves `~/.local/state/xcelerate/build-analyzer/snapshots` (overridable via `BITRISE_BUILD_ANALYZER_SNAPSHOT_ROOT`). New CLI: `bitrise-build-cache xcode snapshot-builddb --derived-data <path> [--snapshot-root <dir>]`. Soft-fails to stderr on missing DB. | **S6** |
| **B.2** | Historical-snapshot classification. `PickSnapshotForLog` picks the earliest snapshot in or after the log's finish second (the live build.db when none) plus the newest snapshot before that second as prior. `ReadSnapshotPair` populates `Snapshot.PriorRules`. `Classify` extends to set `Task.SignatureChanged` + `Task.PriorSignature` on diff, and promotes a ran-this-build task with no prior rule to `ReasonNewTask`. `cmd xcode analyze` auto-picks the matching snapshot when `--derived-data` is set; `--snapshot-root` overrides the store root, `--no-snapshot` forces the live DB (debug). Pretty output gains `N` in the reason column and `*` trailing marker on sig-changed tasks. | **S7** |
| **B.2.1** | Attribution + sig-diff review pass: `ReasonReEvaluatedCached` (`V` in the reason column) splits llbuild-re-checked-but-not-executed from actually-ran; `Task.PriorValueHex` / `CurrentValueHex` carry 16-hex sha256 fingerprints of the rule Value blobs so the UI can render honest diffs (the key-identity `PriorSignature` is stable per rule key and misled the previous display); `Report.FileChanges` surfaces changed input file Nodes attributed to their downstream Command; head-of-chain rules (`ClangStatCache` + stale-file-removal) are filtered from `RootCauseKeys` and gated through in `ChangeCauseKeys`; `ChangeCauseKeys` recurses through phony `Gate …` rules and falls through to the nearest-ran-ancestor frontier when the direct one-hop walk yields nothing but transitive ran ancestors exist. | **S7** |
| **B.3** | Orchestration — auto-trigger snapshot on build completion. Deferred: the wrapperless-flow proxy already watches DerivedData for other reasons and is the right place to hook this without a second fsnotify. | **deferred** |

Each phase is its own PR. v0 ships useful on day one (standalone JSON
of executed tasks, already better than `xcodebuild -verbose` greps).

## Placement in the repo

- `internal/xcelerate/buildanalyzer/` — new package. Pure data +
  readers, no network, no auth.
  - `manifest.go` — JSON decoder for `manifest.json` (**v1**).
  - `ruledb.go` — `modernc.org/sqlite` reader for `build.db` (**v2**,
    pure Go, no cgo). v4 extended this to decode the
    `rule_results.dependencies` BLOB into `Snapshot.Deps` (a
    `map[string][]string` adjacency keyed by rule key).
  - `reason.go` — v2 execution-reason classifier against the ruledb
    Snapshot. v4 extended with attribution: `Task.UpstreamRanCount`,
    `Task.RootCause`, `Task.ChangeCauseKeys`, `Report.RootCauseKeys`.
  - `attribution.go` — v4. Iterative DFS over `Snapshot.Deps` with a
    Command-level visited set; `C -> N -> C` two-hop so Node (file)
    intermediates are stepped over and callers only see Command keys.
  - `snapshotstore.go` — B.1. `VACUUM INTO`-based snapshot primitive +
    on-disk layout under `<storeRoot>/<build-hex>/<iter>-<unix>.db`,
    prune cap, `ResolveSnapshotRoot()`, `ListSnapshots()`.
  - `historical.go` — B.2. `PickSnapshotForLog(...)` picks current + prior
    from the store given the log's finish-time; `ReadSnapshotPair(...)`
    opens both and populates `Snapshot.PriorRules` so Classify runs the
    signature-diff + new-task promotion path.
  - `activitylog/` — SLF walker: `activitylog.Read` returns the log's
    primary build section and one `Command` per
    `IDEActivityLogCommandInvocationSection`; `activitylog.MostRecent`
    finds a DerivedData's newest log. The tokenizer for the SLF encoding
    is `internal/xcactivitylog/slf`.
  - `report.go` — `ReadReport` turns those Commands into Tasks, target and
    tool read off the signature.
  - `dot.go` — pure stdlib Graphviz `.dot` renderer (v1); nodes
    color-coded green/grey, with v2's `penwidth` bump for
    `ran-this-build` borders.
  - `task.go` — the joined `Report` struct + `Task` + `Dependency`.
- `cmd/xcode/analyze.go` — cobra subcommand `bitrise-build-cache
  xcode analyze <DerivedDataPath|xcresult>`. Auto-picks the matching
  snapshot under `ResolveSnapshotRoot()` when `--derived-data` is set;
  `--snapshot-root` / `--no-snapshot` override the flow (B.2).
- `cmd/xcode/snapshot_builddb.go` — B.1 snapshot subcommand.
- `docs/xcode-build-analyzer.md` — this file.

## Runtime integration

The analyzer only reads what Xcode already wrote, but it runs after every
invocation. `internal/xcelerate/analyzersidecar.Producer` runs it off the
build's path and writes the `Report` to
`<InvocationsDir>/analyzer-sidecars/<UTC day>/<InvocationID>.analyzer.json.gz`
(compact, gzipped JSON), dated when written; `invocations.Sweep` ages those
day dirs out after 48 h, independently of the 30-day ledger.
Three hosts spawn it, each after the invocation PUT:

- the xcodebuild wrapper, on the `-derivedDataPath` it gave xcodebuild
  (skipped when Xcode picked its own); exit waits up to 30 s;
- the enricher, for IDE builds, on the manifest's own log;
- the wrapperless emitter, on the End event's log.

In the proxy at most two analyses run at once, and shutdown waits up to
3 s from the signal for them. Classification reads the live `build.db`
unless a snapshot taken after the log exists; the newest earlier snapshot
is the prior only if no build ran in between. `build.db` is read without
locks, since llbuild holds an exclusive lock for a whole build; a read that
overlaps a write is dropped and the report marked `newer-build-data`.
Reading and classifying `build.db` gets two thirds of what is left of the
run's budget; past it the report is written unclassified and an Info line
says so.

## Tradeoffs considered

- **SLF parser**: hand-rolled Go (~300 LOC, spec reverse-engineered)
  vs shelling out to `xclogparser` (Swift dep). Picked pure Go for
  distribution — the CLI ships a single static binary and every added
  external dep bloats the install matrix.
- **SQLite driver**: `modernc.org/sqlite` (pure Go, no cgo) vs
  `mattn/go-sqlite3` (cgo, faster). Pure Go wins on cross-compile
  cleanliness; the DB is tiny (KB–MB) and post-mortem, speed is a
  non-issue.
- **Manifest parser**: `encoding/json` works out of the box. The design
  doc assumed YAML — current Xcode emits JSON (see the deviation note
  above). No third-party dep needed.
- **llbuild signature semantics**: v1 treats the signature as opaque
  ("mismatched" or "matched"). Reverse-engineering llbuild's signature
  composition is a project unto itself and would only improve the
  "why" message, not the "what". Deferred.

## How it compares to existing coverage

The CAS/analytics pipeline (proxy + enricher + wrapperless parity work
tracked under ACI-310) reports **aggregate per-invocation** numbers —
cache hit rate, bytes transferred, hit counts, build-op metrics,
optional xcresult summary. Those answer "did caching help on this
build, and did the build succeed".

This analyzer answers an orthogonal question: "which *tasks* ran, how
long did they take, how do they depend on each other, and why did the
re-ran ones re-run". None of that is derivable from CAS stats or
xcresult.

Both streams eventually feed Insights, and a BE roll-up can join them
by Xcode's build UUID + DerivedData path.

## References

- `internal/xcactivitylog/reader.go` — the CompilationCacheMetrics SLF
  reader; the analyzer has its own walker.
- `internal/xcelerate/wrapperless/` — the CAS stats pipeline; its
  emitter is one of the sidecar hosts.
- [XCLogParser](https://github.com/MobileNativeFoundation/XCLogParser) —
  reference SLF parser (Swift) used to cross-check our reader.
- [swift-build / llbuild manifest](https://github.com/swiftlang/swift-build)
  — source of truth for the `manifest.json` schema.
