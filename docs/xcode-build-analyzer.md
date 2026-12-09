# Xcode build-data analyzer

Design for a Go-based post-mortem analyzer. It fuses the three on-disk
artifacts Xcode drops by default (build.db, the llbuild manifest and the
xcactivitylog) into one structured report: the planned task graph, the
executed tasks with their durations, and why each task ran (cache
invalidation reason). The report is uploaded to the invocation's details
endpoint when the user opts in.

The goal is a Bitrise-side answer to "what actually happened in this
Xcode build and why" without needing XCMetrics, xcpretty, or any Swift
toolchain dependency on the caller side.

The analyzer lands as a stack of slices (ACI-5685; the upload is ACI-5714).
This doc describes the whole design. A feature is available once its slice
has merged.

| Slice | Scope |
|---|---|
| S1 | the xcodebuild wrapper drains output and forwards signals and exits |
| S2 | xcactivitylog parser |
| S3 | manifest join |
| S4 | build.db read and execution-reason classification |
| S5 | upstream attribution |
| S6 | `valueChanged` from llbuild's `computed_at`, and `skipped-failed-input` and `skipped-not-started` from its value's kind; against the prior build.db, behind the `precedes()` guard: the value hashes, `signatureChanged`, `new-task` |
| S6b | the input files the build's plan read (path, llbuild's stat, sha256 of project files, readers) for server-side build compare; every path in the report rewritten under virtual roots |
| S7 | `Run`: one entry point with a budget per stage, partial reports, the build.db pairing check, the prior status, `build.planHash`, `build.derivedDataPath`, `scheme`, `command` |
| S8 | pre-build capture primitive and the between-builds copy |
| S9 | details upload client and redaction (ACI-5714) |
| S10 | producer: analyze, then upload, off the build's path |
| S11 | the details-upload switch and the wrapper host (the first user-visible slice, opt-in) |
| S12 | the proxy hosts (enricher, wrapperless emitter) and the shutdown budget |
| S13 | capture wiring: wrapper pre-launch capture, wrapperless Start capture, `Keep` (clone only) at each build's end before the analysis and `Sweep` after |

## Goals

- **Planned tasks**: enumerate every task Xcode scheduled for this
  build, its action (`Ld`, `CompileC`, …), its argv where the manifest
  carries one, its declared inputs and outputs, and the target it belongs to.
- **Executed tasks + time**: for each planned task, did it run this
  build and if so, how long did it take.
- **Dependencies**: direct input/output file edges between described
  tasks; not the full build ordering, which also runs through
  description-less Gate nodes.
- **Execution reason**: when a task re-ran, which changed tasks led to it
  and whether its own value changed; against the build.db copied right
  before this build, or the copy kept from the previous build, when one
  exists, also whether its signature changed or it is new.
- **Failure reason**: the `error:` lines each task emitted, which need the
  nesting-aware walk (ACI-5725) to land on the right task.
- **Input files**: the files the plan read, with llbuild's stat of each
  and the project files' hashes, to compare two builds server-side.

Non-goals (v1): semantic diff of signatures ("this .swift file's
interface changed"), real-time streaming, anything that requires
patching the Xcode build system.

## Pre-build capture

build.db only holds the state after the build, so the "why did it re-run"
question needs a copy taken before the build started. S8 lands the
primitive, `priorcopy.Copies`; nothing calls it until S13.

- **Copy.** `Capture` copies a DerivedData's build.db, and its `-wal` when
  that is non-empty, into a dir of its own: an APFS clone (`clonefile`,
  darwin only). Where cloning is unsupported (a file system without
  clones, or a DerivedData on another volume than the captures) it falls
  back to a plain copy, when the caller allows one, of up to
  `priorcopy.CaptureOptions.MaxCopyBytes` for build.db and `-wal` together
  (`priorcopy.DefaultMaxCopyBytes`, 256 MB); zero or less clones only.
- **Torn copies.** `builddb.WhileUnchanged`, S4's read check, brackets the
  copy: a hot `-journal` before or after it, or a build.db whose size or
  mtime moved, drops it. The `-wal` gets its own bracket, since a WAL-mode
  write leaves build.db alone: one that changed or went during the copy
  drops it too. llbuild holds an exclusive lock for the whole build, so
  between builds the file is stable. `builddb.Read` reads a copy as it read
  the DB, the `-wal` beside it included.
- **The between-builds copy.** `Keep` captures a DerivedData's build.db as
  it is now and moves it into that DerivedData's slot, replacing the
  previous one unless that is newer. `TakeKept` moves the slot out as a
  `Capture`, so a kept copy serves one build. `precedes()` decides whether
  it is that build's prior (see [The prior diff](#the-prior-diff-s6)): if
  another build ran in between, it is not diffed and the prior status is
  `not-preceding`.
- **Layout**, under `Paths.BuildAnalyzerPriorDir()`
  (`~/.local/state/xcelerate/build-analyzer-prior`), from
  `priorcopy.New(paths.Paths)`:

  ```
  captures/<pid>-<unixnano>-<rand>/build.db[-wal]   one per Capture or TakeKept, until Release
  kept/<first 16 bytes of sha256(resolved DerivedData path), hex>/
      build.db[-wal]
      derived-data                                   the resolved path, dated to the capture
  ```

  The slot is keyed by the DerivedData's absolute path with symlinks
  resolved, or the absolute path alone when it can't be resolved, with no
  case folding. `Capture`, `Keep`, `TakeKept` and `Sweep` refuse dirs that
  are not absolute, so a zero `priorcopy.Copies` or a relative home can't act
  under the working dir.
- **Concurrency.** Processes share the dirs without locks. Every move into
  or out of a slot is a rename: whatever takes a slot (`TakeKept`, `Keep`,
  `Sweep`) first renames it onto an empty capture dir of its own, so two
  takers can't both get it and none gets a half-removed one. `Keep` puts
  back the slot's copy instead of its own when that one is newer, so of two
  racing `Keep`s the newer copy stays; newer goes by the wall clock, so
  after the clock steps back the older copy stays until it catches up, at
  worst a `not-preceding` prior. `Sweep` checks a slot where it is and
  takes it only when that check fails, checks it again once taken and puts
  a live one back, so it never removes a copy a `Keep` just made. A
  `TakeKept` while a `Keep`, or a `Sweep` past that first check, holds the
  slot gets `no-kept-copy`.
- **Cleanup.** `Sweep` removes captures whose process is gone (the pid in
  the name, checked with `kill(pid, 0)`) or that are 24 h old, and kept
  copies 7 days old or whose DerivedData has no build.db any more
  (deleted, or its build folder cleaned). It leaves files, and capture
  dirs whose name doesn't parse, alone.
- **Failure reasons.** `Capture`, `Keep` and `TakeKept` fail with a
  `*priorcopy.CaptureError` whose `Reason` is `no-build-db`, `no-kept-copy`,
  `in-flux`, `clone-unsupported`, `too-large` or `io-error` (a copy stopped
  by its context included), for the Report's prior status.
- **Cost.** On an M-series Mac's APFS, a capture that clones takes
  0.1–0.25 ms whatever the size; one that copies takes 0.6 ms for Nuke's
  0.9 MB build.db, 8 ms for 35.5 MB and 21 ms for 55 MB (medians of 21). A
  clone shares blocks with build.db until llbuild rewrites them; a copy
  costs its size. Disk use is one capture per running build plus one kept
  copy per DerivedData.

S13 wires it into the hosts:

| Host | Prior build.db |
|---|---|
| xcodebuild wrapper | `Capture` before it launches xcodebuild (clone, or copy up to the cap), when it set the DerivedData itself |
| wrapperless (Xcode IDE, proxy) | a clone-only `Capture` on the DerivedData watcher's Start event (none for archive builds), else `TakeKept` (nothing is kept for a DerivedData on another volume); a warm ⌘B that reuses a plan fires no Start, so only the kept copy covers it |
| enricher | none |
| CI with a fresh DerivedData | none: no build.db exists before the build (`no-build-db`) |

At a build's end the host takes the build's prior (its capture, else
`TakeKept`), then calls `Keep` with the zero options, clone only, before
the analysis, so a quick next build finds the kept copy, and calls `Sweep`
after the analysis. The analysis releases the build's capture on every
path, or the wrapper does when it spawns none. The wrapperless producer claims
the newest capture taken no later than the build's start plus a small
slack; eviction, TTL and shutdown release unclaimed ones.

The Report's prior status says what became of it (see
[Prior status](#prior-status)); S13 may add why a capture failed, from
`priorcopy.CaptureError`'s reason.

## Run (S7)

`buildanalyzer.Run(ctx, logPath, RunOptions)` is the one entry point: it
turns one build's log into a full report, or a partial one.

```go
type RunOptions struct {
	Roots        prefixmap.Roots // the host's; Roots.DerivedDataPath is the DerivedData read
	PriorBuildDB string          // the build.db copy taken before the build; "" for none
	HashBudget   time.Duration   // input file hashing, within half the input files stage; 0 is 5 s
	Scheme       string          // copied onto build.scheme
	Command      string          // copied onto build.command
}
```

It runs five stages in order, each needing the ones before it:

1. **Log.** `ReadReport` on `logPath`, made absolute. With no
   `Roots.DerivedDataPath`, the DerivedData is the one the log sits in
   (`<dd>/Logs/<kind>/<name>`).
2. **Plan.** The plan the log names (`build.buildDescriptionHash`,
   `buildplan.ManifestFor`), else the newest one (`buildplan.Locate`) when
   the build used it (see
   [Pairing](#pairing-builddb-and-the-plan-with-the-log)); then
   `JoinManifest`, and `build.planHash` names the plan joined.
3. **build.db.** `builddb.Locate` and `builddb.Read`, the pairing check
   below (`builddb.WrittenAt`), the prior (`builddb.Read`,
   `builddb.Unchanged`, then `builddb.Snapshot.WithPrior`), then
   `Classify`.
4. **Input files.** `ListInputFiles` with the roots `PlanRoots` completes,
   the container `buildplan.Container` reads beside the plan, and the hash
   budget.
5. **Paths.** `NormalizePaths` with the same roots, always, last.

Run returns an error only when ctx has ended (cancelled or past its
deadline) before `NormalizePaths`: the caller then has no use for a
report. `NormalizePaths`, last, can finish past the deadline, and the
report is still returned. Every other failure leaves a partial report, or
a prior status that says so (`not-preceding`, `unreadable`, `timeout`),
and a warning saying why, for the host's log, its paths not normalized:
the error, or what a check compared (build.db's or the plan's mtime
against the log's build times, the plan or the dir it looked in).

### Budgets

With a ctx deadline, Run keeps 10 % of the time it had at its start in
reserve and splits the rest: log 20 %, plan 10 %, build.db 40 % (the
prior's read and `Classify` included), input files 30 %. A stage's share
counts from when it starts, and no stage runs past the end of the 90 %: a
stage that overran shortens the ones after it, which run out sooner and
leave the report partial. The reserve is left for the steps no stage
deadline stops (below), once they overrun the stages' end, and for the
report's assembly. Should the steps before `NormalizePaths` outrun the
reserve too, Run fails.

The hashing gets the lesser of `HashBudget` and half of what is left of
the input files stage as `ListInputFiles` starts, counted from then, so it
ends by the stage's midpoint and the rows survive a cut hashing.

A stage stops at its deadline only inside its reads and loops: the log and
the manifest between chunks (`ctxio.Reader`), build.db and the prior
between rows, `Classify` between tasks, the input file listing between
commands and the hashing between reads. Each build.db read also stops at
30 s of its own, with or without a deadline. The rest runs to its end:
opening the files (`os.Open` of the log and the manifest, SQLite's connect
to build.db and the prior as their read begins), the log's parse, locating
the plan and build.db, the manifest join, the prior's checks (`precedes()`
and `builddb.Unchanged`), `Classify`'s cause index, `PlanRoots`' read of
`build-request.json` and its git walk, building and sorting the input file
rows, and `NormalizePaths`. With no deadline the stages are unbounded but
for the build.db reads' 30 s, and the hashing gets `HashBudget`.

A stage that ran out is told from one that failed by its error: one that
ends in a deadline or a cancel, the stage's or a build.db read's own 30 s,
is a `*-timeout`.

On every build measured the stages take milliseconds: on Nuke the log
0.3–6 ms, the plan 1–10 ms, build.db with a prior 4–24 ms, the input files
1–2.5 ms, the paths under 0.5 ms; Kickstarter's 96 MB build.db reads in
84–221 ms and its input files list in 43–61 ms (S6b).

### Partial reports

A partial report carries `"partial": "<reason>"`, the first stage's that
degraded, and `"unjoined"`, the build data left out (`manifest`,
`build.db`, `inputFiles`); a full report has neither.

| Stage | Condition | `partial` | `unjoined` |
|---|---|---|---|
| log | no log at the path (none found, `""`), or not one `ReadReport` reads | `log-unreadable` | all three |
| log | out of its share | `log-timeout` | all three |
| plan | there is no DerivedData, or the plan the log names is not in it; or the log names none and the DerivedData has none, the newest plan's dir was last used more than 1 s before the log's `startedAt`, or the log has no build times | `build-plan-missing` | all three |
| plan | the log names none, and the newest plan's dir was last used more than 1 s after the log's `finishedAt` | `newer-build-data` | all three |
| plan | `manifest.json` can't be read; or, for a reason other than not existing, XCBuildData can't be listed or the newest plan's dir can't be stat'ed | `build-plan-unreadable` | all three |
| plan | out of its share | `build-plan-timeout` | all three |
| build.db | the DerivedData has none | `build-db-missing` | `build.db`, `inputFiles` |
| build.db | `builddb.ErrInFlux` | `build-db-in-flux` | `build.db`, `inputFiles` |
| build.db | `builddb.ErrUnsupportedSchema` | `build-db-unsupported-schema` | `build.db`, `inputFiles` |
| build.db | any other read error | `build-db-unreadable` | `build.db`, `inputFiles` |
| build.db | written more than 1 s after the log's `finishedAt` | `newer-build-data` | `build.db`, `inputFiles` |
| build.db | not written since 1 s before the log's `startedAt`, or the same as the prior, or the log has no build times | `build-db-unpaired` | `build.db`, `inputFiles` |
| build.db | reading it ran out of the stage's share or of its own 30 s | `build-db-timeout` | `build.db`, `inputFiles` |
| build.db | `Classify` ran out of the stage's share, the prior's read included | `build-db-timeout` | `build.db` |
| input files | out of its share | `input-files-timeout` | `inputFiles` |
| prior | any status but `unchanged` (the [prior status](#prior-status)) | — | — |

`build.planHash` names the plan only when its manifest joined: a report
with `manifest` in `unjoined` has none. The log's own plan is joined even
when a later build ran: plans are content-addressed, so it is the one the
build ran with. The newest plan stands in only when the log names none,
and only when the build used it (below). A plan whose manifest does not
read still names the project, so `PlanRoots` reads its
`build-request.json` all the same. `build-db-in-flux` is not labelled a
later build's: a `-journal` that stays is also what the log's own build
leaves when it crashes mid-write. A hashing budget that runs out is no
partial report: the rows stay, unhashed, with `inputFileHashesIncomplete`.

### Pairing build.db and the plan with the log

build.db is shared by every build in the DerivedData, so Run checks that it
is the one the log's build left before classifying against it: when build.db
was last written (`builddb.WrittenAt`: its mtime, and a non-empty `-wal`'s),
against the log's build times, 1 s of slack either way.

- **Written after the build:** a later build ran, `newer-build-data`. The
  stat is taken after `builddb.Read`, which saw no write during its read,
  so it dates the rows read, or a write after them. A non-empty `-wal`
  written after the build counts too.
- **Not written since the build started:** the build stopped before
  llbuild, which commits every build it runs (a cancelled one included),
  `build-db-unpaired`. Classifying would read the previous build's rows as
  this build's `ran-unlogged`. A `-wal` written during the build does not
  pair it: its frames may never have been committed.

Measured on 14 logs in nine real DerivedDatas (the Nuke and a minimal app
IDE builds, scripted Nuke builds that failed, were cancelled or continued
after errors, and four others): build.db's mtime minus the log's
`finishedAt` was −3.5 s to −3 ms on each DerivedData's last build, and
+3.8 s to +7.9 s on the five logs a later build followed, the closest
scripted back to back.
Its mtime minus `startedAt` was +0.98 s to +35 s on every own build. A
reused plan's dir mtime minus `finishedAt` was −37 s to +21 ms on own builds
and +2.8 s to +6.9 s when a later build reused it.

The newest plan stands in for an unnamed one by the same check on its
dir's mtime: a later build used it past 1 s after the log's `finishedAt`
(`newer-build-data`), or no build used it since 1 s before its
`startedAt` (`build-plan-missing`). A build creates or touches the plan it
uses as it starts: swift-build's `BuildDescriptionManager` touches the
`<hash>.xcbuilddata` dir of a plan it loads from disk or holds in memory.
The log names the plan only when the build loads or creates it (its
`CreateBuildDescription` section), so an unnamed log is a build that reused
a plan held in memory, such as an IDE's warm build. Measured on 16 logs in
15 real DerivedDatas (the IDE and scripted Nuke builds above and ten other
scripted builds; a copied DerivedData whose mtimes the copy rewrote left
out): the plan's dir mtime minus `startedAt` was +159 ms to +1.24 s on
every build whose plan no later build used, +159 and +163 ms where the
build reused a plan from disk, and a new plan's dir was created 35 ms to
1.07 s after `startedAt`. Every one of those logs names its plan;
7 of 18 third-party IDE fixture logs (tuist's) name none, with no
DerivedData beside them, so the touch of a plan held in memory, which
swift-build runs on a background queue, is from its source, not measured.

A check after the fact (many logged tasks with a manifest key coming out
`unclassified`) was measured and rejected. Across 13 own and 16 swapped
log and build.db pairs from the Nuke chains, it flagged a cancelled build
(43 %) and a failed one (50 %) with their own build.db, read 0 % on 3 of 10
swaps with a later build.db and 18–24 % on 2 more, and 0–33 % on every swap
with an earlier one, which left 9–78 planned-only tasks wrongly
`ran-unlogged`.

### Prior status

`"prior": {"status", "detail"}` says what became of `PriorBuildDB` once
Run read build.db and its mtime paired it with the log; it is absent when
Run did not get that far, and Run reads no prior before then.

| `status` | Meaning | `detail` |
|---|---|---|
| `joined` | passed `precedes()`, and `Classify` diffed against it | — |
| `none` | no prior was given | — |
| `not-preceding` | `builddb.Snapshot.WithPrior` refused it (`builddb.ErrNotPreceding`); `Classify` diffs nothing | the check it failed: `prior iteration 1 is not the one before build iteration 3`, `1 kept row differs from the prior's`, `no kept rows to compare` |
| `unreadable` | `builddb.Read` failed on it; `Classify` diffs nothing | the error, its paths normalized |
| `timeout` | reading it, or `Classify` against it, ran out of time; nothing is diffed | the error |
| `unchanged` | it holds build.db's iteration and every row (`builddb.Unchanged`): the build did not reach llbuild; build.db is not classified, `build-db-unpaired` | — |

`unchanged` is a status of its own rather than a `not-preceding`: the copy
is sound, and it proves build.db is the previous build's, which stops the
classification; a `not-preceding` prior only drops the diff. The mtime check
usually catches such a build first; the prior catches it when the clock
does not tell. A prior read that ran out leaves `Classify` the rest of the
stage without it: when that is nothing, the report is `build-db-timeout`;
after a read's own 30 s, the report is classified and only the diff is
missing.

## Inputs — what Xcode drops on disk for every build

No flags required. Every Xcode build writes these as a side-effect.

### 1. `build.db` — llbuild incremental state

Path on Xcode 26: `<DerivedData>/Build/Intermediates.noindex/XCBuildData/build.db`,
read by `builddb`. It sits next to the `<build-hex>.xcbuilddata/` dirs, not
inside one, and covers every plan in them: one row per rule key, shared by
all the plans.

SQLite database. Source of "did this task's signature change". Key tables as
observed on Xcode 26.x:

- `key_names (id INTEGER PRIMARY KEY, key STRING UNIQUE)` — interned string
  pool for rule keys. Keys carry a one-byte rule-kind prefix: `C` for a
  Command rule (manifest-command-keyed), `N` for a Node rule (file /
  virtual node), `S` for a directory tree's signature and `D` for a
  directory's listing. The classifier looks up a Task's rule as
  `builddb.CommandKey(Task.ManifestKey)`, `"C"` + the key; a Task without
  one gets no reason. Attribution tells a Command's rule apart with
  `builddb.IsCommandKey` and reads its manifest key back with
  `builddb.ManifestKey`.
- `rule_results (key_id, value BLOB, signature INTEGER, built_at INTEGER,
  computed_at INTEGER, start REAL, end REAL, dependencies BLOB)`.
  - `built_at` is **an iteration counter, not a timestamp**: the
    iteration the rule last ran. llbuild writes a row only when it runs
    the task, so a reused rule keeps an older value.
  - `computed_at` is the iteration the rule's value last changed. llbuild
    reruns a rule when an input's `computed_at` is past the rule's
    `built_at`.
  - A NULL `built_at` or `computed_at` reads as 0, which keeps the row in
    the snapshot; a task over a NULL `built_at` is `unclassified` and has
    no `iteration`. A row whose `key_names` key is NULL is left out.
  - `start` / `end` are seconds on a clock that is not CoreFoundation
    absolute time, so they order rules within one build but can't be
    compared with the activity log's wall-clock.
  - `signature` is an 8-byte INTEGER (int64 / uint64 bit pattern) hashing
    the task as swift-build planned it: a Command's command line, inputs
    and outputs, and for an in-process task its action's state too, which
    a regenerated plan can change while the manifest stays byte-identical.
    llbuild reruns a rule whose signature changed (`BuildEngine.cpp`).
    `Task.Signature` is its big-endian bytes as 16 lowercase hex chars.
  - `value` is the rule's llbuild `BuildValue`: a kind byte, then for an
    input file (`ExistingInput`) or a Command (`SuccessfulCommand`) a
    uint32 count and that many file stats (`FileInfo.h`). The analyzer
    hashes a Command's value and reads its kind byte: 12,
    `PropagatedFailureCommand` (`builddb.IsPropagatedFailure`), marks a
    command llbuild skipped for a failed or missing input, and 14,
    `SkippedCommand` (`builddb.IsSkippedCommand`), one swift-build
    declined to start (`BuildValue.h`). `builddb.DecodeFileInfo` decodes
    an input file's value (see [`FileInfo`](#fileinfo)).
  - `dependencies` packs the adjacency (there is no `rule_dependencies`
    table since llbuild's schema v7): little-endian uint64 slots of
    `key_id<<2 | singleUse<<1 | orderOnly` (llbuild's `SQLiteBuildDB.cpp`).
    The reader keeps each untagged dependency once: llbuild never reruns a
    rule for an order-only or single-use input.
- `info (id, version, client_version, iteration)` — llbuild's row has
  id 0. `iteration` drives the classifier; llbuild commits it, from 1, in
  the same transaction as the build's rows. The reader refuses any
  `version` but 17, the dependency-slot layout it decodes, and a DB with
  no info table or row, or a NULL in it (`builddb.ErrUnsupportedSchema`).
  `client_version` is llbuild's key and value encoding version (9 on every
  DB seen), recorded but not checked.

`new-task`, `signatureChanged` and the value hashes need the build.db as
it was before the build: the pre-build capture above. `valueChanged`,
`skipped-failed-input` and `skipped-not-started` do not: `computed_at` and
the value's kind are llbuild's own records.

### 2. `manifest.json` — static planned task graph

Path: `<DerivedData>/Build/Intermediates.noindex/XCBuildData/<build-hex>.xcbuilddata/manifest.json`,
read by `buildplan`. It is JSON (not the YAML `manifest-*.xcbuild` older write-ups describe):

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

- `commands` is keyed by llbuild's command name: a priority prefix and
  scope (`P0:::`, or
  `P2:target-<name>-<guid>-SDKROOT:<sdk>:SDK_VARIANT:<variant>:Debug:`)
  followed by the description.
- `tool` is llbuild's tool label: `shell`, `swift-driver-compilation`,
  `linker`, `file-copy`, `phony`, `auxiliary-file`, … It is often a generic
  `shell` (Ld, CreateUniversalBinary, ExtractAppIntentsMetadata, …), so a
  Task's tool is its action instead: the first word of its signature, or of
  its description on a planned-only task.
- `description` is the activity-log section signature without the
  `(in target 'X' from project 'Y')` suffix the log appends and the
  backslash of each `\X` escape the log adds. It is the **join key**.
- Only `shell` commands carry `args` and a `signature`: all 1,313 of the
  32,579 commands sampled. The 32-hex `signature` equals no activity-log
  signature.
- Orchestration commands (`phony`, Gate aggregation nodes included, and
  `stale-file-removal`) carry no description. The join skips them, so its
  dependency edges are direct file edges between described tasks.
- An input ending in `/` is a directory-tree node (a `Copy` of a module
  file, `CodeSign` of the framework's `Info.plist`): it reads that path and
  everything under it, so the join links it to the commands that output
  either.

The manifest is the authoritative "what Xcode planned to do" input.

### 3. `.xcactivitylog` — executed tasks + timing

Path: `<DerivedData>/Logs/Build/<UUID>.xcactivitylog`, read by `activitylog`.

Gzipped SLF; current logs start `SLF013#` (format version 13). Source of
"did this plan actually run, and for how long"; per-task outcomes wait on
the nesting-aware walk (see **Failure reason** under Goals). Each executed
command is an `IDEActivityLogCommandInvocationSection` carrying:

- `signature` — becomes `Task.Key`. It matches the manifest command's
  `description` modulo the `(in target 'X' from project 'Y')` suffix and
  `\X` escapes, so it is the join key.
- `commandDetailDesc` — read only to find the `CreateBuildDescription`
  section, whose `xcbuildSignature` names `BuildDescriptionHash`.
- `timeStartedRecording` / `timeStoppedRecording` — wall-clock.

`internal/xcactivitylog/reader.go` reads CompilationCacheMetrics from the
same format. The analyzer shares no code with it and walks every section
(not a line scanner — SLF payloads trip bufio.Scanner).

## Output

The Report is uploaded, not printed or kept on disk. Each invocation's
report goes, redacted, to the analytics backend's invocation details
endpoint (`PUT /invocations/<id>/details`, header `Version: 1`) as gzipped
JSON in an envelope:

```jsonc
{
  "schemaVersion": 1,
  "report": {
    "prior": { "status": "joined" },
    "build": {
      "title": "Build Foo",
      "scheme": "Foo",
      "command": "build [Foo / Debug]",
      "startedAt": "2026-11-23T10:15:04Z",
      "finishedAt": "2026-11-23T10:17:22Z",
      "duration": 138000000000,
      "buildDescriptionHash": "d3b07384d113edec49eaa6238ad5ff00",
      "planHash": "d3b07384d113edec49eaa6238ad5ff00",
      "derivedDataPath": "/^home/Library/Developer/Xcode/DerivedData/Foo-bbfuubskjhzklpaacenggcvbtkql"
    },
    "tasks": [
      {
        "key": "Ld /^dd/Build/Products/Debug/Foo.app/Foo normal (in target 'Foo' from project 'Foo')",
        "target": "Foo",
        "tool": "Ld",
        "startedAt": "2026-11-23T10:17:21Z",
        "duration": 420000000,
        "planned": true,
        "ran": true,
        "inputs":  ["/^dd/Build/Intermediates.noindex/Foo.build/Debug/Foo.build/Objects-normal/arm64/a.o", "<target-Foo-<guid>--begin-linking>"],
        "outputs": ["/^dd/Build/Products/Debug/Foo.app/Foo"],
        "args": ["/^xcode/Toolchains/XcodeDefault.xctoolchain/usr/bin/clang", "-isysroot", "/^xcode/Platforms/MacOSX.platform/Developer/SDKs/MacOSX27.2.sdk", "…"],
        "priority": 2,
        "manifestKey": "P2:target-Foo-<guid>-SDKROOT:macosx27.2:SDK_VARIANT:macos:Debug:Ld /^dd/Build/Products/Debug/Foo.app/Foo normal",
        "executionReason": "ran-this-build",
        "iteration": 7,
        "signature": "9fc2e71583cbe7be",
        "upstreamChangedCount": 1,
        "changeCauseKeys": ["SwiftDriver\\ Compilation Foo normal arm64 com.apple.xcode.tools.swift.compiler (in target 'Foo' from project 'Foo')"],
        "valueChanged": true,
        "priorValueHash": "a7e894ad9c40fbfb",
        "currentValueHash": "656a6475a7fabfe4"
      }
    ],
    "dependencies": [{ "from": "…", "to": "…" }],
    "rootCauseKeys": ["SwiftDriver\\ Compilation Foo normal arm64 com.apple.xcode.tools.swift.compiler (in target 'Foo' from project 'Foo')"],
    "inputFiles": [
      { "path": "/^dd/SourcePackages/checkouts/Pkg/Sources/Pkg/Pkg.swift", "size": 512, "modTime": "2026-11-20T08:01:12.5Z", "mode": 33188, "readers": 2 },
      { "path": "/^src/Foo.xcodeproj/project.xcworkspace/xcshareddata/swiftpm/Package.resolved", "size": 1024, "modTime": "2026-11-18T09:30:00Z", "mode": 33188, "sha256": "134481f82136…", "readers": 0 },
      { "path": "/^src/Foo/Assets.xcassets", "size": 128, "modTime": "2026-11-20T08:00:03Z", "mode": 16877, "readers": 1 },
      { "path": "/^src/Foo/Foo.swift", "size": 3362, "modTime": "2026-11-23T10:14:58.169683Z", "mode": 33188, "sha256": "e5c42d056ef4…", "readers": 3 },
      { "path": "/^src/Foo/Gone.h", "readers": 1, "missing": true }
    ]
  }
}
```

A path under one of the build's roots reads under the root's virtual name
(see [Paths](#paths-s6b)); the input files are described in
[Input files](#input-files-s6b). A real report in its envelope is in
[Example: Run and the upload envelope](#example-run-and-the-upload-envelope).
A partial report starts with why, and what it left out (see [Run](#run-s7)
and [Example: a partial report](#example-a-partial-report)):

```jsonc
{
  "partial": "newer-build-data",
  "unjoined": ["build.db", "inputFiles"],
  "build": { "title": "Build Foo", "…": "…" },
  "tasks": [ … ],
  "dependencies": [ … ]
}
```

`build.scheme` and `build.command` are the host's (`build.command` is the
short form the invocation carries, such as `build [Foo / Debug]`), not the
log's. `build.planHash` is the plan Run joined: `buildDescriptionHash`
when the log names one, the newest plan's when it stood in for an unnamed
one, none when no plan was joined. `startedAt` and `finishedAt` are absent
when the log was not read or has no build times. `build.derivedDataPath`
is the DerivedData Run read, under the roots that hold it but never as
`/^dd`: as `/^dd` every report would carry the same string, while this one
still tells two DerivedDatas, and so two builds' incremental state, apart
without naming the user. A DerivedData under no root (a CI dir outside
home and the project) is sent as is.

A planned-only task (`planned` without `ran`) has no `startedAt` or
`duration`; tell one by `ran`, never by those fields. Its key is its
description followed by ` (in target '<name>')` when it has a target, or
its full manifest key when another task's key would be the same (one
target built for several SDKs, same-named targets of two projects, a
package's product and target of one name) or the manifest key doesn't end
in `:` and the description. A ran task
holding its command's file lists takes its manifest key the same way when
another row shares its signature, as a target built for two SDKs logs.
Dependency edges and the cause lists name tasks by these keys (the cause
lists name a Command no task represents by its manifest key). S9 freezes
this shape, with S7's fields, as v1 in a golden file.

**Redaction.** Before upload, every task's `args` lose: the value of a
`KEY=VALUE` pair whose key names a secret (`TOKEN`, `SECRET`, `PASS`,
`API_KEY`, `PRIVATE_KEY`, `AUTH`, `SESSION`, `CREDENTIAL`, …); a URL's
userinfo; and every value (4+ characters) of the env vars
`BITRISE_SECRET_ENV_KEY_LIST` names. Each becomes `[REDACTED]`.

**Switch.** Off by default. `activate xcode --details-upload` turns it on
in the xcelerate config; `BITRISE_BUILD_CACHE_XCODE_DETAILS_UPLOAD`
overrides the config in either direction. With the switch off nothing is
analyzed either.

## Data model

A `Report` is one build: `build` (a `BuildMeta`) describes the log's
primary build section, and `tasks` holds one `Task` per command the log
ran, in log order, followed by one per manifest command no log section
joined. A ran Task's `key` starts as its section signature, which can
repeat: a target built for two SDKs runs some of its signatures twice. The
join gives each Task that represents a manifest command a key no other
Task has, so each `Dependency`'s `from` and `to` names one Task, and each
of a Task's `changeCauseKeys` and of the Report's `rootCauseKeys` (S5)
names at most one Task: a cause key that matches no task's `key` is the
manifest key of a command no task represents. A joined Task's
`manifestKey` names its llbuild command; build.db keys that command's rule
`C` + the same key (`builddb.CommandKey`, S4). `inputFiles` holds one
`InputFile` per file the plan read, keyed by its `path`, which names no
task (S6b). Each stage fills its own fields; the tables say which stage
sets each. `NormalizePaths` runs last and rewrites every path in place,
the keys included, so the keys still match each other after it. `Run`
(S7) runs the stages for one log and records what became of them:
`partial` and `unjoined` when it left build data out, `prior` (a `Prior`)
for the prior build.db, and the host's and the joined plan's `build`
fields.

### Report

| Field | Set by | Meaning |
|---|---|---|
| `build` | log read (S2) | The log's primary build, a `BuildMeta`. |
| `tasks` | log read (S2) | One `Task` per command section in the log, in log order; `null`, not `[]`, when the log has none. |
| `tasks` (appended) | manifest join (S3) | One planned-only `Task` per described manifest command no row joined, in manifest-key order. |
| `dependencies` | manifest join (S3) | `Dependency` edges between Tasks, sorted by `from`, then `to`. Absent when there are none. |
| `rootCauseKeys` | attribution (S5) | The `key`s of the tasks whose `rootCause` is set, one per command, sorted; a root cause no task represents, by its manifest key. Set on a report joined in the same process; absent when there are none, and on a build.db's first build. |
| `inputFiles` | ListInputFiles (S6b) | One `InputFile` per input file node the plan's commands read in build.db, directly or through a directory tree, Xcode and toolchain files left out, and the container's `Package.resolved` when it is a project file; sorted by `path`, at most 20,000. Absent when there are none, and without a build.db. |
| `inputFilesTruncated` | ListInputFiles (S6b) | True when `inputFiles` was cut at 20,000: the `Package.resolved` row stays, then project, derived and other files, each by path. |
| `inputFileHashesIncomplete` | ListInputFiles (S6b) | True when the hashing ran out of its budget (`HashBudget`, 5 s by default) before every project regular file was hashed; those rows stay, without `sha256`. |
| `dependencies`, `rootCauseKeys` | NormalizePaths (S6b) | Renamed with the task keys they name, sorted again, an edge both of whose ends now read the same as another's merged into it. |
| `tasks` | Run (S7) | `[]` when the log was not read. |
| `partial` | Run (S7) | Why Run left build data out, the first stage's that degraded: `log-unreadable`, `log-timeout`, `build-plan-missing`, `build-plan-unreadable`, `build-plan-timeout`, `newer-build-data`, `build-db-missing`, `build-db-unpaired`, `build-db-in-flux`, `build-db-unsupported-schema`, `build-db-unreadable`, `build-db-timeout` or `input-files-timeout` (see [Partial reports](#partial-reports)). Absent on a full report. |
| `unjoined` | Run (S7) | The build data Run left out, in stage order: `manifest`, `build.db`, `inputFiles`. Absent on a full report, present on every partial one. |
| `prior` | Run (S7) | A `Prior`: what became of `RunOptions.PriorBuildDB`. Absent when Run did not read build.db, or build.db's mtime did not pair it with the log. |

### BuildMeta

| Field | Set by | Meaning |
|---|---|---|
| `title` | log read (S2) | Title of the log's longest build section, e.g. `Build CasProbe`. |
| `startedAt`, `finishedAt` | log read (S2) | That section's start and stop, UTC. |
| `duration` | log read (S2) | `finishedAt` − `startedAt`, in nanoseconds. |
| `buildDescriptionHash` | log read (S2) | The last plan a `CreateBuildDescription` section names inside the build's window: `XCBuildData/<hash>.xcbuilddata`. Absent when none does. |
| `title` | NormalizePaths (S6b) | Its paths' roots by their virtual names. |
| `scheme`, `command` | Run (S7) | The host's (`RunOptions.Scheme`, `RunOptions.Command`), not the log's; `command` is the short form the invocation carries, such as `build [Foo / Debug]`. Absent when the host gave none. |
| `planHash` | Run (S7) | The plan whose manifest Run joined: `buildDescriptionHash`, or the newest plan's when it stood in for an unnamed one. Absent when none joined. |
| `derivedDataPath` | Run (S7) | The DerivedData Run read: `RunOptions.Roots.DerivedDataPath`, else the one the log sits in. Absent when there is neither. |
| `startedAt`, `finishedAt` | Run (S7) | Absent when the log was not read or has no build times. |
| `command` | NormalizePaths (S7) | Its paths' roots by their virtual names. |
| `derivedDataPath` | NormalizePaths (S7) | Its root by its virtual name, the DerivedData's own left out, so it never reads `/^dd` and still tells two DerivedDatas apart; one under no other root is kept as is. |

### Task

| Field | Set by | Meaning |
|---|---|---|
| `key` | log read (S2) | The section signature. |
| `key` | manifest join (S3) | On a planned-only task, the command's description followed by ` (in target 'X')` when it has a target, or the full manifest key when that doesn't end in `:` and the description. A task holding its command's file lists takes the full manifest key instead when another task's key would be the same (one target built for several SDKs). |
| `target` | log read (S2) | The name in the signature's `in target 'X'` clause; absent when there is none. On a planned-only task, the target the manifest key names. |
| `tool` | log read (S2) | The signature's first word as written (`Ld`, `SwiftCompile`, …), less the backslash of an escaped space (`SwiftDriver` from `SwiftDriver\ Compilation …`): a prose signature gives a prose word (`Create` from `Create build request`). On a planned-only task, the description's. |
| `startedAt` | log read (S2) | When the section started, UTC. Absent on a planned-only task; tell one by `ran`, not by this field. |
| `duration` | log read (S2) | How long it ran, in nanoseconds. Absent on a planned-only task, and on a ran task whose section starts and stops on one timestamp, so tell the two apart by `ran`. |
| `planned` | manifest join (S3) | True: the task joined a manifest command, by description and target, or, as a swift sub-event, its target's driver. |
| `ran` | log read (S2) | True: the log has a section for the task. |
| `inputs`, `outputs` | manifest join (S3) | The command's declared file paths and virtual nodes. A swift driver's go on one task only: its own row, else its first sub-event. |
| `args` | manifest join (S3) | The command's argv; only `shell` commands carry one. |
| `priority` | manifest join (S3) | The manifest key's `P<N>:`, swift-build's task priority: a higher one is scheduled first among ready tasks. |
| `manifestKey` | manifest join (S3) | The command's full llbuild key, `P<N>:` prefix included. |
| `executionReason` | Classify (S4) | Why the task ran or didn't, from its command's build.db rule: `ran-this-build` (`built_at` is `info.iteration` and the log has a section), `ran-unlogged` (`built_at` is `info.iteration`, no section), `skipped-up-to-date` (an older, non-zero `built_at`, no section), `never-built` (no rule: llbuild never finished the command in this DerivedData) or `unclassified` (the rule contradicts the log or the DB). Absent without a `manifestKey` or a build.db. A swift sub-event carries its driver's. |
| `iteration` | Classify (S4) | The rule's `built_at`: the llbuild iteration that last ran the command, a counter, not a time. Absent when no rule matched or its `built_at` is NULL. |
| `signature` | Classify (S4) | The rule's llbuild signature, its 8 big-endian bytes as 16 lowercase hex chars; llbuild reruns a command whose signature changed. Absent when no rule matched or its `signature` is NULL. |
| `upstreamChangedCount` | attribution (S5) | How many commands whose value changed this build reach the task's command through inputs that changed this build, transitively, each once. Set, like the three fields below, only on a task whose rule ran this build (`ran-this-build`, `ran-unlogged`), and not on a build.db's first build; absent when zero. |
| `rootCause` | attribution (S5) | True when `upstreamChangedCount` is zero: the rerun started at the task (an edited source file it reads, a changed command line, a missing output, a task that runs every build). A swift sub-event carries its driver's. |
| `changeCauseKeys` | attribution (S5) | The nearest of those commands, each by the `key` of the task that represents it, sorted, at most 10. A command no task represents is walked through; one with no changed command upstream (or, when the walk reaches only a cycle of such commands, the nearest) is named by its manifest key. Never empty, on a report joined in the same process, while `upstreamChangedCount` isn't zero. |
| `changeCauseKeysTruncated` | attribution (S5) | True when `changeCauseKeys` was cut at 10. |
| `executionReason` | Classify (S6) | Also `skipped-failed-input` (`built_at` is `info.iteration`, but the value's kind is `PropagatedFailureCommand`: llbuild skipped the command for a failed or missing input) or `skipped-not-started` (the value's kind is `SkippedCommand`: swift-build declined to start it), whether or not the log has a section. Neither has `valueChanged`, `rootCause` or causes. |
| `executionReason` | prior diff (S6) | `new-task`: a `ran-this-build` task whose rule the prior build.db has no row for, so llbuild ran it because it had never built it. |
| `rootCause` | prior diff (S6) | Also true on a `new-task` or `ran-unlogged` task whose rule the prior has no row for, with no `upstreamChangedCount` or `changeCauseKeys`: its inputs did not make it run. |
| `valueChanged` | Classify (S6) | True when the rule ran this build and its value changed: its `computed_at` is `info.iteration`. Needs no prior. Absent on a build.db's first build, on a `skipped-failed-input` or `skipped-not-started` task, and with a NULL `computed_at`, which reads as 0. A swift sub-event carries its driver's, as it does the prior diff's fields. |
| `priorValueHash`, `currentValueHash` | prior diff (S6) | On a `valueChanged` task whose rule the prior has a row for, the first 8 bytes of the SHA-256 of the prior's and of the current value, hex. Like the two fields below, absent without a prior and on a build.db's first build. |
| `signatureChanged` | prior diff (S6) | True when the rule's signature differs from the prior row's: swift-build planned the task differently, which llbuild reruns a rule for. It doesn't change `executionReason`. |
| `priorSignature` | prior diff (S6) | The prior row's signature, hex like `signature`, on a `signatureChanged` task. |
| `key` | NormalizePaths (S6b) | Its paths' roots by their virtual names. A key that named one task still names one: where two would read the same, each takes its normalized manifest key, then a ` #<n>` suffix. |
| `inputs`, `outputs` | NormalizePaths (S6b) | Each path's root by its virtual name, a virtual node's paths too. |
| `args`, `manifestKey` | NormalizePaths (S6b) | Each path's root by its virtual name, so the `manifestKey` may no longer name its build.db rule. |
| `changeCauseKeys` | NormalizePaths (S6b) | Renamed with the keys they name and sorted again; in the process that classified the report, cut to 10 again from all of them, `changeCauseKeysTruncated` with it. |

### Dependency

| Field | Set by | Meaning |
|---|---|---|
| `from` | manifest join (S3) | The `key` of the task whose command outputs a file. |
| `to` | manifest join (S3) | The `key` of the task whose command inputs that file, or a directory-tree input (`p/`) holding it. |

Edges join described commands only: ordering that runs through a command
with no description (Gate and other phony commands) is not in the graph.
A virtual node one described command outputs and another inputs, such as
`<ClangStatCache …>` or `<TRIGGER: …>`, does link them (10 of the 101
edges in the Nuke example below). One edge stands for each pair of
commands, however many paths link them, and a task never depends on
itself.

### InputFile

| Field | Set by | Meaning |
|---|---|---|
| `path` | ListInputFiles (S6b) | The file's absolute path, its build.db node key without the `N`. |
| `size`, `modTime`, `mode` | ListInputFiles (S6b) | llbuild's stat of the file as the build read it: bytes, mtime (UTC, to the nanosecond) and `st_mode`, file type bits included (33188 is a regular `0644` file, 16877 a `0755` directory). On the `Package.resolved` row, `os.Stat`'s at the analysis. Absent on a `missing` row. |
| `sha256` | ListInputFiles (S6b) | The file's SHA-256, hex, on a project regular file up to 128 MB read while it still had that size and mtime. Absent when unknown: any other class, a changed or unreadable file, the budget run out, or a `Package.resolved` written after the build's `finishedAt` or with no `finishedAt`. |
| `readers` | ListInputFiles (S6b) | How many of the plan's commands read the file, directly or through a directory tree, each once; always present, 0 only on the `Package.resolved` row, which no command reads. |
| `missing` | ListInputFiles (S6b) | True when the build looked for the file and did not find it (llbuild's `MissingInput`); the row has no stat. |
| `path` | NormalizePaths (S6b) | Its root by its virtual name; two rows that then name one file merge into the first by path, their `readers` summed. |

### Prior

| Field | Set by | Meaning |
|---|---|---|
| `status` | Run (S7) | What became of the prior build.db (see [Prior status](#prior-status)): `joined` (it passed `precedes()` and Classify diffed against it), `none` (none was given), `not-preceding` (`builddb.Snapshot.WithPrior` refused it), `unreadable` (`builddb.Read` failed on it), `timeout` (reading it, or Classify against it, ran out of time) or `unchanged` (build.db holds exactly its rows, `builddb.Unchanged`: the build did not reach llbuild, and the report is `build-db-unpaired`). Always present in a `prior`. |
| `detail` | Run (S7) | On `not-preceding`, `builddb.ErrNotPreceding`'s text and the check `precedes()` failed, such as `prior iteration 3 is not the one before build iteration 2`; on `unreadable` and `timeout`, the error. Absent on the other statuses. |
| `detail` | NormalizePaths (S7) | Its paths' roots by their virtual names. |

### Paths

After `NormalizePaths`, a path under one of the build's roots starts with
the root's virtual name instead (see [Paths](#paths-s6b) for where each
root comes from):

| Virtual name | Root |
|---|---|
| `/^src` | the project: the git root holding the project dir |
| `/^dd` | the DerivedData |
| `/^obj` | `PROJECT_TEMP_DIR`, when it sits outside the DerivedData |
| `/^home` | the user's home |
| `/^xcode` | an Xcode developer dir, `<name>.app/Contents/Developer` |

The narrowest root wins: a project inside home reads `/^src`, and a
DerivedData inside the project `/^dd`. It rewrites `build.title` and
`build.command`, every task's `key`, `inputs`, `outputs`, `args`,
`manifestKey` and `changeCauseKeys`, the `dependencies`, `rootCauseKeys`,
the `inputFiles` paths and `prior.detail`; `build.derivedDataPath` by the
other roots only. A path elsewhere, such as `/bin/sh` or `/usr/include`,
is kept.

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

### Example: the manifest join

`ReadReport` and `JoinManifest` on a Nuke 14.0.0 edit build (Xcode 27,
plan `958aa5a5aff23179544adb48b3bcdf1b`): the `Lint` script phase that ran,
one of the swift driver's compile rows, and the planned-only task that
writes the script, with the edge between them. Three of 112 tasks and one
of 101 dependencies:

```jsonc
{
  "build": {
    "title": "Building project Nuke with scheme Nuke",
    "startedAt": "2026-12-09T13:01:47.444188952Z",
    "finishedAt": "2026-12-09T13:01:52.83435595Z",
    "duration": 5390166997,
    "buildDescriptionHash": "958aa5a5aff23179544adb48b3bcdf1b"
  },
  "tasks": [
    {
      "key": "PhaseScriptExecution Lint <DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Script-0C06C96F22E47FD1000AA0A6.sh (in target 'Nuke' from project 'Nuke')",
      "target": "Nuke",
      "tool": "PhaseScriptExecution",
      "startedAt": "2026-12-09T13:01:48.351423025Z",
      "duration": 18553972,
      "planned": true,
      "ran": true,
      "inputs": [
        "<DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Script-0C06C96F22E47FD1000AA0A6.sh",
        // one more virtual node
        "<target-Nuke-3bebe025f6553e4f4763e06c2b1fbff0a44a791fbff50acbc3175a13e3689a81-SDKROOT:macosx27.0:SDK_VARIANT:macos-entry>"
      ],
      "outputs": [
        "<execute-shell-script-3bebe025f6553e4f4763e06c2b1fbff0b91be28adb6453f9384fb3adad92a575-target-Nuke-3bebe025f6553e4f4763e06c2b1fbff0a44a791fbff50acbc3175a13e3689a81-SDKROOT:macosx27.0:SDK_VARIANT:macos>"
      ],
      "args": ["/bin/sh", "-c", "<DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Script-0C06C96F22E47FD1000AA0A6.sh"],
      "priority": 2,
      "manifestKey": "P2:target-Nuke-3bebe025f6553e4f4763e06c2b1fbff0a44a791fbff50acbc3175a13e3689a81-SDKROOT:macosx27.0:SDK_VARIANT:macos:Debug:PhaseScriptExecution Lint <DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Script-0C06C96F22E47FD1000AA0A6.sh"
    },
    {
      // a swift sub-event: its driver's own row holds the file lists
      "key": "SwiftCompile normal arm64 /Users/<user>/Nuke/Sources/Nuke/Caching/DataCache.swift (in target 'Nuke' from project 'Nuke')",
      "target": "Nuke",
      "tool": "SwiftCompile",
      "startedAt": "2026-12-09T13:01:51.598763942Z",
      "duration": 421047,
      "planned": true,
      "ran": true,
      "manifestKey": "P0:target-Nuke-3bebe025f6553e4f4763e06c2b1fbff0a44a791fbff50acbc3175a13e3689a81-SDKROOT:macosx27.0:SDK_VARIANT:macos:Debug:SwiftDriver Compilation Nuke normal arm64 com.apple.xcode.tools.swift.compiler"
    },
    {
      // planned-only: no startedAt, duration or ran
      "key": "WriteAuxiliaryFile <DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Script-0C06C96F22E47FD1000AA0A6.sh (in target 'Nuke')",
      "target": "Nuke",
      "tool": "WriteAuxiliaryFile",
      "planned": true,
      "inputs": ["<target-Nuke-3bebe025f6553e4f4763e06c2b1fbff0a44a791fbff50acbc3175a13e3689a81-SDKROOT:macosx27.0:SDK_VARIANT:macos-immediate>"],
      "outputs": ["<DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Script-0C06C96F22E47FD1000AA0A6.sh"],
      "priority": 2,
      "manifestKey": "P2:target-Nuke-3bebe025f6553e4f4763e06c2b1fbff0a44a791fbff50acbc3175a13e3689a81-SDKROOT:macosx27.0:SDK_VARIANT:macos:Debug:WriteAuxiliaryFile <DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Script-0C06C96F22E47FD1000AA0A6.sh"
    }
  ],
  "dependencies": [
    {
      "from": "WriteAuxiliaryFile <DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Script-0C06C96F22E47FD1000AA0A6.sh (in target 'Nuke')",
      "to": "PhaseScriptExecution Lint <DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Script-0C06C96F22E47FD1000AA0A6.sh (in target 'Nuke' from project 'Nuke')"
    }
  ]
}
```

### Example: build.db classification

`Classify` on the same Nuke edit build, against the build.db it left
(`info.iteration` 2): of the 96 tasks with a manifest key, 31 are
`ran-this-build` and 65 `skipped-up-to-date`. The arm64 link, which ran,
and the arm64 compile of `Nuke_vers.c`, which llbuild reused from the first
build:

```jsonc
{
  "tasks": [
    {
      "key": "Ld <DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Objects-normal/arm64/Binary/Nuke normal arm64 (in target 'Nuke' from project 'Nuke')",
      "target": "Nuke",
      "tool": "Ld",
      "startedAt": "2026-12-09T13:01:51.624428987Z",
      "duration": 252382993,
      "planned": true,
      "ran": true,
      // inputs, outputs and args left out
      "priority": 2,
      "manifestKey": "P2:target-Nuke-3bebe025f6553e4f4763e06c2b1fbff0a44a791fbff50acbc3175a13e3689a81-SDKROOT:macosx27.0:SDK_VARIANT:macos:Debug:Ld <DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Objects-normal/arm64/Binary/Nuke normal arm64",
      "executionReason": "ran-this-build",
      "iteration": 2,
      "signature": "b7f48262e4cf36fd"
    },
    {
      // planned-only: llbuild didn't rerun it, so the log has no section
      "key": "CompileC <DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Objects-normal/arm64/Nuke_vers.o <DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/DerivedSources/Nuke_vers.c normal arm64 c com.apple.compilers.llvm.clang.1_0.compiler (in target 'Nuke')",
      "target": "Nuke",
      "tool": "CompileC",
      "planned": true,
      // inputs and outputs left out
      "priority": 1,
      "manifestKey": "P1:target-Nuke-3bebe025f6553e4f4763e06c2b1fbff0a44a791fbff50acbc3175a13e3689a81-SDKROOT:macosx27.0:SDK_VARIANT:macos:Debug:CompileC <DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Objects-normal/arm64/Nuke_vers.o <DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/DerivedSources/Nuke_vers.c normal arm64 c com.apple.compilers.llvm.clang.1_0.compiler",
      "executionReason": "skipped-up-to-date",
      "iteration": 1,
      "signature": "6ad6e1c9bd9dd66c"
    }
  ]
}
```

### Example: attribution

`Classify` attributes the same Nuke edit build's reruns. The edit to
`DataCache.swift` reran the arm64 swift driver with no changed command
upstream, so it is a root cause; the arm64 link read the objects it
rewrote; the universal binary read both links, so its count of 4 is the two
links and, through them, the two drivers, while its keys name only the
nearest two:

```jsonc
{
  "tasks": [
    {
      "key": "SwiftDriver\\ Compilation Nuke normal arm64 com.apple.xcode.tools.swift.compiler (in target 'Nuke' from project 'Nuke')",
      "target": "Nuke",
      "tool": "SwiftDriver",
      // times and file lists left out
      "planned": true,
      "ran": true,
      "manifestKey": "P0:target-Nuke-3bebe025f6553e4f4763e06c2b1fbff0a44a791fbff50acbc3175a13e3689a81-SDKROOT:macosx27.0:SDK_VARIANT:macos:Debug:SwiftDriver Compilation Nuke normal arm64 com.apple.xcode.tools.swift.compiler",
      "executionReason": "ran-this-build",
      "iteration": 2,
      "signature": "a5afd54da0d6e2bb",
      "rootCause": true
    },
    {
      "key": "Ld <DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Objects-normal/arm64/Binary/Nuke normal arm64 (in target 'Nuke' from project 'Nuke')",
      // the fields of the classification example above, then:
      "upstreamChangedCount": 1,
      "changeCauseKeys": [
        "SwiftDriver\\ Compilation Nuke normal arm64 com.apple.xcode.tools.swift.compiler (in target 'Nuke' from project 'Nuke')"
      ]
    },
    {
      "key": "CreateUniversalBinary <DerivedData>/Build/Products/Debug/Nuke.framework/Versions/A/Nuke normal arm64\\ x86_64 (in target 'Nuke' from project 'Nuke')",
      "target": "Nuke",
      "tool": "CreateUniversalBinary",
      // times, file lists and args left out
      "planned": true,
      "ran": true,
      "priority": 2,
      "manifestKey": "P2:target-Nuke-3bebe025f6553e4f4763e06c2b1fbff0a44a791fbff50acbc3175a13e3689a81-SDKROOT:macosx27.0:SDK_VARIANT:macos:Debug:CreateUniversalBinary <DerivedData>/Build/Products/Debug/Nuke.framework/Versions/A/Nuke normal arm64 x86_64",
      "executionReason": "ran-this-build",
      "iteration": 2,
      "signature": "f75089a4a9b909dc",
      "upstreamChangedCount": 4,
      "changeCauseKeys": [
        "Ld <DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Objects-normal/arm64/Binary/Nuke normal arm64 (in target 'Nuke' from project 'Nuke')",
        "Ld <DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Objects-normal/x86_64/Binary/Nuke normal x86_64 (in target 'Nuke' from project 'Nuke')"
      ]
    }
  ],
  "rootCauseKeys": [
    "ClangStatCache /Applications/Xcode-27.0.0.app/Contents/Developer/Toolchains/XcodeDefault.xctoolchain/usr/bin/clang-stat-cache /Applications/Xcode-27.0.0.app/Contents/Developer/Platforms/MacOSX.platform/Developer/SDKs/MacOSX27.0.sdk <DerivedData>/SDKStatCaches.noindex/macosx27.0-26A425-e829b21a6f8c9b70876ba0858053c04489db99fe7804849a4777d653a8cfc1be.sdkstatcache",
    "PhaseScriptExecution Lint <DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Script-0C06C96F22E47FD1000AA0A6.sh (in target 'Nuke' from project 'Nuke')",
    "ProcessInfoPlistFile <DerivedData>/Build/Products/Debug/Nuke.framework/Versions/A/Resources/Info.plist <DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/empty-Nuke.plist (in target 'Nuke' from project 'Nuke')",
    "SwiftDriver\\ Compilation Nuke normal arm64 com.apple.xcode.tools.swift.compiler (in target 'Nuke' from project 'Nuke')",
    "SwiftDriver\\ Compilation Nuke normal x86_64 com.apple.xcode.tools.swift.compiler (in target 'Nuke' from project 'Nuke')",
    "SwiftDriver\\ Compilation\\ Requirements Nuke normal arm64 com.apple.xcode.tools.swift.compiler (in target 'Nuke' from project 'Nuke')",
    "SwiftDriver\\ Compilation\\ Requirements Nuke normal x86_64 com.apple.xcode.tools.swift.compiler (in target 'Nuke' from project 'Nuke')"
  ]
}
```

`rootCause` is per task, `rootCauseKeys` per command: the drivers'
sub-events (their compile, emit-module, job-discovery and planning rows)
carry their driver's `rootCause`, so 21 of the build's 31 attributed tasks
are root causes, under 7 keys. The keys are Task keys, so they keep the
log's `\ ` escapes, as the drivers' and `CreateUniversalBinary`'s do.

### Example: the prior diff

`Classify` on the same Nuke edit build with its prior attached: the
build.db as the build found it (`info.iteration` 1), which
`builddb.Snapshot.WithPrior` takes, as it precedes the build. Of the 31
tasks that ran, 27 (13 rules) have `valueChanged`, each with its value
hashes; the Lint phase, `ProcessInfoPlistFile`, `GenerateTAPI` and
`CodeSign` reran and reproduced their values. One task has
`signatureChanged`, and none is `new-task`. The arm64 link rewrote its
binary, so its value, the binary's stats, changed; `ProcessInfoPlistFile`
reran because the build's new plan changed its signature, with no changed
input, so it is also a root cause:

```jsonc
{
  "tasks": [
    {
      "key": "Ld <DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Objects-normal/arm64/Binary/Nuke normal arm64 (in target 'Nuke' from project 'Nuke')",
      // the fields of the attribution example above, then:
      "valueChanged": true,
      "priorValueHash": "db5d4247e3032217",
      "currentValueHash": "ec4dd8006ec466e8"
    },
    {
      "key": "ProcessInfoPlistFile <DerivedData>/Build/Products/Debug/Nuke.framework/Versions/A/Resources/Info.plist <DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/empty-Nuke.plist (in target 'Nuke' from project 'Nuke')",
      "target": "Nuke",
      "tool": "ProcessInfoPlistFile",
      // times and file lists left out
      "planned": true,
      "ran": true,
      "manifestKey": "P0:target-Nuke-3bebe025f6553e4f4763e06c2b1fbff0a44a791fbff50acbc3175a13e3689a81-SDKROOT:macosx27.0:SDK_VARIANT:macos:Debug:ProcessInfoPlistFile <DerivedData>/Build/Products/Debug/Nuke.framework/Versions/A/Resources/Info.plist <DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/empty-Nuke.plist",
      "executionReason": "ran-this-build",
      "iteration": 2,
      "signature": "881e5f4587baebd4",
      "rootCause": true,
      "signatureChanged": true,
      "priorSignature": "707992f324817bce"
    }
  ]
}
```

### Example: input files and normalized paths

`PlanRoots`, `ListInputFiles` and `NormalizePaths` on the same Nuke edit
build. The host gave home, `/Users/<user>`, and the DerivedData,
`/Users/<user>/dd/nuke`; `PlanRoots` took the project, `/Users/<user>/Nuke`,
from the plan's `build-request.json` (`containerPath`
`/Users/<user>/Nuke/Nuke.xcodeproj`). The table has 106 rows, all project
files: 96 regular files and the 10 directories of the `Nuke.docc`
catalog, which `CodeSign` reads as a tree. None is missing, and Nuke's
project pins no packages, so there is no `Package.resolved` row. The
normalized report keeps no `/Users/` path: 1,122 of its paths are under
`/^dd`, 517 under `/^src` and 44 under `/^xcode`. The `Lint` task of the
manifest-join example, its root cause keys, and two of the 106 rows:

```jsonc
{
  "tasks": [
    {
      "key": "PhaseScriptExecution Lint /^dd/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Script-0C06C96F22E47FD1000AA0A6.sh (in target 'Nuke' from project 'Nuke')",
      // target, tool, times, planned, ran, outputs and the classification left out
      "inputs": [
        "/^dd/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Script-0C06C96F22E47FD1000AA0A6.sh"
        // two virtual nodes
      ],
      "args": ["/bin/sh", "-c", "/^dd/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Script-0C06C96F22E47FD1000AA0A6.sh"],
      "manifestKey": "P2:target-Nuke-3bebe025f6553e4f4763e06c2b1fbff0a44a791fbff50acbc3175a13e3689a81-SDKROOT:macosx27.0:SDK_VARIANT:macos:Debug:PhaseScriptExecution Lint /^dd/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Script-0C06C96F22E47FD1000AA0A6.sh"
    }
  ],
  "rootCauseKeys": [
    "ClangStatCache /^xcode/Toolchains/XcodeDefault.xctoolchain/usr/bin/clang-stat-cache /^xcode/Platforms/MacOSX.platform/Developer/SDKs/MacOSX27.0.sdk /^dd/SDKStatCaches.noindex/macosx27.0-26A425-e829b21a6f8c9b70876ba0858053c04489db99fe7804849a4777d653a8cfc1be.sdkstatcache",
    "PhaseScriptExecution Lint /^dd/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Script-0C06C96F22E47FD1000AA0A6.sh (in target 'Nuke' from project 'Nuke')"
    // five more, as in the attribution example
  ],
  "inputFiles": [
    { "path": "/^src/Documentation/Nuke.docc", "size": 256, "modTime": "2026-12-09T12:58:41.915426806Z", "mode": 16877, "readers": 1 },
    // …
    { "path": "/^src/Sources/Nuke/Caching/DataCache.swift", "size": 31810, "modTime": "2026-12-09T13:01:45.969717276Z", "mode": 33188, "readers": 6 }
    // …
  ]
}
```

No row has a `sha256` here: the analysis ran on a copy of the build's
DerivedData away from the build machine, where the checkout is not, so
there was no project file to read. On the build machine, `DataCache.swift`,
still at this size and mtime, would carry its hash. Its `readers` are the
five commands that declare it (both arches' `SwiftDriver Compilation` and
`SwiftDriver Compilation Requirements`, and `ExtractAppIntentsMetadata`)
and `CodeSign`, which reads each source as a tree (`DataCache.swift/`). In
the prior build.db the file's row had the same size and the checkout's
mtime, `12:58:41.926752392`: the edit swapped `1800` for `3600`, so only
the mtime, and the hash, tell the two builds' files apart.

### Example: Run and the upload envelope

`Run` on the same Nuke edit build, with `Roots` home `/Users/<user>` and
project `/Users/<user>/Nuke`, the prior build.db as `PriorBuildDB`,
`Scheme` `Nuke`, `Command` `build` and a minute's deadline; no DerivedData
was given, so Run read the one the log sits in. It read a copy of the
build's DerivedData that kept its mtimes: build.db, written at 13:01:52Z,
pairs with the log's 13:01:47.444 to 13:01:52.834Z. As the copy, not
`/Users/<user>/dd/nuke`, was the DerivedData root, the build's DerivedData
paths came out as `/^home/dd/nuke`; below they read `/^dd`, and
`derivedDataPath` `/^home/dd/nuke`, as Run gives them on the build
machine. Every stage joined, so there is no `partial` or `unjoined` and no
warning, and the prior is `joined`. The 112 tasks, 101 dependencies, 7
root cause keys and 106 input files are those of the examples above; one
of each, in the envelope S9 uploads:

```jsonc
{
  "schemaVersion": 1,
  "report": {
    "prior": { "status": "joined" },
    "build": {
      "title": "Building project Nuke with scheme Nuke",
      "scheme": "Nuke",
      "command": "build",
      "startedAt": "2026-12-09T13:01:47.444188952Z",
      "finishedAt": "2026-12-09T13:01:52.83435595Z",
      "duration": 5390166997,
      "buildDescriptionHash": "958aa5a5aff23179544adb48b3bcdf1b",
      "planHash": "958aa5a5aff23179544adb48b3bcdf1b",
      "derivedDataPath": "/^home/dd/nuke"
    },
    "tasks": [
      {
        "key": "Ld /^dd/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Objects-normal/arm64/Binary/Nuke normal arm64 (in target 'Nuke' from project 'Nuke')",
        "target": "Nuke",
        "tool": "Ld",
        "startedAt": "2026-12-09T13:01:51.624428987Z",
        "duration": 252382993,
        "planned": true,
        "ran": true,
        "inputs": ["/^dd/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Objects-normal/arm64/Nuke_vers.o" /* 73 more */],
        "outputs": ["/^dd/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Objects-normal/arm64/Binary/Nuke" /* 2 more */],
        "args": ["/^xcode/Toolchains/XcodeDefault.xctoolchain/usr/bin/clang" /* 58 more */],
        "priority": 2,
        "manifestKey": "P2:target-Nuke-3bebe025f6553e4f4763e06c2b1fbff0a44a791fbff50acbc3175a13e3689a81-SDKROOT:macosx27.0:SDK_VARIANT:macos:Debug:Ld /^dd/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Objects-normal/arm64/Binary/Nuke normal arm64",
        "executionReason": "ran-this-build",
        "iteration": 2,
        "signature": "b7f48262e4cf36fd",
        "upstreamChangedCount": 1,
        "changeCauseKeys": ["SwiftDriver\\ Compilation Nuke normal arm64 com.apple.xcode.tools.swift.compiler (in target 'Nuke' from project 'Nuke')"],
        "valueChanged": true,
        "priorValueHash": "db5d4247e3032217",
        "currentValueHash": "ec4dd8006ec466e8"
      }
      // 111 more
    ],
    "dependencies": [
      {
        "from": "SwiftDriver\\ Compilation Nuke normal arm64 com.apple.xcode.tools.swift.compiler (in target 'Nuke' from project 'Nuke')",
        "to": "Ld /^dd/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Objects-normal/arm64/Binary/Nuke normal arm64 (in target 'Nuke' from project 'Nuke')"
      }
      // 100 more
    ],
    "rootCauseKeys": [
      "PhaseScriptExecution Lint /^dd/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Script-0C06C96F22E47FD1000AA0A6.sh (in target 'Nuke' from project 'Nuke')"
      // 6 more
    ],
    "inputFiles": [
      { "path": "/^src/Sources/Nuke/Caching/DataCache.swift", "size": 31810, "modTime": "2026-12-09T13:01:45.969717276Z", "mode": 33188, "readers": 6 }
      // 105 more
    ]
  }
}
```

Without `PriorBuildDB` the report is the same but for `"prior": {"status":
"none"}` and the prior diff's fields: no task has `priorValueHash`,
`currentValueHash`, `signatureChanged` or `priorSignature`.

### Example: a partial report

`Run` on the clean build before it in the same DerivedData
(12:59:23.548 to 12:59:33.986Z, plan `4b5cdd7d0e30deeb4e0da43f7f45474d`),
with the same options. The log names its own plan, which is still there,
so the manifest joins: 248 of the log's 394 tasks are `planned`, with 101
dependencies. build.db is the edit build's, written at 13:01:52Z, past this
build's `finishedAt` and the 1 s slack, so Run classifies nothing and lists
no input files. It reads no prior either, so with or without one the
report is the same, with no `prior`:

```jsonc
{
  "schemaVersion": 1,
  "report": {
    "partial": "newer-build-data",
    "unjoined": ["build.db", "inputFiles"],
    "build": {
      "title": "Building project Nuke with scheme Nuke",
      "scheme": "Nuke",
      "command": "build",
      "startedAt": "2026-12-09T12:59:23.548329949Z",
      "finishedAt": "2026-12-09T12:59:33.985543966Z",
      "duration": 10437214016,
      "buildDescriptionHash": "4b5cdd7d0e30deeb4e0da43f7f45474d",
      "planHash": "4b5cdd7d0e30deeb4e0da43f7f45474d",
      "derivedDataPath": "/^home/dd/nuke"
    },
    "tasks": [
      {
        "key": "Ld /^dd/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Objects-normal/arm64/Binary/Nuke normal arm64 (in target 'Nuke' from project 'Nuke')",
        "startedAt": "2026-12-09T12:59:33.60345304Z",
        "duration": 189059019
        // target, tool, planned, ran, file lists, priority and manifestKey as
        // above; no executionReason or any field after it
      }
      // 393 more
    ],
    "dependencies": [ /* 101 */ ]
  }
}
```

Its one warning, for the host's log and not uploaded: `build.db was written
at 2026-12-09T13:01:52Z, after the build finished at
2026-12-09T12:59:33.985543966Z`.

The prior copies (S8) are not part of the Report: `prior` only says what
became of the one a host gave Run (see [Pre-build capture](#pre-build-capture)).

### Source records

What each reader returns, and the Report fields it feeds.

| Reader | Record | Feeds |
|---|---|---|
| `activitylog` | `Build` | `build`: `DescriptionHash` → `buildDescriptionHash`, the other fields by name. |
| `activitylog` | `Command` | One `Task`: `Signature` → `key`, with `target` and `tool` read off it; `StartedAt` → `startedAt`; `Duration` → `duration`; `ran` is true. |
| `buildplan` | `Command`, keyed by its manifest key in `Manifest.Commands` | The joined Task, or a planned-only one: the key → `manifestKey`, with `priority` and, on a planned-only task, `target` read off it (`buildplan.ParseKey`); `Inputs`, `Outputs`, `Args` by name; `Description` is the join key, and a planned-only task's `key` and `tool`. `Tool` (llbuild's label) feeds no field. Each pair of commands where one inputs a path the other outputs → one `Dependency`, however many paths link them; a directory-tree input `p/` links the producers of `p` and of every output under `p/`. |
| `builddb` | `Snapshot` | `Iteration` (`info.iteration`) is what each matched rule's `Iteration` is compared with for `executionReason`; `Rules` holds the `RuleResult`s. `Deps` is the graph attribution walks (S5); `ClientVersion` feeds no field. `Prior` returns the prior's `Rules` once `WithPrior` attached them; a ran rule missing there → `new-task` (S6). |
| `builddb` | `RuleResult`, keyed by its raw rule key in `Snapshot.Rules` | The Task whose `builddb.CommandKey(manifestKey)` is that key: `Iteration` → `iteration` and, with `ran`, `executionReason`; `Signature` → `signature`, as hex. A `ComputedAt` of `info.iteration` marks the rule changed for attribution, whatever its kind (S5), and sets `valueChanged` (S6). `Value`'s kind byte → `skipped-failed-input` or `skipped-not-started` (`builddb.IsPropagatedFailure`, `builddb.IsSkippedCommand`); against the prior's row for the key, `Value` → `priorValueHash` / `currentValueHash` and `Signature` → `signatureChanged` / `priorSignature` (S6). `BuiltAtStart` feeds no field. A Task with a `manifestKey` but no rule is `never-built`. |
| `builddb` | `FileInfo`, decoded (`builddb.DecodeFileInfo`) from the `Value` of an input file node's `RuleResult` | One `InputFile`: the node key (`builddb.NodePath`) → `path`; `Mode`, `Size`, `ModTime` by name. A `MissingInput` value (`builddb.IsMissingInput`) → a `missing` row instead. `readers` counts the plan's commands whose `Snapshot.Deps` reach the node, directly or through a tree (S6b). |
| `buildplan` | `Container`, the `containerPath` of the plan's `build-request.json` | The project root `PlanRoots` takes when the host gives none, and the `Package.resolved` row's `path` (S6b). |
| `filehash` | `HashAll`'s sums, one per `Want` (a project row's `path`, `size`, `modTime`) | `sha256`; an empty sum leaves it out (S6b). |
| `buildplan` | The manifest path `ManifestFor` (the plan the log names) or `Locate` (the newest) returns | `build.planHash`, the name of the `<hash>.xcbuilddata` dir holding it. A stand-in's dir mtime is paired with the log's build times like build.db's: more than 1 s after `finishedAt` → `partial` `newer-build-data`, more than 1 s before `startedAt` → `build-plan-missing` (S7). |
| `builddb` | `WrittenAt`'s two times: build.db's mtime and a non-empty `-wal`'s | No field: Run pairs build.db with the log by them. Either more than 1 s after the log's `finishedAt` → `partial` `newer-build-data`; build.db's more than 1 s before its `startedAt` → `build-db-unpaired` (S7). |
| `builddb` | `Unchanged`, the prior's rows against build.db's | `prior.status` `unchanged` and `partial` `build-db-unpaired` (S7). |

The `Command` behind the `Ld` task above:

```go
activitylog.Command{
	Signature: "Ld /Users/<user>/Library/Developer/Xcode/DerivedData/CasProbe-<hash>/Build/Products/Debug-iphonesimulator/CasProbe.app/CasProbe normal (in target 'CasProbe' from project 'CasProbe')",
	StartedAt: time.Date(2026, 10, 1, 7, 52, 40, 311517953, time.UTC),
	Duration:  21604061 * time.Nanosecond,
}
```

The manifest command behind the Nuke `Lint` task, keyed
`P2:target-Nuke-3bebe025f6553e4f4763e06c2b1fbff0a44a791fbff50acbc3175a13e3689a81-SDKROOT:macosx27.0:SDK_VARIANT:macos:Debug:PhaseScriptExecution Lint <DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Script-0C06C96F22E47FD1000AA0A6.sh`
(its `env`, which `buildplan` doesn't read, left out):

```go
buildplan.Command{
	Tool:        "shell",
	Description: "PhaseScriptExecution Lint <DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Script-0C06C96F22E47FD1000AA0A6.sh",
	Inputs: []string{
		"<DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Script-0C06C96F22E47FD1000AA0A6.sh",
		"<target-Nuke-3bebe025f6553e4f4763e06c2b1fbff0a44a791fbff50acbc3175a13e3689a81-SDKROOT:macosx27.0:SDK_VARIANT:macos-ModuleVerifierTaskProducer>",
		"<target-Nuke-3bebe025f6553e4f4763e06c2b1fbff0a44a791fbff50acbc3175a13e3689a81-SDKROOT:macosx27.0:SDK_VARIANT:macos-entry>",
	},
	Outputs: []string{
		"<execute-shell-script-3bebe025f6553e4f4763e06c2b1fbff0b91be28adb6453f9384fb3adad92a575-target-Nuke-3bebe025f6553e4f4763e06c2b1fbff0a44a791fbff50acbc3175a13e3689a81-SDKROOT:macosx27.0:SDK_VARIANT:macos>",
	},
	Args: []string{"/bin/sh", "-c", "<DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Script-0C06C96F22E47FD1000AA0A6.sh"},
}
```

The build.db row behind the Nuke `Ld` task, `key_names` id 1586 (the key is
`C` + the task's `manifestKey`):

| key_id | built_at | computed_at | signature | start | end | value | dependencies |
|---|---|---|---|---|---|---|---|
| 1586 | 2 | 2 | -5191381109194148099 | 477.853439875 | 478.107745666 | 245 bytes | 349 slots |

`builddb.Read` keeps 210 of its 349 dependency slots in `Snapshot.Deps`,
each untagged dependency once, and returns the row as:

```go
builddb.RuleResult{
	Key:          "CP2:target-Nuke-3bebe025f6553e4f4763e06c2b1fbff0a44a791fbff50acbc3175a13e3689a81-SDKROOT:macosx27.0:SDK_VARIANT:macos:Debug:Ld <DerivedData>/Build/Intermediates.noindex/Nuke.build/Debug/Nuke.build/Objects-normal/arm64/Binary/Nuke normal arm64",
	Iteration:    2,
	ComputedAt:   2,
	BuiltAtStart: 477.853439875,
	Signature:    []byte{0xb7, 0xf4, 0x82, 0x62, 0xe4, 0xcf, 0x36, 0xfd},
	Value:        []byte{0x0a, 0x03, 0x00, 0x00, 0x00 /* … */}, // 245 bytes
}
```

The prior's row for the key has the same signature and a value of the same
kind (`0x0a`, `SuccessfulCommand`) and length, built and changed at
iteration 1; `valueChanged` comes from `ComputedAt`, the hashes from the two
`Value`s. The `ProcessInfoPlistFile` rows, `key_names` id 496, in the prior
and in the build.db the build left:

| build.db | built_at | computed_at | signature | value |
|---|---|---|---|---|
| prior (`info.iteration` 1) | 1 | 1 | 8104670577417092046 | 85 bytes |
| the build's (`info.iteration` 2) | 2 | 1 | -8638362283015476268 | 85 bytes |

llbuild reran it (`built_at` 2) and its value came out the same
(`computed_at` stays 1), so no `valueChanged`; the signatures differ, so
`signatureChanged`, with `priorSignature` the prior's 8 big-endian bytes,
`707992f324817bce`.

The build.db row behind the Nuke `DataCache.swift` input file, `key_names`
id 71 (the key is `N` + the file's path):

| key_id | built_at | computed_at | value | dependencies |
|---|---|---|---|---|
| 71 | 2 | 2 | 85 bytes | none |

`builddb.DecodeFileInfo` reads its value as:

```go
builddb.FileInfo{
	Mode:    0o100644,
	Size:    31810,
	ModTime: time.Date(2026, 12, 9, 13, 1, 45, 969717276, time.UTC),
}
```

## Execution reasons — how we classify

S4 classifies each task with a `ManifestKey` from its Command rule in the
build.db the log's own build left, read before a later build changes it:

| Condition | Reason |
|---|---|
| No `rule_results` row for the task's `C`-prefixed manifest key: llbuild never finished the command in this DerivedData | `never-built` |
| Rule's `built_at` == `info.iteration` AND the activity log has a section (`Ran == true`) | `ran-this-build` |
| Rule's `built_at` == `info.iteration` AND no log section joined the task | `ran-unlogged` |
| Rule's `built_at` == `info.iteration` AND the activity log has a section AND the joined prior build.db has no row for the key; overrides `ran-this-build` (S6) | `new-task` |
| Rule's `built_at` == `info.iteration` AND its value's kind is `PropagatedFailureCommand`; overrides the three above (S6) | `skipped-failed-input` |
| Rule's `built_at` == `info.iteration` AND its value's kind is `SkippedCommand`; overrides the same three (S6) | `skipped-not-started` |
| 0 < Rule's `built_at` < `info.iteration` AND no log section | `skipped-up-to-date` |
| Anything else: `info.iteration` or `built_at` zero, `built_at` > `info.iteration`, or older with a section | `unclassified` |

`ran-unlogged` is a task llbuild ran this build that no activity-log
section joined: Xcode logs no section for some tasks
(`LinkAssetCatalogSignature` on Kickstarter), or the join missed. llbuild
persists no re-evaluation, so a row at the current iteration means the
task ran, unless its value's kind says llbuild did not run the command:
`skipped-failed-input` and `skipped-not-started` below.

A matched row under `info.iteration` 0 is `unclassified`: llbuild commits
a build's rows with its iteration, which starts at 1.

`new-task` is llbuild's own "never built" rerun reason: a rule with no row
runs without its inputs being checked. It needs a log section, so a rule
new since the prior that llbuild ran unlogged stays `ran-unlogged`; either
way it is a root cause with no causes (below).

`skipped-failed-input` is a task llbuild did not run because an input
failed or is missing: it skipped the command without starting it, yet
wrote its row at the build's iteration with the value
`PropagatedFailureCommand` (`ExternalCommand.cpp`). The log has a section
for it only when an input is missing: swift-build logs the missing-input
error as the task's (`BuildOperation.swift`). It has no `valueChanged`,
is no root cause and is not attributed. Nothing that ran names it as a
cause: llbuild skips every command that reads such a command's output.
On a Nuke build that continued past a Swift error, llbuild skipped 17
Commands, 8 with a task (the `Ld`s, `CreateUniversalBinary`,
`GenerateTAPI`, …), and none of the 22 that ran reached one through
changed inputs. A failed build that stops at its first error mostly
writes no such row (Known limitations).

`skipped-not-started` is a task swift-build declined to start: llbuild
asks it before starting each command (`shouldCommandStart`), and on a no
completes the command unrun with the value `SkippedCommand`
(`BuildSystem.cpp`), for which swift-build logs no section
(`BuildOperation.swift`). It declines, among others, an asset catalog's
unthinned variant outside XOJIT previews (`AssetCatalogCompiler.swift`), a
target a `skipDependencies` build leaves out, and a macro or plugin target
the user has not approved. llbuild reruns a rule whose value is no success, so its
row carries every build's iteration. Like `skipped-failed-input`, it has
no `valueChanged`, is no root cause and is not attributed. Kickstarter's
build.db has 8, its `CompileAssetCatalogVariant unthinned` Commands.
Unlike a failed input, a skipped one does not stop its readers: llbuild
ran each `LinkAssetCatalog` that reads a skipped variant
(`ExternalCommand.cpp`). Its readers can still name it as a cause: when
its value turns into the skip (the first ⌘B after a preview ran the
variant, or a variant new this build), its output nodes change with it,
llbuild reruns each `LinkAssetCatalog`, and S5 attributes that rerun to
the variant, which itself has no `valueChanged`.

**Upstream attribution (S5):** llbuild reruns a rule when an input's
`computed_at` is past the rule's `built_at`, and `computed_at` moves only
when the input's value changes. So for each task whose rule ran this build
(`ran-this-build` or `ran-unlogged`), Classify walks the current build.db's
dependencies (`builddb.Snapshot.Deps`) through the inputs whose value
changed this build (`computed_at` == `info.iteration`), of any rule kind
(file nodes, directory listings, …), and stops at each Command
(`builddb.IsCommandKey`) it reaches:

- `Task.ChangeCauseKeys`: the Task.Keys of the tasks that represent those
  nearest changed Commands, sorted; at most 10, with
  `changeCauseKeysTruncated` set when the list was cut there. A Command no
  task represents (a description-less Gate, a stale-file removal) is
  walked through to the nearest changed Commands beyond it; one with no
  changed Command upstream (or, when the walk reaches only a cycle of such
  Commands, the nearest) is named by its manifest key. So, on a report
  joined in the same process, a non-zero `upstreamChangedCount` always
  comes with a named cause.
- `Task.UpstreamChangedCount`: every Command whose change reached the task
  that way, transitively, each once.
- `Task.RootCause`: there is no such Command, so the rerun started at the
  task: an edited source file it reads, a changed command line, a missing
  output, or a task that runs every build. With a prior (S6), a rule the
  prior has no row for that llbuild ran, `new-task` or `ran-unlogged`, is
  a root cause with no `changeCauseKeys` or `upstreamChangedCount`
  instead, as llbuild ran it because it had never built it; its downstream
  tasks still name it as a cause. Without a prior it can't be told from a
  rerun and is attributed.
- `Report.RootCauseKeys`: the Task.Keys that represent the root causes'
  Commands, sorted, each once; a swift driver's sub-events share their
  driver's. A root no task represents is listed by its manifest key once
  a task's walk names it, even past the cut at 10 that leaves it out of
  that task's `changeCauseKeys`.

None of these is set on a build.db's first build (`info.iteration` 1): on
a clean build the causes would only be the graph.

A rerun that kept its value causes nothing downstream: on Nuke's edit
build the Gates, the stale-file removals and the always-run Lint script
phase rerun without changing, so none counts as a cause. A task that
reruns with no changed input is still a root cause, whether or not its
own value changed: the captured no-op Nuke build's roots are
`ClangStatCache`, which has no inputs, the Lint phase, and
`ProcessInfoPlistFile`, whose signature changed. Which source file
changed, and how, is for S6b's per-build file table, compared server-side.

`ClangStatCache` never takes the blame for an edit. On a real C edit build
(a Swift package with a C target, Xcode 27.0) it reruns and its value
changes on every build, a 2-byte rewrite of the `.sdkstatcache` header even
on a no-op, but compiles read its virtual `<ClangStatCache …>` node, whose
`computed_at` stays put, so no walk reaches it: on a `.c` edit `CompileC`'s
cause is `ScanDependencies` and `Ld`'s is `CompileC`, and `ClangStatCache`
only appears in `rootCauseKeys`.

### `valueChanged` (S6)

`Task.valueChanged` marks a task whose rule ran this build and changed its
value, a successful Command's outputs' stats: the rule's `computed_at` ==
`info.iteration`. llbuild moves `computed_at` only when the value it
computed differs from the one it had (`BuildEngine.cpp`), so this is its
own record of the change S5 attributes through (except a skipped
command's, below), and needs no prior. It
does not change the execution reason. A failed or cancelled Command has it
too when its last value was a success; its value then records the
failure, not its outputs.

- It is not set on a build.db's first build (`info.iteration` 1), as S5
  attributes nothing there: every rule gets its first value, so it would
  mark every task that ran.
- A rule new since the previous build has it: its first value differs
  from the empty one llbuild had. With a prior it is also a root cause
  with no causes (below), and has no value hashes.
- llbuild moves `computed_at` with the value unchanged only through
  `forceChange`, which it uses only for a command missing from the
  manifest; no task represents one.
- A `skipped-failed-input` or `skipped-not-started` task never has it:
  its value only records the skip. A `skipped-not-started` command's
  outputs still change when it turns into the skip, so its readers can
  name it as a cause.

On the Nuke pairs below it equals the value diff against the prior: 0
mismatches on the 147 rules rerun with a prior row, and the 44 new rules
(custom-task rules no task represents) all had `computed_at` at the build's
iteration.

### The prior diff (S6)

The prior is the build.db as the build found it: the pre-build capture,
or the copy kept from the previous build. The caller reads it with
`builddb.Read` and attaches it with `builddb.Snapshot.WithPrior`, which
checks `precedes()`:

- the prior's `info.iteration` is the build's minus one: llbuild commits
  one iteration per build, a cancelled one included;
- every row the build did not rerun (`built_at` < `info.iteration`) is in
  the prior with the same `built_at`, `computed_at`, signature and value:
  llbuild leaves those rows alone.

The row check matters only once the iterations line up: it rejects another
build.db at that iteration, such as a sibling build's (two builds that each
continued the same build.db), when this build kept a row either one's last
build wrote; a sibling whose differing rows this build all reran passes.
A build that kept no row fails it, as any build.db at that iteration
would pass. After Clean Build Folder the iteration restarts, so the
iteration check rejects the old prior.

When either fails, `WithPrior` returns the snapshot without a prior and a
`builddb.ErrNotPreceding` naming the failed check: the two iterations, or
how many kept rows differ. Classify, which reads the prior back with
`Snapshot.Prior`, then diffs nothing, and the report's prior status is
`not-preceding`. A build that never reached llbuild fails the iteration
check too: its prior has build.db's own iteration and every row, as no
build wrote it. Run tells that apart first and reports it as `unchanged`
(see [Prior status](#prior-status)).

On Nuke: a prior one build back is taken; two builds back fails the
iteration check; a sibling build's fails the row check, on 97 of 1,444
kept rows.

With a prior, Classify compares each task's Command rule with the prior's
row (`priordiff.go`), except on a build.db's first build:

- `priorValueHash` / `currentValueHash`: on a `valueChanged` task whose
  rule the prior has a row for, the first 8 bytes of each value's SHA-256,
  hex.
- `signatureChanged`: the signature differs, so swift-build planned the
  task differently, which llbuild reruns a rule for whatever its inputs
  did; it does not change the execution reason. `priorSignature` is the
  prior's, hex; `signature` holds the current one. On Nuke's no-op build
  the plan was regenerated with a byte-identical manifest and
  `ProcessInfoPlistFile`'s signature changed: an in-process task's
  signature covers its action's state.
- a rule the prior has no row for is new since it: `new-task` when the
  log has its section, and a root cause with no causes either way, unless
  it is `skipped-failed-input` or `skipped-not-started`.

| Nuke builds | `valueChanged` | `signatureChanged` | `new-task` |
|---|---|---|---|
| `touch LinkedList.swift` | 8 rules: `ClangStatCache`, both `SwiftDriver Compilation Requirements`, 4 module copies, `ExtractAppIntentsMetadata` | none | none |
| no-op, the plan regenerated | `ClangStatCache` | `ProcessInfoPlistFile` | none |
| `OTHER_SWIFT_FLAGS=-DFOO` | 11 rules | 8: the 6 swift driver Commands, `ProcessInfoPlistFile`, the Lint script phase | none |

`valueChanged` is the same without the prior, and against a prior that
fails `precedes()`.

## Input files (S6b)

`ListInputFiles` sets `Report.inputFiles`: the files the build's plan read,
sorted by path, for a server to compare two builds file by file. It reads
them off build.db:

- **The plan's Commands.** build.db is shared by every plan in the
  DerivedData, so only the rules of the manifest's commands (`"C"` + the
  command key) count.
- **Their input files.** A Command's dependencies (the ones the reader
  keeps) that are `N` nodes (`builddb.IsFileNodeKey`) with no dependencies
  of their own; a node with dependencies is another Command's output.
  Virtual `<…>` nodes are skipped.
- **Directory trees.** A `<path>/` node (`builddb.IsTreeNodeKey`, a
  `DirectoryTreeSignature` value, kind 5) stands for a tree. The walk
  follows its `S` rule to each member `N` and each subdirectory's `S`, and
  its `D` rule to the path's own stat (`builddb.IsDirectoryKey`), each
  once; the `<path>/` node itself is not listed. On Nuke, `CpResource`
  reads `PrivacyInfo.xcprivacy/`, a file, and no Command reads the file's
  own node.
- **Rows.** An `ExistingInput` value (`builddb.DecodeFileInfo`) gives
  `size`, `modTime` and `mode` (`st_mode`, file type bits included); a
  `MissingInput` value (`builddb.IsMissingInput`) a `missing` row with no
  stat. `readers` counts the plan's Commands that read the file, directly
  or through a tree, each once.
- **`Package.resolved`.** It pins the build's Swift packages, but no
  Command reads it, so build.db has no row for it (none on Kickstarter,
  Nuke or a minimal app). `ListInputFiles` adds the container's own from
  `InputFileOptions.Container`, the `containerPath` in the
  `build-request.json` beside the manifest (`buildplan.Container`):
  `<name>.xcodeproj/project.xcworkspace/xcshareddata/swiftpm/`,
  `<name>.xcworkspace/xcshareddata/swiftpm/` or a package dir's own, when
  it is a project file. It is a row with `readers` 0, which no other row
  has, its stat from `os.Stat`, and it is hashed like the others, so a
  change while it is read drops its hash. A local package's own
  `Package.resolved` is not listed: SwiftPM pins from the root's alone.

Each file takes the class of the narrowest root it is under:

| Class | Paths | Listed | Hashed |
|---|---|---|---|
| derived | under the DerivedData, `SourcePackages` included, or `PROJECT_TEMP_DIR`, even inside the project | yes | no |
| Xcode | under an Xcode developer dir, `<name>.app/Contents/Developer` | no | — |
| toolchain | under any `*.xctoolchain` dir, the CLI's `io.bitrise.cas.xctoolchain` included | no | — |
| project | under the project: the git root holding the project dir, else the project dir | yes | regular files |
| other | anywhere else | yes | no |

The build's Xcode version stands for the Xcode files. Toolchain files are
left out with Xcode's; a change inside a toolchain is not seen.

**Hashing.** `sha256` is the hex SHA-256 of a project regular file
(`filehash.Hashable`), read by `filehash.HashAll` only while the file has
llbuild's size and mtime, to the nanosecond: by `os.Stat` before the open,
and on the open file before and after the read. The open does not block,
so a FIFO moved to the path is never read. Empty means unknown: the file
changed since the build read it, could not be read, is larger than 128 MB,
or was not reached in the budget; the `Package.resolved` row has none
either when its mtime is after the build's `finishedAt` or the build has
no `finishedAt`. Up to min(8, `GOMAXPROCS`) files hash at once, within
`HashBudget` (5 s by default) of the `ListInputFiles` call; past it the
remaining rows stay, unhashed, and `inputFileHashesIncomplete` is set. A
ctx cancel returns its error and
leaves the report as it was.

**Cap.** Past 20,000 rows, before hashing, the table keeps the
`Package.resolved` row, then project files, then derived, then other, each
by path, and sets `inputFilesTruncated`.

| Build | Rows | project | derived | other | hashed | left out: Xcode, toolchain | `inputFiles` gzipped |
|---|---|---|---|---|---|---|---|
| Nuke, first build, the log's plan | 106 | 106 (10 directories) | 0 | 0 | 95 | 177, 79 | 5.8 KB |
| Kickstarter, every Command in build.db | 9,079 | 2,711 (216 missing, 1 `Package.resolved`) | 6,321 | 47 | 2,070 (63 MB) in 43–61 ms | 214, 493 | 218 KB |

The one Nuke regular file left unhashed is `LinkedList.swift`, touched
after the build; each of the 95 hashes equals `shasum -a 256` of its file.
Nuke's project pins no packages, so it has no `Package.resolved` row.
Kickstarter's time is the whole listing, over three runs with a warm page
cache and 8 hashing workers, and each of its 2,070 hashes, the
`Package.resolved` row's included, equals `shasum -a 256` of its file. Its
build.db names 67 of the derived files both through `/tmp` and
`/private/tmp`, which `NormalizePaths` merges: the counts and the gzipped
size are of the normalized table, 9,146 rows before the merge.

### `FileInfo`

An input file's value is llbuild's `BuildValue` of kind `ExistingInput`
(`BuildValue.h`, `FileInfo.h`), 85 bytes, little-endian, which
`builddb.DecodeFileInfo` decodes into a `builddb.FileInfo`:

| Offset | Field |
|---|---|
| 0 | kind, 2 |
| 1–4 | count of file stats (uint32), 1 |
| 5–12 | device |
| 13–20 | inode |
| 21–28 | `mode` |
| 29–36 | `size` |
| 37–44 | mtime seconds (`modTime`) |
| 45–52 | mtime nanoseconds (`modTime`) |
| 53–84 | checksum |

Xcode leaves device, inode and checksum zero: on all 69,755 stats of a
Nuke and a Kickstarter build.db. A `SuccessfulCommand` value (kind 10)
holds one such stat per output after the same 5-byte header. Any value
other than a one-stat `ExistingInput` decodes to no `FileInfo`. A
`MissingInput` value (kind 3) is the kind byte alone
(`builddb.IsMissingInput`).

## Paths (S6b)

A report names files where they were on the machine that built.
`Report.NormalizePaths(roots)` replaces each root by a virtual name, so
reports from two machines compare. It is the last pass: `Classify` and
`ListInputFiles` read absolute paths, and a normalized manifest key may no
longer name its build.db rule. `internal/xcelerate/prefixmap` holds the roots
and their names, which the xcodebuild wrapper's `-fdepscan-prefix-map`
`OTHER_CFLAGS` are built from too (`Roots.ClangRules`). The report's `/^src`
is the git root, so it can be wider than the compilation-cache keys'
`/^src`, the dir holding `-project` or `-workspace`, or the working dir when
neither is passed (`xcodeargs.ProjectDir`).

| Root | Virtual name | Taken from |
|---|---|---|
| `PROJECT_TEMP_DIR` | `/^obj` | the host |
| the DerivedData | `/^dd` | the host, else, in `Run`, the one the log sits in |
| the project | `/^src` | the host's project dir, else, from the `containerPath` in the `build-request.json` beside the plan's manifest (`buildplan.Container`), the dir holding a project or workspace, or a Swift package's own dir; then the git root holding it. A container dir or git root that holds home is not taken |
| home | `/^home` | the host, else the OS |
| an Xcode developer dir, `<name>.app/Contents/Developer` | `/^xcode` | the path |

`PlanRoots(manifestPath, host)` fills in the project dir and home. `Run`
takes the DerivedData from the host, else infers it from the log's path
(`<dd>/Logs/<kind>/<name>`); the host supplies `PROJECT_TEMP_DIR` when it
sits outside the DerivedData.

- **Narrowest first, whole components.** The narrowest root a path is under
  wins, and `/a/app2` is not under `/a/app`. A root's spelling through
  macOS's `/tmp` and `/var` links into `/private` matches too
  (Kickstarter's build.db names its DerivedData both ways), and so does a
  root as log signatures spell it, a `\` before each space, tab, newline,
  `"`, `'` and `\`.
- **What it rewrites.** Task keys, manifest keys, inputs, outputs and args,
  the dependency edges, cause lists and `rootCauseKeys`, the build title
  and command, the prior status's detail, and the input file paths.
  `build.derivedDataPath` is rewritten by the other roots only (see
  [Output](#output)). In free text (keys, args, `<…>` node names) a path
  starts at a `/` outside another path and runs to whitespace or one of
  ``'"`:;,=()[]{}<>|``; only its root changes. So an Xcode developer dir
  whose app name has a space, such as `Xcode 16.2.app`, reads as `/^xcode`
  only in inputs and outputs (such files are still left out of
  `inputFiles`).
- **One key space.** A task key that named one task still does. Where two
  would read the same, such as one file's `/tmp` and `/private/tmp`
  spellings, each takes its normalized manifest key, then, where that is
  shared too, a ` #<n>` suffix in the order of their keys before. The
  edges, cause lists and `rootCauseKeys` follow the renamed keys. A cause
  list is cut to 10 again from the renamed keys, so, in the process that
  classified it, which 10 a truncated one keeps does not depend on where
  the build ran.
- **Input files.** Rows that name one file by two spellings under one root
  merge into the first by path, their readers summed.

On Nuke's first build and its `OTHER_SWIFT_FLAGS=-DFOO` rebuild, the
normalized report holds no `/Users/` path, and every edge end and cause
key names one task.

## Known limitations / carve-outs

- **CI with a fresh DerivedData has no prior.** No build.db exists before
  the build, which is the build.db's first, so there is no `valueChanged`,
  attribution, `new-task` or signature diff there; a later build in that
  DerivedData gets `valueChanged` and attribution even without a prior.
  "Why" on CI via compilation-cache keys is a follow-up.
- **The enricher has no prior.** It analyzes IDE builds after the fact and
  never captures, so its reports carry `valueChanged` and attribution but
  no value hashes, `signatureChanged` or `new-task`.
- **IDE archive builds get no capture**: the wrapperless Start hook skips
  them.
- **A DerivedData on another volume can't be cloned (S8).** Captures live
  under the home dir's state root, and `clonefile` works only within one
  volume: the wrapperless Start capture and `Keep`, which only clone, get
  `clone-unsupported`, so a wrapperless build there has no prior at all, a
  warm ⌘B included; the wrapper copies up to the cap.
- **A warm wrapperless ⌘B that reuses a plan** fires no Start event, so only
  the copy kept from the previous build can be its prior.
- **Tasks with no manifest command stay unmatched.** They carry `ran`
  without `planned`, and no inputs, outputs or execution reason. These are
  Xcode's dynamic tasks and log-only sections, not unexpected work:
  build-service setup (`CreateBuildDescription`, `ExecuteExternalTool`),
  compilation-cache queries and materializers
  (`SwiftCachingKeyMaterializer`, `ClangCachingMaterializeKey`), and the
  explicit module builds Xcode 27 runs by default
  (`SWIFT_ENABLE_EXPLICIT_MODULES=YES`):
  `PrecompileModule <DerivedData>/…/ExplicitPrecompiledModules/<M>-<hash>.scan`
  and `SwiftExplicitDependencyGeneratePcm <arch> …/<M>-<hash>.pcm`, titled
  "Compiling Clang module <M>". Those have no `(in target …)` clause and no
  manifest command (build.db keys them under binary `X…` keys), and one
  serves every target that imports the module. `ScanDependencies` does have
  both.
- **Swift sub-events of one target built for two SDKs on one arch.** A
  `SwiftCompile` / `SwiftEmitModule` / `SwiftDriverJobDiscovery` row, or the
  driver's `SwiftDriver <target>` planning row, names its target, project
  and arch but not its SDK. Among several drivers that
  fit, the join takes the one whose intermediates dir
  (`<Project>.build/<config>/<target dir>/Objects-<variant>/<arch>/`) names
  the row's project, and none unless exactly one does, e.g. a
  package library both a macro and an iOS app use, built for macOS and the
  simulator under one project. A driver no row joins is planned-only
  (`ran-unlogged` from S4 when it ran). The drivers' own `SwiftDriver
  Compilation` rows share one signature, so they join the SDKs' commands in
  manifest-key order and may swap their times.
- **Whole-module builds attach compile rows to the wrong driver.** Their one
  compile job emits the module and `SwiftDriver Compilation Requirements`
  declares its `.o`, but the join attaches every compile row to
  `SwiftDriver Compilation`, so the rows carry its `ManifestKey` and
  `Priority` (P0). A SwiftPM package's Release build is whole-module by
  default, as is the Release config of a project made from Xcode's
  templates.
- **Same-named targets of two projects can join each other's commands**
  when their descriptions carry no path: the join knows a command's project
  only from a swift driver's intermediates dir, and a manifest key carries
  the target's guid, not its project. A driver's own `SwiftDriver
  Compilation` row prefers its project's driver and otherwise takes the
  first free one.
- **A log can replay rows of an earlier build (S4).** `xcodebuild build
  test` writes a Building and a Testing log, each with its own plan and one
  llbuild iteration, but the Testing log repeats some of the Building log's
  `CreateBuildDirectory` rows with their old times and a flag in the SLF
  record that the flat walk doesn't read (the nesting-aware walk, ACI-5725,
  will). Their rules carry the Building log's iteration, yet the Testing
  log has a section for each, so they classify `unclassified`.
- **A build.db's first build is not attributed (S5).** At
  `info.iteration` 1 llbuild had built no rule, so it ran each one without
  checking its inputs, and every value is new, so no `valueChanged` either.
  A fresh DerivedData on CI is always this case. A rule new since the
  previous build is the same case on its own: without a prior it is
  attributed to the changed Commands upstream of it, not to why it ran;
  with a prior it is a root cause with no causes, as a `new-task` or a
  `ran-unlogged` task.
- **A change from an earlier build is not seen (S5).** A task rerun for an
  input that changed in a build that did not build it (a cancelled build,
  another scheme) has no input that changed this build, so it is a root
  cause.
- **An edited file beside a changed Command is not a root cause (S5).** A
  task that read an edited file and also a changed Command's output is
  attributed to the Command, not counted as a root cause; S6b's file table
  names the file.
- **A sibling build.db can pass as the prior.** `precedes()` sees only the
  rows this build kept, so a sibling whose differing rows this build all
  reran passes, and the diff runs against the wrong lineage:
  `signatureChanged`, `new-task`, the value hashes and which new rules are
  root causes can be wrong either way.
- **A build that stops early records none of its unfinished commands.** A
  cancelled build, or a failed one that does not continue after errors
  (the default; `-IDEBuildingContinueBuildingAfterErrors=YES` turns it on
  for xcodebuild), commits no row for a command still running or not yet
  started: llbuild drops their results (`BuildEngine.cpp`). A running
  one's log sections sit on its older row and are `unclassified`, the
  failing compile's included, and one not yet started reads
  `skipped-up-to-date`. So mostly only a build that continues after
  errors has `skipped-failed-input` tasks: a command skipped for a missing
  input likely keeps its row, as llbuild records the skip right after
  reporting the failure, and swift-build stops the build asynchronously
  (`ExternalCommand.cpp`, `BuildOperation.swift`).
- **An input file names no task (S6b).** A row counts its `readers` but
  does not name them, and a file a Command discovered while running, such
  as a header a compile read, is in no task's `inputs`, so nothing in the
  report ties it to the task that read it.
- **Swift package checkouts are not hashed (S6b).** Under the DerivedData's
  `SourcePackages` they are derived files; a dependency bump shows as the
  hash of the container's `Package.resolved` row. Checkouts a
  `-clonedSourcePackagesDirPath` puts inside the project are project
  files.
- **A changed stat means an unknown hash (S6b).** A file changed after the
  build read it and before the analysis has no `sha256`; its row keeps the
  build's stat. The `Package.resolved` row has the analysis's stat, and no
  `sha256` when its mtime is after the build's `finishedAt`, or when the
  build has no `finishedAt`.
- **Xcode and toolchain files are left out (S6b).** The build's Xcode
  version stands for Xcode's files; toolchain files are left out with
  them, and a change inside an Xcode or a toolchain is not seen.
- **No project dir, no project files (S6b).** With no host project dir and
  no usable `build-request.json`, nothing is project: nothing is hashed,
  nothing maps to `/^src`, and there is no `Package.resolved` row. Nor is
  there one for a container outside the project, such as one directly in
  home, whose dir `PlanRoots` does not take, or one outside the host's
  project dir and its git root.
- **The pairing reads mtimes (S7).** A clock change, or a tool that
  touches build.db or restores the DerivedData, can make a build's own
  build.db read as another's (a partial report). Another build's passes
  within the 1 s slack: a build that stopped before llbuild under 1 s after
  the previous one committed, or a later build committing under 1 s after
  the log's end. A log with no build times can't be paired, so its build.db
  is not classified, nor does a plan stand in when it names none. The
  plan's dir mtime, which checks a stand-in, reads the same way.
- **A late capture drops the classification (S7).** A prior copied after
  the build wrote build.db equals it, reads `unchanged`, and the report is
  `build-db-unpaired` though build.db was the build's.
- **Not every step stops at its budget (S7).** Only reads and loops stop
  at a stage's deadline. Opening the files (the log, the manifest, and
  SQLite's connect to build.db and the prior), the log's parse, locating
  the plan and build.db, the manifest join, the prior's `precedes()` and
  `builddb.Unchanged` checks, `Classify`'s cause index, `PlanRoots`' read of
  `build-request.json` and its git walk, building and sorting the input
  file rows, and `NormalizePaths` run to their end, into the 10 % reserve
  once they overrun the stages' end. Run fails only when ctx has ended
  before `NormalizePaths`; `NormalizePaths`, last, can finish past the
  deadline, and the report is still returned.
- **An unnamed plan is the newest one the build's times allow (S7).** A
  log names no plan when the build reused one held in memory; the newest
  plan used within the build's times, 1 s of slack either way, stands in
  (one dated in the future ranks below every other), so another build in
  the DerivedData using its own plan in that window passes as this one's.
- **Archive builds are not joined (S7).** `xcodebuild archive` keeps its
  plan and build.db under `Build/Intermediates.noindex/ArchiveIntermediates/<scheme>/IntermediateBuildFilesPath/XCBuildData`
  (swift-build's archive OBJROOT; not yet checked on a real archive), where
  Run does not look: the log's plan is not found, `build-plan-missing`; a
  log naming none takes the newest regular plan only if a build used it
  within the archive's times, else `build-plan-missing` or
  `newer-build-data`.
- **A DerivedData under no root is sent as is (S7).** `build.derivedDataPath`
  maps through home and the project only; one elsewhere, such as a CI dir
  under `/tmp`, keeps its absolute path, as input files outside every root
  do.

## Phasing

| Slice | Adds |
|---|---|
| S2 | xcactivitylog → flat list of tasks with duration. No manifest, no build.db. |
| S3 | manifest join: `Planned`, Inputs / Outputs / Args and `Priority` / `ManifestKey` from the Command a row's description and target match (`\X` escapes and whitespace runs normalized); swift sub-events (`SwiftCompile`, `SwiftEmitModule`, `SwiftDriverJobDiscovery` and the driver's `SwiftDriver <target>` planning row) attributed to their target's driver for their arch, `SwiftDriver Compilation Requirements` for the emit-module job's rows (the plain driver when the plan has none) and `SwiftDriver Compilation` for the rest, told apart by project among same-arch drivers (none unless exactly one is the row's project's), each driver's file lists on one row; planned-only tasks; Dependency edges between Task.Keys. |
| S4 | build.db read (`builddb.Read`, `modernc.org/sqlite`, pure Go) → `Task.ExecutionReason` / `Task.Iteration` / `Task.Signature`; `Iteration` is `built_at`, an iteration counter, not a wall-clock timestamp. |
| S5 | Upstream attribution over the `rule_results.dependencies` adjacency: from each task whose rule ran this build, through the inputs whose value changed this build (`computed_at` == `info.iteration`) to the nearest changed Commands: `Task.ChangeCauseKeys` (Task.Keys, or the manifest key of a Command no task represents, at most 10) and `ChangeCauseKeysTruncated`, `Task.UpstreamChangedCount`, `Task.RootCause`, `Report.RootCauseKeys`; none on a build.db's first build. |
| S6 | `Task.ValueChanged` from `computed_at` == `info.iteration`, none on a build.db's first build; `skipped-failed-input` and `skipped-not-started` from the value's kind (`builddb.IsPropagatedFailure`, `builddb.IsSkippedCommand`), with no `ValueChanged`, root cause or attribution of their own. Against the prior build.db, attached by `builddb.Snapshot.WithPrior` behind `precedes()` (`builddb.ErrNotPreceding`, naming the failed check): `PriorValueHash` / `CurrentValueHash`, `Task.SignatureChanged` / `PriorSignature`, `new-task`, and a rule new since the prior as a root cause with no causes. |
| S6b | `Report.InputFiles` from build.db: the plan's Commands' input file nodes, directory trees expanded through their `S` and `D` rules, Xcode and toolchain files left out, and the container's `Package.resolved`, which no Command reads, capped at 20,000 by class; project regular files hashed (`filehash.HashAll`) while their stat matches llbuild's, within `HashBudget`; `InputFilesTruncated`, `InputFileHashesIncomplete`. `PlanRoots`, and `Report.NormalizePaths` over every path in the report, one key space kept, through the new `prefixmap` package the wrapper's prefix maps also use. |
| S7 | `Run`, one entry point: a share of the deadline per stage with a 10 % reserve, `partial` and `unjoined`, a warning for each and for a `not-preceding`, `unreadable` or `timeout` prior, build.db paired with the log by its mtime and a plan standing in for an unnamed one by its dir's, `prior` (`joined`, `none`, `not-preceding`, `unreadable`, `timeout`, `unchanged`), `build.planHash`, `build.derivedDataPath`, `build.scheme`, `build.command`. |
| S8 | `priorcopy.Copies`, not yet called: `Capture`, a clone of build.db and its `-wal` (a plain copy up to a cap where cloning is unsupported, if allowed) bracketed by `builddb.WhileUnchanged`; `Keep` / `TakeKept`, one copy per DerivedData between builds, keyed by its resolved path, the newer of two racing copies kept; `Sweep` of captures whose process is gone or a day old and of kept copies a week old or whose DerivedData has no build.db; `priorcopy.CaptureError` reasons; `Paths.BuildAnalyzerCapturesDir()` and `Paths.BuildAnalyzerKeptDir()`. |
| S9 (ACI-5714) | Upload: `analytics.PutInvocationDetails` (`{schemaVersion, report}` envelope), redaction, uploader with a deadline, golden v1 body. |
| S10 | Producer: analyze, then upload, off the build's path; switch-gated spawn; the prior copy released on every path. |
| S11 | The details-upload switch and the wrapper host. |
| S12 | The proxy hosts (enricher, wrapperless emitter) with the shutdown budget. |
| S13 | Capture orchestration: the wrapper captures before launching xcodebuild; the wrapperless pipeline captures on Start and claims it for the build, else uses the kept copy; at each build's end, `Keep` (clone only) before the analysis and `Sweep` after. |

## Placement in the repo

A reader package reads one source (locates, opens and decodes it, and
enforces that source's own invariants) and returns its raw records, never a
`Task`; comparing or combining sources and giving Tasks their meaning stays
in `buildanalyzer`, which nothing under it imports.

- `internal/xcactivitylog/slf/` — the tokenizer for the activity log's SLF
  encoding; `slftest/` writes synthetic logs for tests (S2).
- `internal/xcelerate/buildanalyzer/` — pure data + readers, no network,
  no auth.
  - `activitylog/` — `activitylog.Read` returns the log's primary build
    section and one `Command` per `IDEActivityLogCommandInvocationSection`;
    `activitylog.MostRecent` finds a DerivedData's newest log (S2).
  - `buildplan/` — `buildplan.ReadManifest` decodes `manifest.json`,
    `buildplan.Locate` finds the newest plan and `buildplan.ParseKey` reads
    a command key's priority and target (S3); `buildplan.Container` reads
    the plan's `build-request.json` (S6b); `buildplan.ManifestFor` names a
    plan's manifest (S7).
  - `builddb/` — the `modernc.org/sqlite` reader for build.db:
    `builddb.Locate` finds it, `builddb.Read` returns a `Snapshot` of its
    rules, adjacency included, and `builddb.CommandKey` names a manifest
    command's rule (S4); `builddb.IsCommandKey` and `builddb.ManifestKey`
    (S5); `builddb.Snapshot.WithPrior`, its `precedes()` check and
    `builddb.ErrNotPreceding`, `Snapshot.Prior`, and the value kinds
    `builddb.IsPropagatedFailure` and `builddb.IsSkippedCommand` (S6);
    `builddb.DecodeFileInfo` into a `builddb.FileInfo`,
    `builddb.IsMissingInput`, and the node keys `builddb.IsFileNodeKey`,
    `builddb.IsTreeNodeKey`, `builddb.IsDirectoryKey` and
    `builddb.NodePath` (S6b); `builddb.WrittenAt` and `builddb.Unchanged`
    (S7); `builddb.WhileUnchanged` (S8). `builddbtest/` writes build.db
    fixtures for tests.
  - `filehash/` — `filehash.HashAll`, the stat-checked hashing of input
    files up to a deadline, over a `filehash.FileSystem` (`filehash.OS` on
    the host); `filehash.Hashable` picks the files it reads (S6b).
  - `internal/ctxio/` — `ctxio.Reader`, a read a context cuts short,
    shared by `activitylog`, `buildplan` and `filehash` (S7) and
    `priorcopy`'s plain copy (S8).
  - `priorcopy/` — `priorcopy.Copies`: the pre-build capture, the kept copy
    and the sweeps under `Paths.BuildAnalyzerPriorDir()`; `clonefile` on
    darwin, unsupported elsewhere (S8).
  - `task.go` — the `Report`, `Task` and `Dependency` structs.
  - `report.go` — `ReadReport` turns the log's Commands into Tasks, target
    and tool read off the signature (S2).
  - `join.go` — `JoinManifest` annotates Tasks with
    Planned/Inputs/Outputs/Args, appends the planned-only ones and emits
    `Dependency` edges from the manifest's input/output file-path join (S3).
  - `reason.go` — the execution-reason classifier (S4), which also
    attributes reruns (S5) and sets `valueChanged` and the skip reason
    (S6).
  - `attribution.go` — the walk through changed inputs to the nearest
    changed Commands, each rule's resolved once per Classify (S5).
  - `priordiff.go` — the per-task diff against the prior copy (S6).
  - `inputfiles.go` — `ListInputFiles`: the plan's input files, their
    classes, the cap and which rows `filehash` hashes (S6b).
  - `roots.go` — `PlanRoots` (S6b).
  - `normalize.go` — `Report.NormalizePaths` (S6b).
  - `run.go` — `Run`: the stages, their budgets and which plan and build.db
    go with the log (S7).
- `internal/paths/` — `IsXcodeBuildDataHash`, the plan-name check
  `activitylog` and `buildplan` share (S3).
- `internal/xcelerate/prefixmap/` — the roots, their virtual names,
  `Roots.ClangRules` (the wrapper's `OTHER_CFLAGS` prefix maps) and the
  `Mapper` that rewrites paths (S6b).
- `internal/xcelerate/analytics/` — `PutInvocationDetails` (S9).
- `internal/xcelerate/analyzerupload/` — redaction, the uploader (S9) and
  the Producer (S10).
- `internal/config/xcelerate/` — `DetailsUploadEnabled` and
  `EnvDetailsUpload`; `cmd/xcode/activate_xcode.go` — the
  `--details-upload` flag (S11).
- The wrapper's pre-launch capture and the wrapperless Start-hook capture
  with its per-build claim, both over `priorcopy.Copies` (S13).
- `docs/xcode-build-analyzer.md` — this file.

## Runtime integration

The analyzer only reads what Xcode already wrote, and runs only when the
details upload is switched on. A host spawns the Producer after the
invocation PUT; it analyzes off the build's path and uploads the redacted
Report:

- the xcodebuild wrapper, on the `-derivedDataPath` it gave xcodebuild
  (skipped when Xcode picked its own), with the build.db it captured before
  launch as the prior. Its exit waits up to 30 s for the analysis and
  upload.
- the wrapperless emitter in the proxy, on the End event's log, with the
  Start-time capture or the kept copy as the prior.
- the enricher in the proxy, for IDE builds, on the log its
  `LogStoreManifest.plist` entry names, with no prior.

In the proxy at most two analyses run at once. The proxy re-reads the
config's switch before every upload, but reads the env override, and the
secret values it masks, from its own start environment; a later shell
`export` misses it. On shutdown the proxy has 3 s from the signal for its
final sweep, analysis and uploads. Uploads still running ~250 ms before
that deadline are cut off with a Warn, and ones that would start later are
skipped with an Info line. Analysis still running at the deadline is
dropped, so details for the last build a proxy handles during shutdown can
be lost. The wrapper is not bound by this.

build.db is read without locks, since llbuild holds an exclusive lock for a
whole build; a read that overlaps a write is dropped and the report marked
`build-db-in-flux`. Each of Run's stages gets a share of the analysis's
deadline (see [Budgets](#budgets)); a stage past its share leaves the
report partial, and it is uploaded so.

## Tradeoffs considered

- **SLF parser**: hand-rolled Go (~300 LOC, spec reverse-engineered)
  vs shelling out to `xclogparser` (Swift dep). Picked pure Go for
  distribution — the CLI ships a single static binary and every added
  external dep bloats the install matrix.
- **SQLite driver**: `modernc.org/sqlite` (pure Go, no cgo) vs
  `mattn/go-sqlite3` (cgo, faster). Pure Go wins on cross-compile
  cleanliness; the DB is tiny (KB–MB) and post-mortem, speed is a
  non-issue.
- **Manifest parser**: `encoding/json`, no third-party dep.
- **llbuild signature semantics**: treated as opaque ("changed" or not).
  Reverse-engineering llbuild's signature composition would only improve
  the "why" message, not the "what". Deferred.
- **Persistent snapshot store vs one transient copy**: a store of
  `VACUUM INTO` snapshots per plan would answer "vs which earlier build" for
  any pair, but keeps data on disk only for local inspection. One copy taken
  before the build answers the question the report needs, "vs the previous
  build", and is released after the analysis; the one copy kept per
  DerivedData between builds is replaced by the next.
- **`VACUUM INTO` vs `clonefile`**: `VACUUM INTO` writes a consistent copy
  through SQLite but reads the whole DB on the build's start path. An APFS
  clone costs metadata only; consistency comes from taking it while no
  build holds the DB, checked by `builddb.WhileUnchanged`, with a plain
  copy as the wrapper's fallback where cloning is unsupported.
- **Local sidecar vs upload only**: a per-invocation report kept on disk
  would allow reading it locally, but nothing in the CLI reads it, so the
  report goes only to the details endpoint, which keeps what is sent.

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

Both streams feed Insights through the same invocation: the report is
uploaded under the invocation ID its analytics row uses.

## References

- `internal/xcactivitylog/reader.go` — the CompilationCacheMetrics SLF
  reader; the analyzer has its own walker.
- `internal/xcelerate/wrapperless/` — the CAS stats pipeline; its
  emitter is one of the analyzer's hosts.
- [XCLogParser](https://github.com/MobileNativeFoundation/XCLogParser) —
  reference SLF parser (Swift) used to cross-check our reader.
- [swift-build / llbuild manifest](https://github.com/swiftlang/swift-build)
  — source of truth for the `manifest.json` schema.
