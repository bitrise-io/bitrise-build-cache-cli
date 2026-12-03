# Local invocation log

Shared on-disk log of every build-tool invocation the user runs locally — read by `doctor`, `status`, and (future) rebuild tooling, written by the CLI (xcodebuild wrapper, ccache helper, react-native wrapper) and — in follow-up patches — the gradle plugin.

## Path layout

```
~/.local/state/bitrise-build-cache/invocations/
  2026-06-23.ndjson
  2026-06-24.ndjson
  2026-06-25.ndjson   <- today, append-only
```

One file per UTC date. Files older than 30 days are deleted by the next `Append` from the canonical Go writer (opportunistic sweep gated by a `.last-sweep` marker file, runs at most once every 24h per process).

## Schema

One JSON object per line. UTF-8, LF-terminated. Records ≤ 4 KiB land atomically: POSIX does not formally guarantee regular-file `O_APPEND` atomicity, but Linux and macOS deliver it in practice for writes within PIPE_BUF. Larger records are still written verbatim — the `command` field needs to stay intact for rerun, so writers MUST NOT truncate it — but two concurrent multi-process writes of oversize lines may interleave; readers should treat malformed lines as recoverable parse errors.

| Field | Type | Required | Notes |
|---|---|---|---|
| `invocation_id` | string | yes | Matches the BE record where one exists. |
| `command` | string | yes | The cobra subcommand + key args (free-form, human-readable). |
| `tool` | string | yes | `xcode`, `gradle`, `bazel`, `ccache`, `rn`. |
| `tool_version` | string | no | Xcode version / Gradle version / etc. Omit if unknown. |
| `cli_version` | string | yes | The bitrise-build-cache CLI semver that produced the record. |
| `started_at` | RFC3339 timestamp | yes | When the tool invocation started. |
| `finished_at` | RFC3339 timestamp | no | Equal to `started_at + duration`. The canonical Go writer emits one record per completed invocation, so this is always set today; future streaming writers may omit it for in-flight records. |
| `exit_code` | int | yes | Real exit code where available; 0 = success. The xcodebuild and React Native wrappers record a tool killed by signal N as 128+N, as a shell reports it. |
| `ci_provider` | string | no | Detected CI provider id (e.g. `bitrise`); empty/omitted ⇒ local run. |
| `username` | string | no | Resolved local-invocation display name (env → keychain → config file → OS username). |
| `hit_rate` | number ∈ [0, 1] | no | Cache hit rate for the invocation. Omitted when zero / unknown — readers cannot distinguish "no hit" from "not reported". |

Unknown fields are ignored by readers — additive schema changes are backward compatible.

The structural schema is checked in at [`local-invocation-log.schema.json`](local-invocation-log.schema.json) (JSON Schema draft 2020-12). A canonical example record lives at [`canonical-record.ndjson`](canonical-record.ndjson). Both the bbcli Go writer and the gradle-plugins Kotlin writer have a golden test that encodes a fixed `Record` and byte-compares the result against the canonical line — any field-order, escaping, or schema drift between the two writers surfaces as a failing test on both sides.

## Concurrency contract

Writers append from multiple processes:

* CLI subcommands (xcodebuild wrapper, ccache helper, …).
* Gradle plugin (separate JVM process).
* RN wrappers.

Each writer must:

1. `mkdir -p` the invocations dir (`0755`).
2. Open the daily file with `O_APPEND | O_CREATE | O_WRONLY` (`0644`).
3. Encode the record as **a single line** (JSON object + LF).
4. Write **the full line in one syscall**.
5. Close the file.

The 4 KiB atomic-write threshold matches PIPE_BUF on Linux / macOS, which is the size below which `write(2)` on a regular file under `O_APPEND` is observed to be atomic in practice. Above it, two concurrent multi-process writes may interleave; the `command` field is kept intact so re-running the recorded invocation stays possible, and readers are expected to skip any malformed line they encounter.

## Retention

Daily files older than 30 days are removed by `invocations.Sweep`. The canonical Go writer calls it from `Append` after every successful write, gated by a `.last-sweep` marker file (modtime within the last 24h ⇒ skip) so the cost is amortised. Non-Go writers do not need to implement Sweep themselves — any Go-writer invocation in the same workspace will catch up the cleanup.

## Reference implementation

* Go writer: [`internal/invocations`](../internal/invocations/invocations.go) — `Writer.Append`, `Reader.Recent`, `Sweep`.
* Path resolution: [`internal/paths`](../internal/paths/paths.go) — `Paths.InvocationsDir`, `Paths.InvocationsFile`.

## Kotlin / Java writer sketch (gradle plugin)

```kotlin
import java.io.File
import java.io.FileOutputStream
import java.nio.file.Files
import java.nio.file.StandardOpenOption
import java.time.Instant
import java.time.ZoneOffset
import java.time.format.DateTimeFormatter

data class InvocationRecord(
    val invocationId: String,
    val command: String,
    val tool: String,
    val cliVersion: String,
    val startedAt: Instant,
    val finishedAt: Instant?,
    val exitCode: Int,
    val source: String,
    val toolVersion: String? = null,
)

private val dayFormat = DateTimeFormatter.ofPattern("yyyy-MM-dd").withZone(ZoneOffset.UTC)

fun appendInvocation(record: InvocationRecord) {
    val home = System.getProperty("user.home")
    val dir = File("$home/.local/state/bitrise-build-cache/invocations")
    dir.mkdirs()

    val day = dayFormat.format(record.startedAt)
    val file = File(dir, "$day.ndjson")

    val line = recordToJson(record) + "\n"

    Files.newOutputStream(file.toPath(), StandardOpenOption.CREATE, StandardOpenOption.APPEND).use {
        it.write(line.toByteArray(Charsets.UTF_8))
    }
}
```

The JVM serialiser is up to the caller — Jackson, kotlinx.serialization, or hand-rolled — as long as the JSON object stays on one line. Records ≤ 4 KiB land atomically against concurrent writers; larger ones write through and may interleave in rare multi-process collisions.
