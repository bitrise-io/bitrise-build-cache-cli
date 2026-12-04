---
name: release
description: Drive the full release process end-to-end across gradle-plugins, CLI, step, and steplib repos. Use when the user asks to release, publish, or deploy a new version.
user_invocable: true
---

# Release Process

Releasing a new version is a multi-step process across several repositories.

**IMPORTANT: Drive the ENTIRE process end-to-end in a single conversation.** Use the Bitrise MCP server to monitor build statuses (poll every 30s), check for triggered workflows in downstream repos, and move to the next step as soon as the previous one completes. Do not stop and wait for the user between steps.

## ✅ Definition of done — a release ships through MULTIPLE channels

**A release is NOT done until every channel below is MERGED and VERIFIED — not merely opened.** Reporting "released" / "the steps are out" off a PR that *exists* but hasn't merged is the exact failure this gate exists to prevent. A just-shipped feature that isn't appearing where you expect is most often a release that didn't actually finish a channel — suspect that before rollout-timing or usage explanations.

When you report status, report it **per channel**, and state what you actually confirmed (merged/verified) vs. what is still open. "The bot will handle it" is not done — go look. The channels:

1. **CLI GitHub release** — promoted out of prerelease, all expected assets present (Step 6).
2. **`verify-release`** — green (Step 6).
3. **`bump-prefix` PRs** (VM startup prefix: Build Hub, Bitrise CI, RDE) — **merged on both `staging` and `production`** (Step 6c).
4. **Step auto-update PRs in all SIX consumer repos** — **merged** (Step 7).
5. **Step GitHub releases** — cut for the scoped steps (Step 8), **and for the two dual-line repos, BOTH lines cut and each tag asserted to sit on the branch it names** (Step 8). A `0.x` tag accidentally cut from `main` passes every other check in this list.
6. **Steplib PRs** — merged (Step 9).
7. **Steplib version published** — the new version is actually in the published StepLib API (Step 10). A merged steplib PR does NOT mean the step shipped. ⚠ This check reads the published version numbers only, so it **cannot** detect a `0.x` tag cut from `main` — it reports such a release as healthy. Channel 5's branch assertion is the only thing that catches it.

Two distinct delivery paths exist and a complete release must finish BOTH: the **default fleet** gets CLI-driven features via **provisioning/preboot** (channel 3); customers who **pin a CLI version** get them via the **steps** (channels 4–7). Confirming one says nothing about the other.

## ⚠ Critical path — read before doing anything

The `install/installer.sh` script and the binaries attached to every CLI GitHub release are **on the critical path of every Bitrise build — not just builds that opt into the build cache**. The Bitrise default workflow runs the gradle-mirrors activation step (and other CLI-driven steps) unconditionally, and each of those pipes `installer.sh` to `sh` and fetches the platform tarball + checksum from the latest non-prerelease GitHub release. If any of these break — installer script, binaries, checksum file, the wrong release marked as latest — the CLI install fails, the mirror activation soft-fails, and Maven Central requests bypass the Bitrise proxy on the entire fleet.

That failure mode caused the [2026-04-28 Maven Central rate-limit incident](https://bitrise.atlassian.net/wiki/spaces/INCIDENT/pages/4980998155/2026-04-28+-+Postmortem+for+incident-2026-04-28-mavencentral-too-many-requests-5238).

Concrete rules:

- **Always create the CLI GitHub release as `--prerelease`** (see step 6). The installer ignores prereleases when resolving `latest`, so an empty / half-uploaded release cannot poison builds.
- **Never let an empty release be marked `latest`.** If goreleaser fails midway, it may already have taken the release out of prerelease (see step 6). Put it back with `gh release edit vX.Y.Z --prerelease` until you have manually verified the assets list is complete.
- **Treat any failure of the CLI `release` workflow as a drop-everything-and-fix incident.** Don't move on to step releases until the CLI release workflow is green AND the release has all 8 expected assets (5 platform tarballs, `bitrise-build-cache_<ver>_checksums.txt`, both verification XMLs).
- **Never rerun `release` on an existing tag.** goreleaser (`replace_existing_artifacts: true`) rebuilds and replaces the GitHub assets, while the GAR and R2 mirrors are describe-or-upload and keep the first build, so the checksums split between channels (v3.20.2 was lost this way). Fix the cause and cut the next patch tag. Downstream workflows can be rerun alone; see "Rerunning one workflow for an existing tag".
- **Smoke-test installer.sh edits on a real Bitrise build before merging.** The release flow does not regenerate this file. PR CI does exercise it (see `pr-release-check-{linux,mac}` workflows) but a real Bitrise build is still the canonical smoke test.
- **The release workflow mirrors `install/installer.sh` to GAR** twice: once as `installer.sh:<tag>:installer.sh` (immutable, audit trail) and once as `installer.sh:latest-pointer:installer.sh` + `installer.sh:latest-pointer:VERSION` (mutable pointer + bare semver, refreshed via delete-then-upload each release). GAR rejects the literal `latest` as a reserved version_id, so the mutable view uses `latest-pointer`. The `latest-pointer` view is the documented carve-out from the `#327` immutability rule — safe because it's only consulted when the primary GitHub path is already failing. After every release, the **`verify-release` workflow** runs (chained after `release` via the `release-and-verify` pipeline) and executes `scripts/verify_release.sh` to assert the GH happy path and the GAR-only fallback both work end-to-end. Verification failures post to Slack and can be retried independently of `release` without re-cutting the tag.

### Brew tap is best-effort, NOT critical path

`bitrise-io/homebrew-bitrise-build-cache` is a nice-to-have publication target, not part of the install flow used by Bitrise builds. The "Publish Homebrew formula (non-fatal)" step in `bitrise.yml`'s `release` workflow runs `scripts/publish_homebrew_formula.sh`, which templates `Formula/bitrise-build-cache.rb` from the release's checksums file and pushes it to the tap. It is marked `is_skippable: true`, so a tap-permission failure (e.g. a 403 on push) won't break the release.

If the brew step fails:

- Confirm the release workflow's overall status is still green.
- Verify the GitHub release has all 8 expected assets, the GAR mirror uploads (binaries + checksums + `installer.sh:<tag>` + `installer.sh:latest-pointer:{installer.sh,VERSION}`) succeeded, and the chained `verify-release` workflow (running `scripts/verify_release.sh`) passed — all critical. A `verify-release` failure does NOT mean re-cut the tag — fix the underlying issue and re-run the `verify-release` workflow alone (see below).
- Fix the tap separately. The most common cause is the bot user behind `GIT_BOT_USER_ACCESS_TOKEN` not being a collaborator with push access on `bitrise-io/homebrew-bitrise-build-cache`. Add them in the tap repo's settings.
- Do NOT block other step releases on this. Once the tap is fixed, republish with the `publish-homebrew` workflow (see below), which reads the checksums from the GitHub release and never reruns goreleaser. Use it for the latest release only: it overwrites the tap's formula, so an older tag rolls the tap back.

### Rerunning one workflow for an existing tag

Start the workflow through the API with an explicit `workflow_id`. A bare tag trigger matches the `release-and-verify` pipeline and reruns `release` (see the rule above).

```bash
curl -sS -X POST "https://api.bitrise.io/v0.1/apps/1a2ddc0a-bab0-4db1-9b78-4c13aae180ba/builds" \
  -H "Authorization: $BITRISE_PAT" -H "Content-Type: application/json" \
  -d '{"hook_info":{"type":"bitrise"},"build_params":{"tag":"vX.Y.Z","workflow_id":"<workflow>","commit_hash":"<main sha>"}}'
```

This works for `verify-release`, `bump-prefix`, `update-steps` and `publish-homebrew`. `commit_hash` is optional; Bitrise then uses that commit's `bitrise.yml` and scripts, so pass a `main` commit when the fix you are retrying with, or the workflow itself, landed after the tag.

## Two Entry Points

A release can be triggered by:

1. **Gradle plugin update:** A change merged in `bitrise-io/gradle-plugins` triggers the publish pipeline, which auto-triggers the CLI's `update_plugins` workflow. **Start from Step 1.**
2. **CLI-only changes:** Direct code changes to the CLI itself (e.g., Xcode fixes, new features) merged via a normal PR. The gradle-plugins steps don't apply. **Start from Step 5** (the CLI PR is already merged).

## Key Resources

| App | Bitrise App ID | GitHub Repo |
|-----|---------------|-------------|
| gradle-plugins | `cdb16849-294e-48c4-8623-18ade050bd0e` | `bitrise-io/gradle-plugins` |
| bitrise-build-cache-cli | `1a2ddc0a-bab0-4db1-9b78-4c13aae180ba` | `bitrise-io/bitrise-build-cache-cli` |
| Gradle step (unified CI) | `48fa8fbee698622c` | `bitrise-steplib/bitrise-step-activate-gradle-remote-cache` |
| Xcode step (unified CI) | `48fa8fbee698622c` | `bitrise-steplib/bitrise-step-activate-build-cache-for-xcode` |
| Gradle features step (unified CI) | `48fa8fbee698622c` | `bitrise-steplib/bitrise-step-activate-gradle-features` |
| React Native features step (unified CI) | `48fa8fbee698622c` | `bitrise-steplib/bitrise-step-activate-react-native-features` |
| Gradle mirrors step (unified CI) | `48fa8fbee698622c` | `bitrise-steplib/bitrise-step-activate-gradle-mirrors` |
| Bazel step (unified CI) | `48fa8fbee698622c` | `bitrise-steplib/bitrise-step-activate-build-cache-for-bazel` |
| Steplib | — | `bitrise-io/bitrise-steplib` |
| Steplib controller | `4320df4cdbe4bf24` | — |

## Steps

### 1. Merge PR in gradle-plugins (skip if CLI-only change)

Merging a PR to `main` in `bitrise-io/gradle-plugins` triggers the `publish-all` pipeline on the gradle-plugins Bitrise app. Only release modules that have version bumps in their `gradle.properties`.

### 2. Publish workflows auto-skip unchanged modules (skip if CLI-only change)

Each publish workflow automatically checks if its module's `VERSION_NAME` was bumped in the current commit. If not, it skips publishing and exits successfully. No need to manually abort workflows.

### 3. Monitor publish builds (skip if CLI-only change)

Poll the publish build(s) every ~30 seconds until they complete. Report status to the user.

### 4. Kick off CLI update workflow (skip if CLI-only change)

The publish pipeline should automatically trigger an `update_plugins` workflow in the CLI app `1a2ddc0a-bab0-4db1-9b78-4c13aae180ba`. Check for running builds in that app. If the workflow wasn't triggered, manually trigger `update_plugins`.

### 5. Monitor CLI update and merge PR (skip if CLI-only change — PR is already merged)

The `update_plugins` workflow creates a PR in `bitrise-io/bitrise-build-cache-cli`. Monitor the CI pipeline. If there are flaky cache hit rate failures, rebuild them (see "Flaky E2E tests" below). Once all checks pass:

```bash
gh pr review --approve --repo bitrise-io/bitrise-build-cache-cli <PR_NUMBER>
gh pr merge --merge --auto --repo bitrise-io/bitrise-build-cache-cli <PR_NUMBER>
```

**NEVER use `--admin` to bypass checks — always wait for CI to go green before merging.**

`gh pr merge --auto` errors with `Pull request is in clean status` when CI is already green. Drop `--auto` and merge directly (same for the step and steplib PRs below). Run `gh pr review` and `gh pr merge` as separate, single-PR commands: chained approve-and-merge loops were blocked by the Claude Code auto mode permission classifier, so if you hit that, add `Bash(gh pr merge:*)` and `Bash(gh pr review:*)` allow rules rather than retrying.

### 6. Create CLI GitHub release

Create a GitHub release in `bitrise-build-cache-cli`.

- **MUST mark it as `--prerelease`.** The release workflow uploads the binaries asynchronously; until those land, the release is empty. Marking it as latest (or as a regular release) at create-time makes a binary-less release "current," which breaks any consumer that downloads the latest asset. goreleaser in the `release` workflow then takes it out of prerelease and marks it latest itself (`make_latest: true` in `.goreleaser.yaml`), so the flag only guards the time before that step runs.
- **Do NOT pass `--latest`.** Without `--latest`, GitHub will not auto-promote a prerelease; with `--latest` it would, defeating the prerelease gate.
- Example: `gh release create vX.Y.Z --repo bitrise-io/bitrise-build-cache-cli --title vX.Y.Z --prerelease --notes "..."`
- Follow the format of existing releases for release notes
- **Version numbering — always ask the user** which semver bump to apply (patch, minor, or major). Use these guidelines as defaults:
  - **Patch** bump: dependency-only updates (e.g., plugin version bumps) or bug fixes
  - **Minor** bump: new features or non-breaking behavioral changes in the CLI
  - **Major** bump: breaking changes
- If this is a gradle-plugin-only update (no CLI code changes), the CLI version should be a **patch** bump because only a dependency was updated
- Check the latest existing release tag to determine the next version

### 6c. Verify the prefix bump (`bump-prefix`)

The `release-and-verify` pipeline also chains `bump-prefix` after `verify-release`. `scripts/prefix_pr_bump.sh` opens a PR in `bitrise-io/internal-platform-services` bumping the three pinned lines (`BITRISE_BUILD_CACHE_CLI_VERSION` and the linux_amd64 / darwin_arm64 sha256) in `systems/instance-management/nomad_startup_script_prefix_build_cache.sh`, first against `staging`, then against `production`. Each PR is merged as `bitrise-ip-bot` once its checks pass; Terraform applies the ConfigMap on merge and Reloader rolls the instance-manager pods.

- **Confirm both PRs MERGED.** A branch where the pin file does not exist yet is skipped with a message, and a branch already at the tag is skipped; a failing check leaves the PR open and the workflow red (Slack alert). Retry the workflow alone after fixing, no need to re-cut the tag. Before retrying, close any bump PR the failed run left open and delete its branch: the script's push is not forced, so a leftover branch fails the retry.
- Needs the `IPS_BOT_TOKEN` secret (PAT for the `bitrise-ip-bot` user on internal-platform-services with contents and pull requests write, plus commit statuses and checks read for `gh pr checks`; the bot is a repo admin; `production` requires 1 review that admins may bypass, so the script merges with `--admin`).

### 7. Wait for step auto-update PRs

The CLI release triggers auto-update PRs in **six** consumer repos. Monitor CI, then approve and merge each. All six are bumped by `bundle::update-step` in the `release` workflow (push-based, after the binaries publish), use unified CI app `48fa8fbee698622c`, and the PR title "feat: Release new CLI vX.Y.Z":

1. **Gradle step:** `bitrise-steplib/bitrise-step-activate-gradle-remote-cache` — released for every CLI version.
2. **Xcode step:** `bitrise-steplib/bitrise-step-activate-build-cache-for-xcode` — released for every CLI version.
3. **React Native features step:** `bitrise-steplib/bitrise-step-activate-react-native-features` — released, but releases are **not 1:1 with CLI releases** (each step release usually catches up across several intervening CLI patch versions; release when CLI changes matter for RN, e.g. an Xcode or Gradle-side improvement that RN builds benefit from).
4. **Gradle features step:** `bitrise-steplib/bitrise-step-activate-gradle-features` — truly experimental, no GitHub release flow yet (only a single early steplib PR exists). Merge the auto-update PR but do not cut a GitHub release until that changes.
5. **Gradle mirrors step:** `bitrise-steplib/bitrise-step-activate-gradle-mirrors` — used by customers who **pin a specific CLI version** (the default fleet gets the mirror init script via provisioning/preboot instead, so this step is the delivery channel only for pinned-version builds). It's a Go-module consumer (bumped via `go get`/`go mod tidy`/`go mod vendor`, same as the gradle features step). Now push-bumped by the `release` workflow like the others — historically it lagged badly (stuck at v2.6.1 / release 0.2.1 while the CLI was at v2.8.x) because it relied only on Renovate polling; the `bundle::update-step` push removes that lag. It uses 0.x step versioning, so cut a `0.x` GitHub release when you ship it.
6. **Bazel step:** `bitrise-steplib/bitrise-step-activate-build-cache-for-bazel` — single `1.x` line from `main`. Like the RN step, releases are not 1:1 with CLI releases; the notes name the CLI range being caught up.

The pushes run as `bitrise-coresteps-bot` through the `STEPLIB_BOT_ACCESS_TOKEN` secret, set on the `update-step` bundle (`GIT_BOT_USER_ACCESS_TOKEN` covers only the bitrise-io repos). A 403 on a push means that token does not cover the repo. Once access is fixed, rerun `update-steps` alone (see "Rerunning one workflow for an existing tag"); repos that already have an open PR with this title, or already pin the tag, are skipped.

**Check each PR's title names the new tag.** `scripts/update_step.sh` force-pushes the `update-cli` branch, so an older `update-cli` PR that is still open gets the new bump under its old title. Retitle it before merging.

```bash
# For each step repo:
gh pr review --approve --repo <REPO> <PR_NUMBER>
gh pr merge --squash --auto --repo <REPO> <PR_NUMBER>
```

Always wait for CI to pass. Use `--squash` (merge commits are not allowed on these repos).

### 8. Create step GitHub releases

Create GitHub releases for whichever of the six step repos the user actually wants to release (default: **Gradle step** + **Xcode step**; **React Native features step** when the CLI change is RN-relevant; **Bazel step** when the CLI change is Bazel-relevant or it has fallen behind; **Gradle mirrors step** when its CLI bump matters for pinned-version users or it has fallen behind). The **Gradle features step** does not have a GitHub release flow yet — skip it. The **Gradle mirrors step** has its own 0.x release flow — cut a 0.x release after its bump PR merges.

- These **can** be marked as "latest"
- Follow the format of existing releases for release notes — only include "## What's Changed" with bullet points (changelog is added automatically)
- **Version numbering: the step version bump should match the CLI version bump.** Patch CLI bump → patch step bump. Minor CLI bump → minor step bump.
- For step repos that don't release for every CLI version (currently the RN features step), the changelog should note the headline change for this release **and** mention any intervening CLI versions that are being picked up at the same time — readers should be able to tell what they're getting.
- Check the latest existing release tag in each repo to determine the next version. ⚠ **For the two dual-line repos below this is a trap:** `gh release list` sorts by date and marks the newest tag `Latest`, so a `0.x` tag shows up *above* `1.x` and reading the top line hands you a `0.x` number for a release you are about to target at `main`. Determine the next version **per line**, not from the top of the list.
- The user may explicitly scope the release to a subset of step repos ("only release xcode and rn-features"). Honor that — do not release the others. Merging their auto-update PRs is still fine and expected (keeps the dependency current); skipping is only about the GitHub release / steplib PR.

#### ⚠ Xcode + React Native steps: cut TWO releases each (1.x and 0.x)

Since 2026-09-22 the Xcode and React Native steps have **two live major lines**, and a release must cut **both** or pinned customers silently go stale:

| Repo | current line | deprecated line |
|---|---|---|
| `bitrise-step-activate-build-cache-for-xcode` | `1.x` from `main` | `0.x` from branch `0.x` |
| `bitrise-step-activate-react-native-features` | `1.x` from `main` | `0.x` from branch `0.x` |

Why both: these steps only ever had a `0.x` major, so the intuitive `activate-build-cache-for-xcode@1` pin failed at **step preparation**, which is `is_skippable: false` and kills the whole build (Yuno burned the first 7 builds of a trial on it). `1.0.0` fixes that. But ~20 workspaces / ~19k builds a quarter pin bare `@0`, and these steps are the CLI delivery channel for pinned-version customers — so dropping `0.x` would trade a loud failure for silent staleness.

Process per release, for each of these two repos.

**First, find how far behind each line is — never assume it is one commit.** The auto-update PR (step 7) only ever targets `main`, so `0.x` receives *nothing* automatically and drifts by one commit per CLI release. `1.x` drifts too whenever a release skips it:

```bash
# what CLI version each line actually pins (xcode: step.sh, RN: step/cli.go)
git fetch origin
git show origin/main:step.sh | grep -oE 'v3\.[0-9]+\.[0-9]+' | head -1
git show origin/0.x:step.sh  | grep -oE 'v3\.[0-9]+\.[0-9]+' | head -1
```

Do not use `git log origin/0.x..origin/main` (or the compare API) to count what `0.x` is missing: every earlier bump was cherry-picked onto `0.x` with a different SHA, so it lists every main commit since the branches diverged (27 on both repos in v3.19.5) even when only one bump is missing. Compare the pins, then cherry-pick only the `feat: update CLI to release` commits for versions `0.x` does not pin yet, oldest first.

If the two pins differ by more than the release you are cutting, the previous release skipped a line — say so in the release notes and pick the version bump from the *content* being shipped, not from the CLI's bump.

```bash
# deprecated line — cherry-pick every missing CLI bump onto 0.x, oldest first
git checkout 0.x && git cherry-pick -x <oldest-missing> [<next> ...] && git push origin 0.x
# current line, from main
gh release create <next-1.x> --repo <REPO> --target main --latest --notes "..."
# deprecated line — --target 0.x is NOT optional (see assertion below)
gh release create <next-0.x> --repo <REPO> --target 0.x --notes "..."
```

**Then assert each tag landed on the branch you meant.** `gh release create` silently defaults to the default branch when `--target` is omitted — it does not warn, and the resulting tag looks completely healthy everywhere downstream, including the step-10 spec check. This is how `activate-build-cache-for-xcode-0.27.0` and `activate-build-cache-for-react-native-0.21.0` were both cut from `main`, shipping `@0` users main's code with no deprecation notice while `1.x` silently sat a full CLI minor behind for two releases:

```bash
git fetch origin '+refs/tags/*:refs/tags/*' '+refs/heads/*:refs/remotes/origin/*'
for t in <next-1.x> <next-0.x>; do
  sha=$(git rev-list -n1 $t)
  echo "$t -> ${sha:0:8} on-main=$(git merge-base --is-ancestor $sha origin/main && echo yes || echo no)" \
       "on-0.x=$(git merge-base --is-ancestor $sha origin/0.x && echo yes || echo no)"
done
# REQUIRED: 1.x → on-main=yes on-0.x=no  |  0.x → on-main=no on-0.x=yes
```

A `0.x` tag with `on-main=yes` is wrong even though nothing downstream will complain. Delete the tag and release, and re-cut with `--target 0.x`.

The `0.x` branch carries the deprecation commits and **must keep them — never fast-forward `0.x` to `main`.** They are the only thing that distinguishes the branch, and a cherry-pick that drops them silently un-deprecates the line. Two channels, both `0.x`-only:

- **runtime** — `feat: deprecate the 0.x line in favour of @1` prints a notice from `step.sh` (xcode) / `main.go` (RN). Reaches anyone still building, including exact-pinned old versions, but only in the build log.
- **UI** — the `⚠️ DEPRECATED` prefix on `step.yml`'s `summary` and the notice at the top of its `description`. `summary`/`description` are **version-level** in the spec, unlike `info.removal_date`/`deprecate_notes` (which is step-level and would flag `1.x` too — that is why the official deprecation mechanism cannot be used here). Renders on the step page, in the workflow editor's step picker, and in the auto-generated README. Reaches bare `@0` pins, which resolve to the newest `0.x`; it does **not** reach exact-pinned old versions, hence both channels.

Because they are version-level, the UI notices only ship when a **new 0.x version is released from the `0.x` branch** — a `0.x` tag cut from `main` delivers neither.

Do not hand-edit `README.md`: `generate_readme` (in each repo's `bitrise.yml`) rebuilds it from `step.yml`.

Both lines produce their own steplib PR (e.g. `activate-build-cache-for-xcode-1.1.0` and `-0.28.0`), so step 9 has twice as many PRs and step 10 twice as many queued deploys — budget for it.

**Ending the deprecation:** once `@0` usage is negligible, stop cutting `0.x`, delete this subsection, and delete the `0.x` branches. Check current usage with `mrt_product.build_steps` filtered to `step_version = "0"`.

### 9. Merge steplib PRs

After the step releases, PRs appear in `bitrise-io/bitrise-steplib` for each released step. They may need a rebase.

⚠ **steplib PR titles use the step's steplib ID, NOT its GitHub repo name — and TWO steps' names differ.** The steplib PR title is `<steplib-id>-<version>`. For most steps the id matches the repo, but two do NOT: the Gradle step's repo is `bitrise-step-activate-gradle-remote-cache` while its steplib id is **`activate-build-cache-for-gradle`**, and the React Native step's repo is `bitrise-step-activate-react-native-features` while its steplib id is **`activate-build-cache-for-react-native`**. So their steplib PRs are titled `activate-build-cache-for-gradle-<version>` and `activate-build-cache-for-react-native-<version>` — NOT `activate-gradle-remote-cache-…` / `activate-react-native-features-…`. If you search/poll for the wrong name the PR looks "missing" when it is in fact open (this cost ~40 min on the v3.2.2 release). To get a step's true steplib id, read the `Step id found:` line in its `release` build log (the `step-id-finder` step). The six repo → steplib-id mappings:

| GitHub repo | steplib PR id |
|---|---|
| `bitrise-step-activate-gradle-remote-cache` | **`activate-build-cache-for-gradle`** |
| `bitrise-step-activate-build-cache-for-xcode` | `activate-build-cache-for-xcode` |
| `bitrise-step-activate-gradle-mirrors` | `activate-gradle-mirrors` |
| `bitrise-step-activate-react-native-features` | **`activate-build-cache-for-react-native`** |
| `bitrise-step-activate-gradle-features` | `activate-gradle-features` |
| `bitrise-step-activate-build-cache-for-bazel` | `activate-build-cache-for-bazel` |

⚠ **Steplib PRs opened by `bitrise-coresteps-bot` wait for a build-request approval** on the steplib controller app; until then their CI sits at "Waiting for approval" and the PR never becomes mergeable. List the pending requests and approve only this release's PRs (the list also holds other people's):

```bash
curl -sS -H "Authorization: $BITRISE_PAT" \
  "https://api.bitrise.io/v0.1/apps/4320df4cdbe4bf24/build-requests" | python3 -c "
import sys,json
for r in json.load(sys.stdin)['data']: print(r['slug'], r['pull_request_url'])"
curl -sS -X PATCH -H "Authorization: $BITRISE_PAT" -H "Content-Type: application/json" \
  -d '{"is_approved":true}' "https://api.bitrise.io/v0.1/apps/4320df4cdbe4bf24/build-requests/<slug>"
```

**Merge each steplib PR as soon as it is individually MERGEABLE — do not batch-wait for all of them.** They appear and become mergeable at different times; gating on "all N present" stalls the whole release behind the slowest one (and behind any name-matching mistake above).

```bash
gh pr review --approve --repo bitrise-io/bitrise-steplib <PR_NUMBER>
gh pr merge --squash --auto --repo bitrise-io/bitrise-steplib <PR_NUMBER>
```

Always wait for CI to pass — never bypass branch protection. The steplib repo requires squash merges (merge commits are blocked).

### 10. Verify the steplib version was published (⏳ SLOW — budget ~1h for a full batch)

⚠ **Tell the user up front that this step is a long wait.** Merging a steplib PR triggers a `deploy` build on **`tooling-steplib-controller [STEPLIB]`** (app `4320df4cdbe4bf24`, owned by Bitrise #Steps) which regenerates the spec every build resolves `@<major>` against. Those deploys are **serialized — one at a time, ~7–22 min each** (`pr_audit` builds are unaffected and start instantly). Merging four steplib PRs within a couple of minutes therefore queues four deploys back to back, and the last one waits out all the others.

**The tail of a burst can be silently dropped.** A queued build that has not started within 60 minutes is killed by the idle reaper (`Idle Build: Build hasn't been started or updated since more than 60 minutes ago`), nothing retries it, and the spec keeps whatever the last *successful* deploy published — while PR merged / tag cut / steplib PR merged all still read green. The **last-merged step is the one at risk**, because its deploy sits at the back of the queue.

v3.6.2 hit this exactly: seven deploys were queued from ~13:02, `activate-build-cache-for-react-native-0.14.2` merged at 13:18:51, and its deploy (#6094) was reaped at 14:20:45 — **71 seconds** before the deploy ahead of it finished at 14:21:56. The spec stayed at 0.14.1 and a customer on `@0` was still resolving CLI 3.6.1 seventeen hours later.

Check the deploy queue (watch `queue_wait` against the 60-minute limit, and any `abort_reason`):

```bash
curl -sS -H "Authorization: $BITRISE_PAT" \
  "https://api.bitrise.io/v0.1/apps/4320df4cdbe4bf24/builds?limit=12" | python3 -c "
import sys,json,datetime
def p(t): return datetime.datetime.fromisoformat(t.replace('Z','+00:00')) if t else None
for b in sorted(json.load(sys.stdin)['data'], key=lambda b: b['build_number']):
    tr,sa=p(b.get('triggered_at')),p(b.get('started_on_worker_at'))
    wait=f'{(sa-tr).total_seconds()/60:.1f}m' if (sa and tr) else 'NOT STARTED'
    print(b['build_number'], b['status_text'], b.get('triggered_workflow'), 'wait='+wait, b.get('abort_reason') or '')"
```

Then verify the published artifact — this is the only check that proves delivery. Read the StepLib API (`steplib.bitrise.io/api/v2`): it is the last thing `deploy` uploads, after the spec files, so a new version there means the whole deploy ran.

```bash
for id in activate-build-cache-for-gradle activate-build-cache-for-xcode activate-build-cache-for-react-native activate-gradle-mirrors activate-build-cache-for-bazel; do
  curl -fsS https://steplib.bitrise.io/api/v2/index/steps/$id/latest.json | python3 -c 'import json,sys; d=json.load(sys.stdin); print(d["step_id"], "latest="+d["latest"], "by_major="+json.dumps(d["latest_by_major"]))'
done
```

`latest_by_major` lists the newest published version in each major, so check the entry for the major you released (`"0"` for a `0.x` release), not only `latest`. One small request per step, cached for 60 seconds. Do not read `slim-spec.json.gz` for this: it is cached for 4 hours, and the old `bitrise-steplib-collection` S3 copy is no longer updated.

If a version is missing, re-trigger `deploy` on `master` at that steplib squash-merge commit (master HEAD if it merged last). It is idempotent — it regenerates from master — and on an empty queue it **starts immediately** and takes ~20 min, so this recovery is quick. Then re-check the API.

Step 9 says to merge each steplib PR as soon as it is mergeable, which is right for throughput but is what creates this queue. Keep doing that, then always come back and verify the published version — or stagger the last merge if a deploy backlog is already visible.

## Flaky E2E tests — cache hit rate

The CLI repo's `features-e2e` pipeline includes cache hit rate assertions. If a test (e.g., `feature-e2e-gradle-7` or `feature-e2e-gradle-bitwarden`) fails with `cacheHitRate: want != 0, got 0`, it's likely because the cache items were evicted since the last run, or because of co-located caches across multiple data centers (builds may land on a different DC than the one that has the warm cache). **Keep rebuilding the failed workflows** — it may take 2-3 attempts to get a green build. This is not a real failure.

## Auto-update scripts

- Gradle plugins repo: `/scripts/`
- CLI repo: `https://github.com/bitrise-io/bitrise-build-cache-cli/tree/main/scripts`
- Step CI: Uses the unified Bitrise CI app `48fa8fbee698622c` — just wait for the auto-update PR and steplib PR.
