# Installer DSM Staging Fix Implementation Plan
> Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Make `deploy/scripts/install.sh` install `azath` on Synology DSM 7.2 when the temporary directory is mounted `noexec` and when tar extraction drops the executable mode bit.
**Out of Scope:** Changing the download temporary-directory location or selection rules, changing checksum or release trust, altering Debian account, systemd, or restart behavior, adding mount detection or fallback install directories, and validating DSM hardware compatibility.
**Skills loaded and used:** skill-loader, codebase-research, learning-lookup, feature-worktree, script-best-practices, write. Learning lookup against `Datadog/Learnings.md` (terms: synology, dsm, installer, tar, busybox) returned only unrelated sections; no material advisory guidance applied.

## Background
Issue #56 reports that `deploy/scripts/install.sh` fails on Synology DSM 7.2 with `extracted azath binary is not executable`. A live DS420+ running DSM 7.2 has `/tmp` mounted `noexec`, and the reporter observes that tar extraction through the installer can produce a non-executable member even when manual extraction of the same archive on the same filesystem preserves `-rwxr-xr-x`.

Confirmed code facts:

- `create_tempdir` creates `$TMPDIR` with `mktemp -d`, and `download_and_verify` writes release files there.
- `extract_candidate` runs `tar -xzf "$TMPDIR/$ARCHIVE_NAME" -C "$TMPDIR" azath` (plus `deploy/systemd/azath.service` for stable Debian archives), then checks `[ -x "$CANDIDATE_PATH" ]` and executes `"$CANDIDATE_PATH" --version`. Both steps depend on the temporary directory being executable and on tar preserving the mode bit.
- `main` compares `CANDIDATE_IDENTITY` with `INSTALLED_IDENTITY` before `reconcile_dsm`, `reconcile_debian_account`, or `reconcile_debian_unit`. It replaces the binary only when identities differ and calls `replace_binary` after platform reconciliation and Debian service-state capture.
- `replace_binary` creates `/usr/local/bin` if missing, creates `/usr/local/bin/.azath.XXXXXX`, copies the extracted candidate, sets mode `0755`, and atomically renames the staged file to `/usr/local/bin/azath`.
- `cleanup` already removes `$BINARY_STAGE` and `$TMPDIR` on normal exit, errors, and `HUP`/`INT`/`TERM`.
- `deploy/scripts/install_test.sh` mocks `mktemp`, `curl`, `mv`, `id`, `uname`, and `systemctl`, and runs the installer with fixed host paths inside Debian and BusyBox containers. `scenario_candidate_not_executable` asserts failure for an archive member with mode `0644`; `scenario_dsm_same_identity` asserts that same-identity runs do not create a `/usr/local/bin/.azath.*` file.
- `AGENTS.md` requires the installer container tests with `dash` on `debian:13-slim` and `sh` on `busybox:1.37`, plus `sh -n` and `shellcheck --shell=sh`.
- `docs/reference/installer.md` documents Debian and DSM behavior but does not state how the candidate is verified or staged.

## Affected components and files

| Component | Files |
|---|---|
| Installer script | `deploy/scripts/install.sh` |
| Installer container tests | `deploy/scripts/install_test.sh` |
| Installer behavior reference | `docs/reference/installer.md` |
| Repository agent guidance | `AGENTS.md` |

## Key decisions and rejected alternatives

- **Stage the candidate under `/usr/local/bin` and verify `--version` there.** The final binary runs from `/usr/local/bin`, so that filesystem must allow execution. Staging there removes the temporary directory from the execution path and works on DSM where `/tmp` is `noexec`. This also keeps the candidate on the same filesystem as the final path, so the existing rename stays atomic.
- **Set the staging mode explicitly instead of checking the extracted mode.** The release archive checksum authenticates the archive bytes, and the installer already sets the final mode to `0755`. An explicit `chmod` makes the installer independent of tar mode preservation and umask differences on DSM. The `extracted azath binary is not executable` pre-check is removed because it checks the wrong file and fails when tar drops the bit.
- **Verify before replacement, not after moving to `/usr/local/bin/azath`.** Replacing first and verifying the final path would remove a working installed binary when a download or candidate fails. Verifying the staged file preserves the previous binary on candidate failure, and a successful rename still publishes the already verified bytes.
- **Keep downloads and extraction in `$TMPDIR`.** A `noexec` temporary directory can still store and read files. Moving the entire temporary directory to the system volume would require a writable location choice and would not fix tar mode loss by itself.
- **Reuse one staging file for verification and replacement.** Creating a separate verification copy would copy the binary twice. The staged file is root-only (`0700`) while it is verified and receives mode `0755` immediately before the atomic rename. If the identity matches, the installer removes the stage and does not change the installed binary.
- **Update the same-identity test expectation instead of keeping "no staging call."** Verifying the candidate requires execution on an executable filesystem even when the installed binary is unchanged. The contract is that the installed binary keeps its inode and mode and no stage file remains, not that no temporary entry ever appears in `/usr/local/bin`.

## Scope

- Stage the extracted candidate under `/usr/local/bin`, set its mode explicitly, and run `azath --version` from the staged path.
- Reuse the verified stage for replacement on changed identities and remove it on same-identity runs.
- Preserve cleanup of the staging file and temporary directory on every failure and signal path.
- Extend container installer tests for mode loss, staged verification, same-identity stability, and cleanup on failure.
- Update installer behavior documentation and record the staging invariant in `AGENTS.md`.

## Acceptance criteria

| # | Tier | Observable behavior | Check |
|---|---|---|---|
| 1 | `local` | An archive whose `azath` member has mode `0644` installs successfully on DSM; the installed `/usr/local/bin/azath` has mode `0755` and reports the candidate version. | New installer container scenario with a `0644` archive member on Debian and BusyBox. |
| 2 | `local` | The installer executes the candidate `--version` from a staged file under `/usr/local/bin/.azath.*` and never executes a file under the temporary directory. | Candidate fixture records its `$0` invocation path; scenario asserts the `/usr/local/bin/.azath.*` path and absence of a temporary-directory invocation. |
| 3 | `local` | A same-identity rerun keeps the installed binary's inode and mode and leaves no `/usr/local/bin/.azath.*` file after exit. | Updated same-identity scenario with inode/mode comparison and leftover-stage check. |
| 4 | `local` | Candidate verification failure, rename failure, Debian daemon-reload failure, indeterminate service state, and `TERM` during download leave no staging file or temporary directory; an existing installed binary remains unchanged where it existed before the failed run. | Existing and extended installer failure scenarios using `assert_no_binary_stage`, installed identity checks, and temp cleanup checks. |
| 5 | `local` | Installer tests pass under both `debian:13-slim` with `dash` and `busybox:1.37` with `sh`; both scripts pass `sh -n` and `shellcheck --shell=sh`; Go tests remain green. | Verification commands below. |
| 6 | `local` | `docs/reference/installer.md` states that downloads stay in the temporary directory, verification runs from a root-only stage under `/usr/local/bin`, the temporary filesystem needs no execute permission, the final binary is mode `0755`, and failed or same-identity runs remove the stage. `AGENTS.md` records the staging invariant. | Documentation review. |
| 7 | `test-drive/staging` | On the DSM 7.2 NAS with `/tmp` mounted `noexec`, the published release installer completes, installs `/usr/local/bin/azath` with mode `0755`, leaves no stage file, and preserves operator-owned `/etc/azath` data. | Post-publication validation on the NAS recorded in issue #56. |

### Slice 1: Stage and verify the installer candidate

**Execution writer:** opencode-go/deepseek-v4.1-flash

**Simplify:** opencode-go/glm-5.3-flash — no code changes. Hoisted the shared staging paragraph in `docs/reference/installer.md` above the platform sections to remove a verbatim duplicate in the Debian and Synology DSM sections.

### Task 1: Stage and verify the candidate under `/usr/local/bin`
Files: `deploy/scripts/install.sh`, `deploy/scripts/install_test.sh`.

- [x] In `deploy/scripts/install.sh`, stop checking the extracted candidate with `-x` and stop executing `$CANDIDATE_PATH`. Keep extraction of the required archive members in `$TMPDIR`, and remove the `extracted azath binary is not executable` failure branch.
- [x] After extraction, ensure `$BINARY_DIR` exists, allocate `$BINARY_STAGE` with `mktemp "$BINARY_DIR/.azath.XXXXXX"` before copying, copy `$CANDIDATE_PATH` to `$BINARY_STAGE`, set mode `0700`, and execute `"$BINARY_STAGE" --version` to obtain `CANDIDATE_IDENTITY`. Assign `BINARY_STAGE` before the copy so `cleanup` removes a partial or failed stage on exit, error, and signal.
- [x] Change `replace_binary` to reuse the existing verified `$BINARY_STAGE`: set mode `0755`, atomically move it to `$BINARY_PATH`, and clear `BINARY_STAGE` after success. If `CANDIDATE_IDENTITY` matches `INSTALLED_IDENTITY`, remove `$BINARY_STAGE` and clear it without modifying the installed binary. Keep the candidate verification before platform reconciliation, and keep the previous binary intact when candidate verification or later steps fail.
- [x] Extend `write_candidate` in `deploy/scripts/install_test.sh` to record the path used for `--version` when a test logging path is set. Add a scenario with a `0644` `azath` archive member that expects successful install with final mode `0755`; replace `scenario_candidate_not_executable` with this scenario and register the replacement in the scenario list and dispatch case.
- [x] Add or extend scenarios to prove that candidate verification executes from `/usr/local/bin/.azath.*` and not from `$TEST_WORK/installer-tmp`, that a same-identity rerun preserves the installed inode and mode and removes the stage, and that candidate failure, rename failure, daemon-reload failure, indeterminate service state, and `TERM` during download leave no staging file. Keep `assert_no_binary_stage` coverage and verify previous-binary preservation where a previous install exists.
- [x] Run all verification commands below and confirm each succeeds.

### Task 2: Document candidate staging and update `AGENTS.md`
Files: `docs/reference/installer.md`, `AGENTS.md`.

- [x] Update `docs/reference/installer.md` for both platform sections: the installer downloads and extracts into a temporary directory that needs write and read access but no execute permission; it copies the candidate to a root-only staging file in `/usr/local/bin`; it verifies `azath --version` from that staged file before replacement; it sets the final binary mode to `0755`; and it removes the staging file on same-identity runs, failures, and signals.
- [x] Add the installer staging invariant under the Deploy section in `AGENTS.md`: verify the candidate from a root-only file staged in `/usr/local/bin`, never execute from the temporary directory, and keep the Debian and BusyBox installer validation commands.
- [x] Re-read both documents against the implemented behavior and confirm the verification commands below still match the recorded instructions.

## Test strategy and validation limits
The container suites provide the deterministic contract checks. The `0644` archive-member scenario proves the installer no longer depends on tar preserving executable bits. The candidate-path assertion proves the installer does not execute from the temporary directory, which is the property that fails under a `noexec` mount.

Unprivileged container tests cannot reliably create a `noexec` mount or reproduce DSM's exact tar implementation. They therefore prove the staging path and mode handling rather than the mount behavior of DSM itself. Run the post-publication validation on the DSM 7.2 NAS after a release publishes the updated installer.

No Go source changes are planned, so the Docker gate/client/server E2E suite is not required by its trigger. `make test` remains the repository baseline check.

## Verification commands
Run from the repository root:

```sh
sh -n deploy/scripts/install.sh deploy/scripts/install_test.sh
shellcheck --shell=sh deploy/scripts/install.sh deploy/scripts/install_test.sh
docker run --rm -e AZATH_INSTALL_TEST_CONTAINER=1 -v "$PWD:/src:ro" -w /src debian:13-slim dash deploy/scripts/install_test.sh
docker run --rm -e AZATH_INSTALL_TEST_CONTAINER=1 -v "$PWD:/src:ro" -w /src busybox:1.37 sh deploy/scripts/install_test.sh
make test
```

## Documentation and `AGENTS.md` impact
`docs/reference/installer.md` must describe the staging, verification, permission, and cleanup behavior that operators can observe. `AGENTS.md` must record the staging invariant so future installer edits do not reintroduce execution from the temporary directory.

## Post-publication validation
- Trigger: semantic-release publishes a tag that contains the updated `install.sh`. Owner: Matteo Ruina. First action blocked: closing issue #56 or recommending the latest installer for production DSM hosts. Expected evidence: on the DSM 7.2 DS420+ with `/tmp` mounted `noexec`, run the release-distributed installer pinned to the new tag as root; record exit status `0`, `azath --version` output matching the tag, `stat -c '%a' /usr/local/bin/azath` output `755`, no `/usr/local/bin/.azath.*` entries, and unchanged hashes and modes for existing `/etc/azath` config, sealed blobs, unseal helper, and Task Scheduler marker. Record the commands and output in issue #56.
