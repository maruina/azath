# Hosted Renovate and autorelease implementation plan
> Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Move azath to the hosted Renovate app and publish releases automatically from conventional commits via semantic-release, keeping goreleaser as the only release publisher.
**Smallest user-feedback slice:** Hosted Renovate opens dependency PRs from `renovate.json` while the self-hosted workflow no longer exists.
**Out of scope:** Installing the Renovate GitHub app, pushing the one-time `v0.0.0` baseline tag, deleting the `RENOVATE_TOKEN` secret, and closing or adopting open Renovate PRs #13 and #14; these are operator actions outside the task commits. No changes to goreleaser packaging, changelog filters, or CI workflows other than `release.yml`. No changes to Renovate update semantics beyond the mechanical config migration.
**Architecture:** `release.yml` runs only on pushes to `main`. semantic-release analyzes the conventional commits, computes the next semver, and pushes the `v` tag; the same job then runs the existing goreleaser and asset-assertion steps when a release was published. Merging a pull request is the only release action, and a hand-pushed tag runs no workflow and publishes nothing. The hosted Renovate app reads the migrated root `renovate.json`; the self-hosted workflow and JS config are deleted.
**Tech stack:** GitHub Actions, cycjimmy/semantic-release-action, semantic-release (commit-analyzer, release-notes-generator), GoReleaser, Renovate hosted app, JSON config.

## Source and decisions
The user requested hosted Renovate ("Azath is a public repository and should run public renovate, not self-hosted") and autorelease "with the same approach we did in docker-garmindb and go-infrabin". docker-garmindb contributes only the hosted-Renovate shape; go-infrabin is the autorelease precedent (`cycjimmy/semantic-release-action@v8` on push to the default branch, gated steps). The user then reviewed the plan and decided to drop the manual tag release path: releases happen only by merging a pull request, and a one-time `v0.0.0` tag provides the version baseline. This plan records those decisions as accepted:

- D1: The first published release must be `v0.1.0`, not `v1.0.0`. The repository has no tags, and semantic-release has no separate initial version: with no previous release it analyzes the whole history, reads the `fix` and `fix(deps)` commits already on `main`, and reports `There is no previous release, the next release version is 1.0.0`. A one-time `v0.0.0` tag pushed before this plan's PR merges gives semantic-release the baseline it lacks, so that merge run sees only the PR's `ci:`/`docs:` commits and releases nothing, and the first qualifying merge publishes `v0.1.0`. The seed publishes no release because `release.yml` has no tag trigger. semantic-release keeps no 0.x special case: a breaking change after `v0.1.0` publishes `v1.0.0`.
- D2: `chore(deps)` merges (Renovate automerges) do not create releases. The default angular commit-analyzer release rules (feat → minor, fix/perf/revert → patch, breaking → major, chore → no release) give this behavior; go-infrabin's `chore` → patch releaseRule is rejected. The angular preset parses the header with `^(\w*)(?:\((.*)\))?: (.*)$`, which rejects the `!` marker, so a `feat!` or `fix!` commit matches no rule and releases nothing at all. D3 adds `parserOpts.breakingHeaderPattern` so the repository's `!` convention reaches the `{breaking: true, release: "major"}` rule.

## Learning lookup
`Datadog/Learnings.md` returned two sections ("Enumerate every versioned surface before scoping Renovate or promotion", "Renovate pins digests only through the docker datasource; Helm charts stay version-only"), both from ddoghq/k8s-release-mgmt-resources. They concern custom-manager surface inventories and digest pinning for cluster manifests; azath's versioned surfaces are already inventoried in the existing custom managers, and no digest pinning is added, so neither changes this design.

## Skills loaded and used
| Skill | Source | Why loaded | How used |
|---|---|---|---|
| skill-loader | prompt-required | Lifecycle | Routed planning guidance and provenance |
| feature-worktree | prompt-required | Writes and commits | Created `maruina/renovate-hosted-autorelease` worktree from `origin/main` |
| learning-lookup | prompt-required | Planning decisions | Read `Datadog/Learnings.md`; no material guidance applied |
| write | skill-loader | Plan prose | Precise contracts, no invented rationale |
| codebase-research | agent-selected | CI/release area | Traced `renovate.js`, `renovate.yml`, `release.yml`, `.goreleaser.yml`, and the go-infrabin/docker-garmindb references before writing |

## Planning alignment brief
Source of truth: this conversation (hosted Renovate request, autorelease request, the decision to drop manual tag releases, and the `v0.0.0` baseline decision) plus the repository's existing release automation.

Scope classification: Medium. Two bounded CI slices with operator follow-ups; affects release behavior of a public repository but touches no Go code, no secrets in-repo, and no runtime behavior.

Implementation strategy: mechanical Renovate config migration plus a release workflow that mirrors the go-infrabin single-job pattern. semantic-release computes the version and pushes the tag; goreleaser publishes when a release was published.

Smallest user-feedback slice: Task 1 alone — hosted Renovate runs from the migrated config with the self-hosted workflow gone.

Design-to-code mapping:
- Hosted Renovate config → `renovate.json` (full migrated config), delete `renovate.js`, delete `.github/workflows/renovate.yml`
- Autorelease version computation and tagging → `.releaserc.json` + semantic-release step in `.github/workflows/release.yml`
- Release publication → existing goreleaser and asset-assertion steps in `.github/workflows/release.yml`, gated on `new_release_published`
- Operator documentation → `docs/releasing.md`, `AGENTS.md`

Existing patterns and ADRs to preserve: Conventional Commits; goreleaser changelog filters (`^chore\(deps\):`, `^ci:` excluded from notes); SHA-pinned actions with version comments; tag-driven goreleaser release with exact asset assertion; `permissions: contents: write` already in `release.yml`; the go-infrabin job shape, which runs goreleaser at the branch checkout directly after semantic-release with neither `GORELEASER_CURRENT_TAG` nor an extra tag fetch, because semantic-release creates the tag in the same working copy.

Alternatives considered:
- Separate `autorelease.yml` pushing the tag so `release.yml` fires on it — benefit: cleaner separation; rejected because a tag pushed with `GITHUB_TOKEN` does not trigger another workflow, so it would require a PAT or `repository_dispatch` plumbing.
- Keep `@semantic-release/github` so semantic-release publishes the release (go-infrabin parity) — benefit: fewer moving parts in the workflow; rejected because goreleaser would then share release-notes ownership with semantic-release and duplicate or overwrite notes.
- Keep the manual tag trigger beside the branch trigger — benefit: operators keep `git tag` and `git push origin vX`; rejected by the user. It forces the release tag to be resolved in three places from two sources (gate, goreleaser, assertion), and it needs a retry path for a tag pushed without assets.
- Use a PAT (`RENOVATE_TOKEN`) to push the release tag — benefit: cross-workflow tag triggers work; rejected because it adds a long-lived secret dependency for release.
- Release on every Renovate automerge (`chore` → patch, go-infrabin behavior) — benefit: binaries always current; rejected per D2: azath releases should reflect behavior changes.
- Rely on the `BREAKING CHANGE:` footer alone and stop using `!` in commit subjects — benefit: no parser override, and the angular preset already reads that footer; rejected because `main` history and `.goreleaser.yml` both use the `!` marker, so the convention would split between the release notes and the version bump.
- Retry a failed publish through a `workflow_dispatch` tag input — benefit: exact re-publish of the same version; rejected because a plain workflow re-run publishes nothing (semantic-release sees its own tag as the last release and finds no new commits), and adding the input keeps manual machinery that D6 removes.

Proposed vertical slices:
1. Hosted Renovate switch — **Blocked by:** None — **Delivers:** dependency PRs produced by the hosted app from `renovate.json`; self-hosted workflow and JS config deleted, no stale references
2. Autorelease — **Blocked by:** None (independent of slice 1) — **Delivers:** merges of `feat`/`fix` commits to `main` produce a tagged goreleaser release without any manual tag or dispatch

Validation strategy and test seams:
- Renovate config → `renovate-config-validator` from the last pinned Renovate version (`43.263.9`; the self-hosted workflow ran the `renovate` binary from that same package), plus absence checks for deleted files and stale references
- Workflow syntax → `actionlint` (installed at `~/go/bin/actionlint`)
- semantic-release config, version computation, tag creation, and tag push → `npx -y semantic-release@25.0.9` in a scratch clone whose `origin` is `file:///tmp/azath-release-remote.git` and whose checked-out branch is `main`. The `file://` form is required: the release-notes-generator builds a compare URL from `repositoryUrl` and throws `ERR_INVALID_URL` for a bare filesystem path. Four cases, all verified: a `feat` commit after the `v0.0.0` seed reports `v0.1.0`; a `--no-ci` run creates and pushes that tag; a `ci:`-only commit releases nothing; a `feat!` commit after `v0.1.0` reports `v1.0.0`. A file-based remote avoids the push credentials the real remote would require.
- goreleaser config → `goreleaser check` (unchanged config)
- End-to-end workflow behavior → the first post-merge run; recorded as a validation limit with a watch step in Rollout

Validation limits:
- Local checks cannot execute the Actions runner, so the `on: push` trigger wiring and the step gating are first exercised post-merge. The scratch clone establishes tag creation and tag push, and `.github/workflows/ci.yml` already runs `goreleaser check`, `goreleaser release --snapshot --clean`, and the archive assertion on every pull request. The remaining gap is accepted and observed in the Rollout watch step; Task 4 records it.
- The scratch clone proves the tag push mechanics, not GitHub credential handling: `git push` there uses a file remote, so the `GITHUB_TOKEN` push path is first exercised on the post-merge run.
- `renovate-config-validator` validates the schema, not the hosted app's behavior; the app's first run is the real evidence.
- `actionlint` and the other config checks cannot detect a missing `parserOpts.breakingHeaderPattern`, because the failure happens when semantic-release parses commits at runtime. The scratch-clone `feat!` case is the only check for it; without the option a `feat!` merge releases nothing.

Assumptions, confirmed/rejected decisions, and risks:
- Confirmed by execution and source: `semantic-release` core creates the tag with `git tag` and pushes it with `git push --tags` before the publish plugins run, and `publish` is not a required plugin. With no previous release it publishes `1.0.0` regardless of commit types. A `feat!` commit produces no release under the angular preset and a major release once `parserOpts.breakingHeaderPattern` is set.
- Assumption: the open PRs #13/#14, authored by `maruina` from the self-hosted run with `renovate/` branch names, may not be adopted by the hosted app; the deterministic path is closing them and letting the app recreate (Rollout).
- Risk: the `v0.0.0` seed tag is missing when this plan's PR merges. That merge run analyzes the untagged history, finds the existing `fix` and `fix(deps)` commits, and publishes `v1.0.0`. Stop condition: `git ls-remote --tags origin v0.0.0` must print the tag before the merge.
- Risk: goreleaser or the asset assertion fails after semantic-release pushed the tag. The tag then exists without a complete release. Recovery is a `fix:` merge, which publishes the next patch version; the failed tag and any partial release are cleaned up with `gh release delete v<version>` and `git push --delete origin v<version>`.
- Risk: `parserOpts.breakingHeaderPattern` is dropped during a later edit. A `feat!` or `fix!` commit then releases nothing, and the merge still looks successful. The scratch-clone `feat!` case and the `!` scenarios below guard it.
- Risk: two `main` pushes race the release job; mitigated with a `concurrency` group that does not cancel in progress.

## Implementation contract
| Component | Files | Responsibility | Verification |
|---|---|---|---|
| Renovate config | `renovate.json` (rewrite), `renovate.js` (delete), `.github/workflows/renovate.yml` (delete) | Hosted app reads migrated config; self-hosted path removed | `renovate-config-validator`, `actionlint`, stale-reference grep |
| Release workflow | `.github/workflows/release.yml` | `push: branches: [main]` trigger, semantic-release step, goreleaser and asset assertion gated on `new_release_published` | `actionlint`, scratch-clone run, first post-merge run |
| Release versioning | `.releaserc.json` | Commit analysis including the `!` breaking marker, note generation, tag format | scratch-clone `semantic-release` run, dry-run and real |
| Documentation | `docs/releasing.md`, `AGENTS.md` | Merge-driven release path, seed tag, recovery, operator actions | Reviewer check |

Key decisions: D1–D2 above, plus:
- D3: semantic-release plugins are exactly `@semantic-release/commit-analyzer` and `@semantic-release/release-notes-generator`, and the analyzer carries `parserOpts.breakingHeaderPattern` set to `^(\w*)(?:\((.*)\))?!: (.*)$`. That option makes the repository's `!` marker reach the default `{breaking: true, release: "major"}` rule; it is verified to produce a major release for a `feat!` commit and to produce no release when removed. Tag creation is semantic-release core behavior; no GitHub release is published by semantic-release, so goreleaser remains the sole release publisher with its existing note format.
- D4: mechanical config migration — keep `extends` (`config:best-practices`, `default:automergeMinor`, `helpers:pinGitHubActionDigests`), `gitAuthor`, `semanticCommits`, `labels`, `rebaseWhen: conflicted`, `rangeStrategy: bump`, `minimumReleaseAgeBehaviour: creation-date-not-required`, `vulnerabilityAlerts`, the three `packageRules`, and the two golangci-lint `customManagers` verbatim (JSON, comments removed); drop the two `customManagers` that pin `RENOVATE_VERSION` and `NODE_VERSION` because their `managerFilePatterns` target the deleted workflow; add one `customManager` that tracks the new `semantic_version` pin in `.github/workflows/release.yml` (`customType: "regex"`, `managerFilePatterns: [".github/workflows/release.yml"]`, `matchStrings: ["semantic_version:\\s*\"?(?<currentValue>[^\"\\n]+)\"?"]`, `depNameTemplate: "semantic-release"`, `datasourceTemplate: "npm"`) so that pin is updated like the golangci-lint pins.
- D5: pin the semantic-release action by commit SHA with a `# v8.1.4` comment, read with `gh api repos/cycjimmy/semantic-release-action/git/ref/tags/v8.1.4 --jq .object.sha`. Pin the `semantic_version` input to `25.0.9`. semantic-release `26.0.1`, the npm `latest` when this plan was written, declares `engines.node: ">=26.13"` and depends on `@semantic-release/core@1.0.0-beta.13`, while the action runs on `node24` and bundles `semantic-release ^25.0.9`; version `25.0.9` declares `engines.node: "^22.14.0 || >= 24.10.0"`.
- D6: releases happen only from a merge to `main`. `release.yml` has no `push: tags` trigger and no `workflow_dispatch`, so operators do not tag by hand and a hand-pushed tag publishes nothing. This keeps the workflow a near-verbatim copy of the go-infrabin release job.

Implementation constraints:
- Do not change `.goreleaser.yml`; the changelog filter already excludes `chore(deps)` and `ci` commits from notes, which stays correct because D2 means those commits also do not release.
- Do not add a `push: tags` trigger, a `workflow_dispatch` trigger, `GORELEASER_CURRENT_TAG`, or a tag fetch. semantic-release creates the tag in the same working copy before goreleaser runs, and `fetch-depth: 0` already fetches tags.
- Gate the goreleaser and asset-assertion steps on `steps.semantic.outputs.new_release_published == 'true'`, the go-infrabin condition.
- Read the published tag for `gh release view` from `steps.semantic.outputs.new_release_git_tag`. An empty value fails the step visibly, which is the intended fail-closed behavior.
- Rewrite the `release.yml` header comment: it currently describes a tag-driven release and a `git tag` / `git push origin` sequence that no longer triggers anything.
- `release.yml` keeps `permissions: contents: write` (semantic-release needs it to push the tag) and runs on `ubuntu-latest`.

Security and observability requirements:
- No new secrets. `GITHUB_TOKEN` suffices for semantic-release and goreleaser; do not reference `RENOVATE_TOKEN`.
- Failures fail closed: semantic-release errors fail the job and publish nothing; goreleaser or the asset assertion failing after a tag still fails the job visibly.
- The existing workflow is the observability surface; add no alerting.

Failure modes to handle:
- semantic-release finds no release type since the last tag → job succeeds, no tag, no release (expected steady state for `ci`/`docs`/`chore`/`test`/`style` merges).
- semantic-release cannot determine a version (malformed commits) → job fails; fix the commit history, no partial state to clean beyond the absence of a tag.
- goreleaser or the asset assertion fails after the tag was pushed → the tag exists without a complete release, and re-running the workflow publishes nothing because semantic-release sees that tag as the last release. Recovery is to fix the cause and merge a `fix:` commit, which publishes the next patch version. Clean up the failed attempt with `gh release delete v<version>` if a partial release exists and `git push --delete origin v<version>` to drop the unusable tag.
- A contributor pushes a tag by hand → no workflow runs, no release is published, and the tag becomes the new semantic-release baseline. Document that tags are workflow output only.

Rollout and rollback (owner: user):
1. Push the baseline tag on the current `main` before merging: `git tag v0.0.0 && git push origin v0.0.0`, then confirm with `git ls-remote --tags origin v0.0.0`. The tag publishes no release because `release.yml` has no tag trigger, and it must exist first: without it the merge run analyzes the untagged history, finds the existing `fix` commits, and publishes `v1.0.0`.
2. Merge this PR. Its commits are `ci:`/`docs:`, and with the seed in place the merge run releases nothing.
3. Install the Renovate GitHub app on `maruina/azath` after the merge, so its first cycle reads the migrated `renovate.json` instead of the `$schema`-only stub.
4. Watch the next hosted Renovate cycle: confirm PRs come from the app and carry the D4 automerge rules; close #13 and #14 if not adopted, letting the app recreate them.
5. Delete the unused `RENOVATE_TOKEN` secret (`gh secret delete RENOVATE_TOKEN -R maruina/azath`).
6. Watch the first release run on the next qualifying merge to `main`: expect a `v*` tag, a goreleaser release, and exactly the four asserted assets.
Rollback: revert the commits; restore `.github/workflows/renovate.yml`, `renovate.js`, and `RENOVATE_TOKEN` only if resuming self-hosted Renovate operation. Reverting the release commits leaves existing tags and releases in place.

Test strategy: no test framework applies (no Go code). The highest deterministic interfaces are the validator, `actionlint`, the scratch-clone semantic-release run, and `goreleaser check`, which CI already runs with the snapshot build and archive assertion. The narrow failing-command pattern does not apply; Tasks 1–2 run these checks before and after edits.

## Requirements and acceptance
### Requirement: hosted Renovate runs from the migrated config
The repository SHALL contain a single root `renovate.json` with the migrated automerge and custom-manager configuration, and SHALL NOT, outside `plans/`, contain `renovate.js`, `.github/workflows/renovate.yml`, or any reference to `RENOVATE_TOKEN`.

#### Scenario: config validates and self-hosted path is gone
- GIVEN the worktree with Task 1 applied
- WHEN `npx -y renovate@43.263.9 renovate-config-validator` runs in the repository root
- THEN validation exits 0, `renovate.js` and `.github/workflows/renovate.yml` do not exist, and `grep -RIn "RENOVATE_TOKEN\|renovate.js\|renovate.yml" --exclude-dir=.git --exclude-dir=plans .` prints nothing

### Requirement: qualifying merges release automatically
The system SHALL, on a push to `main` containing at least one `feat`, `fix`, `perf`, `revert`, or breaking commit since the last tag, compute the next semver, push a `v`-prefixed tag, and publish a goreleaser release with exactly the asserted assets.

#### Scenario: feature merge releases
- GIVEN `main` with the `v0.0.0` baseline tag and a new `feat` commit
- WHEN the merge lands on `main`
- THEN semantic-release reports a published release, tag `v0.1.0` points at `HEAD`, and goreleaser publishes `install.sh`, `checksums.txt`, `azath_linux_amd64.tar.gz`, and `azath_linux_arm64.tar.gz`

#### Scenario: non-release merges do not release
- GIVEN `main` whose only commits since the last tag are `ci`, `docs`, `chore`, `test`, or `style`
- WHEN the merge lands on `main`
- THEN no tag is created, no release is published, and the job succeeds

#### Scenario: breaking change releases a major version
- GIVEN `main` with tag `v0.1.0` and a new `feat!` commit
- WHEN the merge lands on `main`
- THEN semantic-release computes `v1.0.0` and goreleaser publishes it

#### Scenario: the `!` marker is parsed
- GIVEN a `feat!` commit in the scratch clone
- WHEN `npx -y semantic-release@25.0.9 --dry-run` runs
- THEN the analyzer reports release type `major` for that commit, not `no release`

#### Scenario: baseline tag sets the first version
- GIVEN the scratch clone with the real history, the `v0.0.0` seed tag, and a `feat` commit after the seed
- WHEN `npx -y semantic-release@25.0.9 --dry-run` runs
- THEN it reports `v0.1.0`, not `v1.0.0`

### Requirement: hand-pushed tags publish nothing
`release.yml` SHALL NOT run for a `v*` tag push, so a tag that an operator creates by hand publishes no release and only the workflow creates release tags.

#### Scenario: manual tag push
- GIVEN any `v*` tag pushed to `origin`
- WHEN no push to `main` accompanies it
- THEN no workflow run starts for the tag and no release is published for it

### Requirement: documentation reflects the merge-driven release
`docs/releasing.md` SHALL describe the merge-driven path, the `v0.0.0` baseline, the `chore(deps)` rule, the failed-publish recovery, and that tags are workflow output only; `AGENTS.md` SHALL note the automatic release behavior where it documents release validation.

#### Scenario: doc review
- GIVEN the documentation task applied
- WHEN a reviewer reads `docs/releasing.md` and `AGENTS.md`
- THEN the merge-driven path, the baseline tag, the recovery, and the no-hand-tagging rule are stated with exact commands

#### Scenario: no stale tag-driven instructions remain
- GIVEN the documentation task applied
- WHEN `grep -n "Choose an unused" docs/releasing.md` runs
- THEN it prints nothing, because the manual version-selection section is gone

---

## Execution tasks

### Slice 1: Hosted Renovate switch
User feedback delivered: dependency PRs produced by the hosted Renovate app.

### Task 1: Migrate Renovate to the hosted app
**Delivers:** root `renovate.json` with the full migrated config, including the `semantic_version` tracker; `renovate.js` and the self-hosted workflow deleted; no stale references.
**Blocked by:** None
**Traces to:** Requirement: hosted Renovate runs from the migrated config; user request for public renovate
**Files:** `renovate.json`, `renovate.js` (delete), `.github/workflows/renovate.yml` (delete)

- [x] Rewrite `renovate.json` with the fields, rules, and four `customManagers` listed in D4, converted mechanically from `renovate.js`.
- [x] Delete `renovate.js` and `.github/workflows/renovate.yml`.
- [x] Run `npx -y renovate@43.263.9 renovate-config-validator`; expect exit 0.
- [x] Run `actionlint`; expect no issues.
- [x] Run `grep -RIn "RENOVATE_TOKEN\|renovate.js\|renovate.yml" --exclude-dir=.git --exclude-dir=plans .`; expect no output.
- [x] Commit with `ci: switch to hosted Renovate app`.

### Slice 2: Autorelease
User feedback delivered: merges of qualifying commits to `main` produce a release without any manual tag.

### Task 2: Add autorelease to the Release workflow
**Delivers:** `.releaserc.json` and a rewritten `release.yml` that releases only from pushes to `main`.
**Blocked by:** None
**Traces to:** Requirements: qualifying merges release automatically; hand-pushed tags publish nothing; decisions D1–D6
**Files:** `.releaserc.json`, `.github/workflows/release.yml`

- [x] Create `.releaserc.json` with `branches: ["main"]`, `tagFormat: "v${version}"`, and `@semantic-release/release-notes-generator`, and configure `@semantic-release/commit-analyzer` with `parserOpts.breakingHeaderPattern` set to `^(\w*)(?:\((.*)\))?!: (.*)$` (D3). The pattern is a JSON string, so each backslash is doubled in the file.
- [x] Replace the `push: tags: ['v*']` trigger with `push: branches: [main]` and add a `concurrency` group `release` with `cancel-in-progress: false` (D6).
- [x] Add the semantic-release step with `id: semantic`, pinned per D5, with `semantic_version: 25.0.9` and `GITHUB_TOKEN`; it needs no `if:` because the job only runs on `main` pushes.
- [x] Gate the goreleaser and asset-assertion steps on `steps.semantic.outputs.new_release_published == 'true'`; read the tag for `gh release view` from `steps.semantic.outputs.new_release_git_tag`; add no tag fetch, no `GORELEASER_CURRENT_TAG`, and no `workflow_dispatch`.
- [x] Rewrite the workflow header comment for the merge-driven behavior, the `v0.0.0` baseline, and the rule that tags are workflow output only.
- [x] Run `actionlint`; expect no issues.
- [x] Run the scratch-clone check: `git init --bare /tmp/azath-release-remote.git`, `git clone . /tmp/azath-release-check`, then in the clone `git checkout main`, `git remote set-url origin file:///tmp/azath-release-remote.git`, `git push -u origin main`, `git tag v0.0.0 && git push origin v0.0.0`, copy the working-tree `.releaserc.json`, and commit it. Then: a `feat:` commit must dry-run to `v0.1.0`; `npx -y semantic-release@25.0.9 --no-ci` must create and push `v0.1.0` (check with `git -C /tmp/azath-release-remote.git tag -l`); a `ci:`-only commit must release nothing; a `feat!:` commit after `v0.1.0` must dry-run to `v1.0.0`. A bare filesystem remote fails with `ERR_INVALID_URL`, so the `file://` URL is required.
- [x] Run `goreleaser check`; expect the config to validate unchanged.
- [x] Commit with `ci: release automatically from conventional commits`.

### Task 3: Document the release flow and operator actions
**Delivers:** `docs/releasing.md` and `AGENTS.md` describe the merge-driven release, the baseline tag, and the recovery.
**Blocked by:** Task 1, Task 2
**Traces to:** Requirement: documentation reflects the merge-driven release
**Files:** `docs/releasing.md`, `AGENTS.md`

- [x] Rewrite `docs/releasing.md`: remove the `## Publish the tag` section and its `git tag` / `git push origin` commands; describe the merge-driven path (qualifying commits), the `v0.0.0` baseline and the order constraint from D1, `chore(deps)` does not release (D2), the rule that tags are workflow output only, and the failed-publish recovery from a `fix:` merge with optional `gh release delete` and `git push --delete origin`.
- [x] Update `AGENTS.md` release guidance with one durable statement of the automatic release behavior and the rollout watch step.
- [x] Run `grep -n "git tag" docs/releasing.md AGENTS.md`; expect only the `git tag v0.0.0` baseline command and no release-tag instruction.
- [x] Commit with `docs: document hosted Renovate and automatic releases`.

### Task 4: Final verification
**Delivers:** whole-plan acceptance recorded with exact results and the post-merge validation limits named.
**Blocked by:** Task 1, Task 2, Task 3
**Traces to:** all requirements
**Files:** `plans/renovate-hosted-autorelease/plan.md` (evidence section only)

- [x] Re-run `npx -y renovate@43.263.9 renovate-config-validator`, `actionlint`, the scratch-clone semantic-release sequence, and `goreleaser check`; record exact results.
- [x] Run `git diff --check`; expect clean.
- [x] Review the final diff against D1–D6 and all four requirements; record acceptance per scenario and the post-merge watch steps that remain open.

#### Skills loaded and used for the review fixes
| Skill | Source | Why loaded | How used |
|---|---|---|---|
| skill-loader | prompt-required | Review template | Routed skill selection for a Markdown plan target; no language skill matched |
| write | skill-loader | Plan prose | Preserved the reviewed facts while rewriting decisions, requirements, and tasks |
| learning-candidates | skill-loader | Confirmed fixes disproved planned steps | Recorded four candidates in the ledger below |

The review fixes were verified by execution, not inspection: the scratch-clone semantic-release sequence produced the exact versions recorded in Task 2, npm engine metadata resolved the `semantic_version` pin, `renovate@43.263.9` exposes the `renovate-config-validator` binary, and `cycjimmy/semantic-release-action@v8` `action.yml` documents `new_release_git_tag`.

## Execution evidence
### Status
Tasks 1–3 are implemented on this branch as three commits (`ci: switch to hosted Renovate app`, `ci: release automatically from conventional commits`, `docs: document hosted Renovate and automatic releases`), rebased on `main` after PRs #13 and #24 merged. Task 4 evidence below. No push, PR, seed tag, Renovate app installation, or secret deletion was performed yet; the rollout steps remain open as operator actions.

| Check | Exact result |
|---|---|
| `npx -y -p renovate@43.263.9 renovate-config-validator` | Exit 0: `Config validated successfully against 1 file(s)`. The `renovate@43.263.9 renovate-config-validator` form passes the argument as a repository name and fails; the bin must run through `-p`. |
| `actionlint` | Exit 0, no issues. |
| `grep -RIn "RENOVATE_TOKEN\|renovate\.js\|renovate\.yml" --exclude-dir=.git --exclude-dir=plans .` | No output. |
| `goreleaser check` | Exit 0: `1 configuration file(s) validated`. |
| `git diff --check` | Exit 0. |
| Scratch clone: `feat` after `v0.0.0` seed, dry run | `The next release version is 0.1.0`. |
| Scratch clone: `npx -y semantic-release@25.0.9 --no-ci` after the `feat` commit | Exit 0; the bare remote gained tags `v0.0.0` and `v0.1.0`, proving tag creation and push. |
| Scratch clone: `ci:`-only commit after `v0.1.0` | Exit 0: `There are no relevant changes, so no new version is released`; no new tag. |
| Scratch clone: `feat!:` commit after `v0.1.0`, dry run | `The next release version is 1.0.0`. The control run with `parserOpts.breakingHeaderPattern` removed printed `The commit should not trigger a release`, confirming the option is load-bearing. |
| `gofmt`/Go checks | Not applicable: the diff touches no Go code. |

Acceptance review: the migrated `renovate.json` keeps the extends presets, automerge package rules, and both golangci-lint custom managers verbatim, drops the two workflow-pinning managers, and adds the `semantic_version` tracker (D4). The release workflow triggers only on pushes to `main`, runs semantic-release pinned per D5, gates goreleaser and the asset assertion on `new_release_published`, reads the assertion tag from `new_release_git_tag`, and has no tag trigger, no `workflow_dispatch`, no tag fetch, and no `GORELEASER_CURRENT_TAG` (D6). `.releaserc.json` carries only the analyzer and notes generator with the `!` breaking pattern (D3). `docs/releasing.md` states the merge-driven path, the `v0.0.0` baseline, the `chore(deps)` no-release rule, the no-hand-tagging rule, and the failed-publish recovery; `AGENTS.md` states the automatic release behavior. All four requirement scenarios pass through the checks above; the push wiring and `GITHUB_TOKEN` tag push are first exercised post-merge (documented validation limit).

## Learning candidates
- 2026-11-22: The merge that adds a push-to-main release workflow is itself the first release event, so semantic-release runs before any baseline tag can be created. With no previous release it has no initial version and publishes `1.0.0` from the `fix` commits already in history, which is why the `v0.0.0` seed must be pushed before that merge rather than before the first `feat` merge. — evidence: scratch-clone `npx -y semantic-release@25.0.9 --dry-run` on untagged `main` printed `There is no previous release, the next release version is 1.0.0`; `plans/renovate-hosted-autorelease/plan.md` D1 and Rollout.
- 2026-11-22: goreleaser resolves the tag that semantic-release creates in the same working copy, so an explicit tag fetch plus `GORELEASER_CURRENT_TAG` is redundant; the go-infrabin release workflow runs goreleaser directly after semantic-release with neither, and azath `release.yml` already uses `fetch-depth: 0`. — evidence: go-infrabin `.github/workflows/release.yml` and azath `.github/workflows/release.yml` checkout step.
- 2026-11-22: Pinning `semantic_version` to npm `latest` would select semantic-release 26.0.1, which requires Node >= 26.13 and depends on a beta core, while `cycjimmy/semantic-release-action@v8` runs on node24 and bundles `^25.0.9`; 25.0.9 accepts node `^22.14.0 || >= 24.10.0`. — evidence: `semantic-release` npm metadata for 25.0.9 and 26.0.1 and `cycjimmy/semantic-release-action@v8` `action.yml`.
- 2026-11-22: The angular preset's `headerPattern` has no `!` alternative, so `feat!:` and `fix!:` commits match no release rule and release nothing; `parserOpts.breakingHeaderPattern` restores the major release. semantic-release also has no 0.x special case, so the first breaking change after `v0.1.0` publishes `v1.0.0`, and with no previous release it publishes `1.0.0` whatever the commit types. — evidence: scratch-clone `npx -y semantic-release@25.0.9 --dry-run` printed `The commit should not trigger a release` for `a88a368 feat!: simplify architecture, remove seal token, unify gate config`, printed release type `major` after adding the option, and printed `There is no previous release, the next release version is 1.0.0` on untagged `main`; `conventional-changelog-angular` `src/parser.js` defines `headerPattern: /^(\w*)(?:\((.*)\))?: (.*)$/`.
