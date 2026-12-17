# Golden v1 details bodies

`TestPutInvocationDetails_GoldenV1Body` redacts each report, sends it through `analytics.Client.PutInvocationDetails` and compares the gunzipped body with the file here. They are change detectors until the backend consumes v1.

| File | Source |
|---|---|
| `details_v1_full.json` | `buildanalyzer.Run` on a real Nuke edit build (B1: its log, plan and the build.db it left), trimmed |
| `details_v1_partial.json` | `buildanalyzer.Run` on the clean build's log (B0) against B1's build.db: `newer-build-data`, trimmed |
| `report_edges.json` | Synthetic report (modelled on the doc's Output example) setting what Nuke does not: `sha256`, `missing`, a 0-reader row, the truncation and incomplete flags, 10 cause keys, a failed task's diagnostics and output, a cancelled task; with secrets and `/Users/fixture-user` paths planted, in a diagnostic message and the output too |
| `details_v1_edges.json` | `report_edges.json` redacted, in its envelope |

The full and partial bodies' reports are also the test's input, so redaction must leave their args as they are. None of those args holds a `=` or `,`, as a plan's `shell` commands are the only ones with args; `TestRedactor_KeepsRealCompilerArgs` keeps real ones that do.

## Regenerating full and partial

1. Copy the Nuke captures (log, `XCBuildData/<plan>/manifest.json`, `build.db`) with `cp -p` into DerivedData layouts.
2. Run `buildanalyzer.Run(ctx, log, RunOptions{Roots: prefixmap.Roots{Home: <home>, ProjectDir: <home>/Nuke}, Scheme: "Nuke", Command: "build [Nuke / Debug]"})`, `<home>` being the capture machine's and write the report as JSON.
3. Trim and anonymize with `trim.jq` below, then wrap: `jq '{schemaVersion: 1, report: .}'`.
   - full: `jq --arg keep '[9,13,14,19,28,29,33,34,35,36,40,42,43,73,74]' --arg files '[0,3,40]' -f trim.jq`
   - partial: `jq --arg keep '[0,384,387]' --arg files '[]' -f trim.jq`

The full body keeps one task per shape (ran but not planned; root causes with and without args and `valueChanged`; cause-keyed tasks with and without args and `valueChanged`; skipped up to date with and without args), each task's cause keys, and the dependencies and root-cause keys among the kept tasks. The partial body keeps a planned task with args, one without and a ran-only task, as the clean build ran every planned task. Inputs, outputs and args are capped at 4, keeping one each of `/^src`, `/^home`, `/^xcode` and a `<virtual>` node when there is one. `build.derivedDataPath` (the copy's location) becomes `/^home/dd/nuke`, where the capture's DerivedData was. Task paths in DerivedData stay `/^home/dd/nuke/…`, as the capture's `Roots` named no DerivedData; a build machine's `Run` writes them `/^dd/…`, so take these bodies for their shape, not as sample paths.

```jq
def cap($n): . as $l
  | (["/^src", "/^home", "/^xcode", "<"] | map(. as $p | $l | map(contains($p)) | index(true)) | map(select(. != null))) as $must
  | reduce ($must + [range(0; $l | length)])[] as $i ([]; if (index([$i]) == null) and (length < $n) then . + [$i] else . end)
  | sort | map($l[.]);
def capped: with_entries(if (.key | IN("inputs", "outputs", "args")) then .value |= cap(4) else . end);

($keep | fromjson) as $idx
| ([.tasks[$idx[]] | .key]) as $keys
| .tasks = [.tasks[$idx[]] | capped]
| .dependencies = [.dependencies[]? | select((.from | IN($keys[])) and (.to | IN($keys[])))]
| if .rootCauseKeys then .rootCauseKeys = [.rootCauseKeys[] | select(IN($keys[]))] else . end
| if .inputFiles then .inputFiles = [.inputFiles[$files | fromjson | .[]]] else . end
| .build.derivedDataPath = "/^home/dd/nuke"
| del(.. | nulls)
| if .dependencies == [] then del(.dependencies) else . end
| if .rootCauseKeys == [] then del(.rootCauseKeys) else . end
```

## Regenerating edges

Edit `report_edges.json`, then write `NewRedactor` (with the test's envs and home) `.Redact` of it, in its envelope, to `details_v1_edges.json`, and check the diff names only the planted values.
