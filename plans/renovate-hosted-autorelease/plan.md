# Hosted Renovate and autorelease implementation plan
> Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Move azath to the hosted Renovate app and publish releases automatically from conventional commits via semantic-release, keeping goreleaser as the only release publisher.
**Smallest user-feedback slice:** Hosted Renovate opens dependency PRs from `renovate.json` while the self-hosted workflow no longer exists.
**Out of scope:** Installing the Renovate GitHub app, deleting the `RENOVATE_TOKEN` secret, tagging `v0.1.0`, and closing or adopting open Renovate PRs #13 and #14; these are post-merge operator actions. No changes to goreleaser packaging, changelog filters, or CI workflows other than `release.yml`. No changes to Renovate update semantics beyond the mechanical config migration.
**Architecture:** A single `Release` workflow serves both paths: a push to `main` runs semantic-release, which analyzes conventional commits, computes the next semver, and pushes the `v` tag; the same job then runs the existing goreleaser and asset-assertion steps when a release was published or a `v*` tag was pushed manually. The hosted Renovate app reads the migrated root `renovate.json`; the self-hosted workflow and JS config are deleted.
**Tech stack:** GitHub Actions, cycjimmy/semantic-release-action, semantic-release (commit-analyzer, release-notes-generator), GoReleaser, Renovate hosted app, JSON config.

## Source and decisions
The user requested hosted Renovate ("Azath is a public repository and should run public renovate, not self-hosted") and autorelease "with the same approach we did in docker-garmindb and go-infrabin". docker-garmindb contributes only the hosted-Renovate shape; go-infrabin is the autorelease precedent (`cycjimmy/semantic-release-action@v8` on push to the default branch, gated steps). The user instructed "Write the plan" after the assistant recommended two decisions and listed no objection, so this plan records them as accepted; flag any disagreement at review:

- D1: Cut `v0.1.0` manually after the publication gates, then let semantic-release continue in 0.x. With no prior tag, semantic-release's first computed release is `v1.0.0`; a manual tag before the first qualifying `feat`/`fix` merge avoids that.
- D2: `chore(deps)` merges (Renovate automerges) do not create releases. The default angular commit-analyzer release rules (feat → minor, fix/perf/revert → patch, breaking → major, chore → no release) give this behavior; go-infrabin's `chore` → patch releaseRule is rejected.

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
Source of truth: this conversation (hosted Renovate request, autorelease request, accepted decisions D1/D2) and the repository's existing release automation.

Scope classification: Medium. Two bounded CI slices with operator follow-ups; affects release behavior of a public repository but touches no Go code, no secrets in-repo, and no runtime behavior.

Implementation strategy: mechanical config migration plus a workflow restructure that mirrors the go-infrabin single-job pattern; semantic-release only computes the version and pushes the tag.

Smallest user-feedback slice: Task 1 alone — hosted Renovate runs from the migrated config with the self-hosted workflow gone.

Design-to-code mapping:
- Hosted Renovate config → `renovate.json` (full migrated config), delete `renovate.js`, delete `.github/workflows/renovate.yml`
- Autorelease version computation and tagging → `.releaserc.json` + semantic-release step in `.github/workflows/release.yml`
- Release publication → existing goreleaser and asset-assertion steps in `.github/workflows/release.yml`, gated and tag-parameterized
- Operator documentation → `docs/releasing.md`, `AGENTS.md`

Existing patterns and ADRs to preserve: Conventional Commits; goreleaser changelog filters (`^chore\(deps\):`, `^ci:` excluded from notes); SHA-pinned actions with version comments; tag-driven release with exact asset assertion; `permissions: contents: write` already in `release.yml`.

Alternatives considered:
- Separate `autorelease.yml` pushing the tag so `release.yml` fires on it — benefit: cleaner separation; rejected because a tag pushed with `GITHUB_TOKEN` does not trigger another workflow, so it would require a PAT or `repository_dispatch` plumbing and changes to `release.yml` triggers anyway.
- Keep `@semantic-release/github` so semantic-release publishes the release (go-infrabin parity) — benefit: fewer moving parts in the workflow; rejected because goreleaser would then share release-notes ownership with semantic-release and duplicate or overwrite notes.
- Use a PAT (`RENOVATE_TOKEN`) to push the release tag — benefit: cross-workflow tag triggers work; rejected because it adds a long-lived secret dependency for release.
- Release on every Renovate automerge (`chore` → patch, go-infrabin behavior) — benefit: binaries always current; rejected per D2: azath releases should reflect behavior changes.

Proposed vertical slices:
1. Hosted Renovate switch — **Blocked by:** None — **Delivers:** dependency PRs produced by the hosted app from `renovate.json`, self-hosted runbook removed
2. Autorelease — **Blocked by:** None (independent of slice 1) — **Delivers:** merges of `feat`/`fix` commits to `main` produce a tagged goreleaser release without manual tagging

Validation strategy and test seams:
- Renovate config → `renovate-config-validator` from the pinned Renovate version (the same CLI the self-hosted workflow ran), plus absence checks for deleted files and stale references
- Workflow syntax → `actionlint` (installed at `~/go/bin/actionlint`)
- semantic-release config and version computation → `npx semantic-release --dry-run` against the real git history in the worktree
- goreleaser config → `goreleaser check` (unchanged config)
- End-to-end workflow behavior → only observable post-merge; recorded as a validation limit with a watch step in Rollout

Validation limits:
- Local checks cannot execute the Actions runner: the tag-push trigger, the semantic-release tag push, and goreleaser running against a tag created mid-job are verified only by the first post-merge run. Accepted gap; mitigated by an explicit `git fetch --tags` before goreleaser and `GORELEASER_CURRENT_TAG`, and observed in the Rollout watch step. Does not block delivery of Tasks 1–3 but Task 4 records it.
- `renovate-config-validator` validates the schema, not the hosted app's behavior; the app's first run is the real evidence.
- The dry-run cannot verify that semantic-release pushes a tag with `GITHUB_TOKEN` (it does not push in dry-run mode).

Assumptions, confirmed/rejected decisions, and risks:
- Assumption: semantic-release core creates the Git tag during its publish step without `@semantic-release/git` or `@semantic-release/github` plugins; the dry-run output confirms tag naming before merge.
- Assumption: the open PRs #13/#14, authored by the user's PAT as `renovate[bot]` with `renovate/` branch names, may not be adopted by the hosted app; the deterministic path is closing them and letting the app recreate (Rollout).
- Risk: a `fix`/`feat` merge lands before `v0.1.0` is tagged, producing `v1.0.0`; mitigated by tagging immediately after this PR merges (Rollout ordering).
- Risk: two `main` pushes race the release job; mitigated with a `concurrency` group that does not cancel in progress.

## Implementation contract
| Component | Files | Responsibility | Verification |
|---|---|---|---|
| Renovate config | `renovate.json` (rewrite), `renovate.js` (delete), `.github/workflows/renovate.yml` (delete) | Hosted app reads migrated config; self-hosted path removed | `renovate-config-validator`, `actionlint`, stale-reference grep |
| Release workflow | `.github/workflows/release.yml` | Branch-push and tag-push triggers, semantic-release step, gated goreleaser + asset assertion | `actionlint`, dry-run, first post-merge run |
| Release versioning | `.releaserc.json` | Commit analysis, note generation, tag format | `npx semantic-release --dry-run` |
| Documentation | `docs/releasing.md`, `AGENTS.md` | Two release paths, rollout ordering, operator actions | Reviewer check |

Key decisions: D1–D2 above, plus:
- D3: semantic-release plugins are exactly `@semantic-release/commit-analyzer` and `@semantic-release/release-notes-generator`. Tag creation is semantic-release core behavior; no GitHub release is published by semantic-release, so goreleaser remains the sole release publisher with its existing note format.
- D4: mechanical config migration — keep `extends` (`config:best-practices`, `default:automergeMinor`, `helpers:pinGitHubActionDigests`), `gitAuthor`, `semanticCommits`, `labels`, `rebaseWhen: conflicted`, `rangeStrategy: bump`, `minimumReleaseAgeBehaviour: creation-date-not-required`, `vulnerabilityAlerts`, the three `packageRules`, and the two golangci-lint `customManagers` verbatim (JSON, comments removed); drop the two `customManagers` that pin `RENOVATE_VERSION` and `NODE_VERSION` because their `managerFilePatterns` target the deleted workflow.
- D5: pin the semantic-release action by SHA with a version comment (repository convention) and pin the `semantic_version` input to the latest stable release resolved during execution.

Implementation constraints:
- Do not change `.goreleaser.yml`; the changelog filter already excludes `chore(deps)` and `ci` commits from notes, which stays correct because D2 means those commits also do not release.
- The workflow `if` for the release steps must be `github.ref_type == 'tag' || steps.semantic.outputs.new_release_published == 'true'`; the semantic-release step must run only on branch pushes (`github.ref_type == 'branch'`).
- goreleaser and the asset assertion must resolve the release tag as `github.ref_name` on tag pushes and `v<new_release_version>` on branch pushes; set `GORELEASER_CURRENT_TAG` accordingly and `git fetch origin --tags --force` before goreleaser so the clone contains the tag semantic-release created after checkout.
- `release.yml` keeps `permissions: contents: write` (semantic-release needs it to push the tag) and runs on `ubuntu-latest`.

Security and observability requirements:
- No new secrets. `GITHUB_TOKEN` suffices for semantic-release and goreleaser; do not reference `RENOVATE_TOKEN`.
- Failures fail closed: semantic-release errors fail the job and publish nothing; goreleaser or the asset assertion failing after a tag still fails the job visibly.
- The existing workflow is the observability surface; add no alerting.

Failure modes to handle:
- semantic-release finds no release type since the last tag → job succeeds, no tag, no release (expected steady state for `ci`/`docs`/`test`/`style` merges).
- semantic-release cannot determine a version (malformed commits) → job fails; fix the commit history, no partial state to clean beyond the absence of a tag.
- goreleaser fails after the tag was pushed → tag exists without assets; recovery is re-running the workflow via `workflow_dispatch` after adding it, or re-tagging; record the recovery step in `docs/releasing.md`.

Rollout and rollback (owner: user):
1. Install the Renovate GitHub app on `maruina/azath` (may happen before or after merge).
2. Merge this PR (its commits are `ci:`/`docs:` — semantic-release publishes nothing).
3. Immediately tag `v0.1.0` per `docs/releasing.md` publication gates, before any `fix`/`feat` merge (D1 ordering).
4. Watch the next hosted Renovate cycle: confirm PRs come from the app; close #13 and #14 if not adopted, letting the app recreate them.
5. Delete the unused `RENOVATE_TOKEN` secret (`gh secret delete RENOVATE_TOKEN -R maruina/azath`).
6. Watch the first release-path run on the next qualifying merge to `main`.
Rollback: revert the commits; restore `.github/workflows/renovate.yml`, `renovate.js`, and `RENOVATE_TOKEN` only if resuming self-hosted operation.

Test strategy: no test framework applies (no Go code). Highest deterministic interfaces are the validator, `actionlint`, the semantic-release dry-run against real history, and `goreleaser check`. The narrow failing-command pattern does not apply; Tasks 1–2 run these checks before and after edits.

## Requirements and acceptance
### Requirement: hosted Renovate runs from the migrated config
The repository SHALL contain a single root `renovate.json` with the migrated automerge and custom-manager configuration, and SHALL NOT contain `renovate.js`, `.github/workflows/renovate.yml`, or any reference to `RENOVATE_TOKEN`.

#### Scenario: config validates and self-hosted path is gone
- GIVEN the worktree with Task 1 applied
- WHEN `npx -y renovate@<pinned> renovate-config-validator` runs in the repository root
- THEN validation exits 0, `renovate.js` and `.github/workflows/renovate.yml` do not exist, and `grep -R "RENOVATE_TOKEN\|renovate.js\|renovate.yml" --exclude-dir=plans` returns no production hits

### Requirement: qualifying merges release automatically
The system SHALL, on a push to `main` containing at least one `feat`, `fix`, `perf`, `revert`, or breaking commit since the last tag, compute the next semver, push a `v`-prefixed tag, and publish a goreleaser release with exactly the asserted assets.

#### Scenario: feature merge releases
- GIVEN `main` with a previous tag and a new `feat` commit
- WHEN the Release workflow runs on the branch push
- THEN semantic-release reports a published release, a `v*` tag points at `HEAD`, and goreleaser publishes the four expected assets

#### Scenario: non-release merges do not release
- GIVEN `main` whose only commits since the last tag are `ci`, `docs`, `chore`, `test`, or `style`
- WHEN the Release workflow runs on the branch push
- THEN no tag is created, no release is published, and the job succeeds

### Requirement: manual tag releases still work
The system SHALL, on a manual `v*` tag push, publish the goreleaser release with the exact asset assertion, unchanged from the current behavior.

#### Scenario: manual tag push
- GIVEN any `v*` tag push
- WHEN the Release workflow runs
- THEN semantic-release does not run, goreleaser publishes for the pushed tag, and the asset assertion compares against `github.ref_name`

### Requirement: documentation reflects both release paths
`docs/releasing.md` SHALL describe the automatic path, the manual path, the D1 rollout ordering, and the goreleaser failure recovery; `AGENTS.md` SHALL note the automatic release behavior where it documents release validation.

#### Scenario: doc review
- GIVEN the documentation task applied
- WHEN a reviewer reads `docs/releasing.md` and `AGENTS.md`
- THEN both paths, the ordering constraint, and the operator actions are stated with exact commands

---

## Execution tasks

### Slice 1: Hosted Renovate switch
User feedback delivered: dependency PRs produced by the hosted Renovate app.

### Task 1: Migrate Renovate to the hosted app
**Delivers:** root `renovate.json` with the full migrated config; `renovate.js` and the self-hosted workflow deleted; no stale references.
**Blocked by:** None
**Traces to:** Requirement: hosted Renovate runs from the migrated config; user request for public renovate
**Files:** `renovate.json`, `renovate.js` (delete), `.github/workflows/renovate.yml` (delete)

- [ ] Rewrite `renovate.json` with the fields and rules listed in D4, converted mechanically from `renovate.js`.
- [ ] Delete `renovate.js` and `.github/workflows/renovate.yml`.
- [ ] Run `npx -y renovate@43.263.9 renovate-config-validator`; expect exit 0.
- [ ] Run `actionlint`; expect no issues.
- [ ] Run `grep -RIn "RENOVATE_TOKEN\|renovate.js\|renovate.yml" --exclude-dir=plans .`; expect no production hits outside this plan and `docs/` only if a doc task updates them.
- [ ] Commit with `ci: switch to hosted Renovate app`.

### Slice 2: Autorelease
User feedback delivered: merges of qualifying commits to `main` produce a release without manual tagging.

### Task 2: Add autorelease to the Release workflow
**Delivers:** `.releaserc.json` and a restructured `release.yml` serving branch pushes and manual tag pushes.
**Blocked by:** None
**Traces to:** Requirements: qualifying merges release automatically; manual tag releases still work; decisions D1–D5
**Files:** `.releaserc.json`, `.github/workflows/release.yml`

- [ ] Create `.releaserc.json` with `branches: ["main"]`, `tagFormat: "v${version}"`, and plugins exactly `@semantic-release/commit-analyzer` and `@semantic-release/release-notes-generator` (D3).
- [ ] Add the `push: branches: [main]` trigger and a `concurrency` group `release` with `cancel-in-progress: false` to `release.yml`.
- [ ] Add the semantic-release step pinned per D5, running only when `github.ref_type == 'branch'`, with `GITHUB_TOKEN`.
- [ ] Add `git fetch origin --tags --force` before goreleaser; gate the goreleaser and asset-assertion steps on `github.ref_type == 'tag' || steps.semantic.outputs.new_release_published == 'true'`; resolve the release tag per Implementation constraints and set `GORELEASER_CURRENT_TAG`.
- [ ] Run `actionlint`; expect no issues.
- [ ] Run `npx -y semantic-release@<pinned> --dry-run` in the worktree; expect tag format `v*` and no release for the current `ci:` history.
- [ ] Run `goreleaser check`; expect the config to validate unchanged.
- [ ] Commit with `ci: release automatically from conventional commits`.

### Task 3: Document the release flow and operator actions
**Delivers:** `docs/releasing.md` and `AGENTS.md` describe both release paths, the D1 ordering, and the goreleaser failure recovery.
**Blocked by:** Task 1 and Task 2
**Traces to:** Requirement: documentation reflects both release paths
**Files:** `docs/releasing.md`, `AGENTS.md`

- [ ] Update `docs/releasing.md`: automatic path (qualifying commits), manual path retained, tag `v0.1.0` before the first qualifying merge after enabling (D1), `chore(deps)` does not release (D2), and the recovery for a goreleaser failure after a tag.
- [ ] Update `AGENTS.md` release guidance with one durable statement of the automatic release behavior and the rollout watch step.
- [ ] Run `grep -n "git tag" docs/releasing.md`; expect the manual path to remain present and consistent.
- [ ] Commit with `docs: document hosted Renovate and automatic releases`.

### Task 4: Final verification
**Delivers:** whole-plan acceptance recorded with exact results and the post-merge validation limits named.
**Blocked by:** Task 1, Task 2, and Task 3
**Traces to:** all requirements
**Files:** `plans/renovate-hosted-autorelease/plan.md` (evidence section only)

- [ ] Re-run `npx -y renovate@43.263.9 renovate-config-validator`, `actionlint`, `npx -y semantic-release@<pinned> --dry-run`, and `goreleaser check`; record exact results.
- [ ] Run `git diff --check`; expect clean.
- [ ] Review the final diff against D1–D5 and all four requirements; record acceptance per scenario and the post-merge watch steps that remain open.
