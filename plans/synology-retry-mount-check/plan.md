# Synology Retry and Mount Check Implementation Plan

> Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Make `azath synology` skip shares that are already mounted and retry unmounted shares with capped exponential backoff so a Synology boot task recovers after a delayed KMS server boot or an unanswered Telegram prompt.
**Out of Scope:** Server-side gate behavior, Telegram message format or share names in prompts, approval-cache changes, new config keys, changes to `azath seal`, endpoint failover semantics, retrying one mount across endpoints, an unattended updater, and DSM encrypted-volume support.
**Skills loaded and used:** skill-loader, codebase-research, learning-lookup, feature-worktree, write, diataxis, go-best-practices, cli-best-practices, script-best-practices. Learning lookup against `Datadog/Learnings.md` with terms `synology`, `retry`, `gate`, and `azath` returned unrelated sections; no advisory guidance applied.

## Background

Issue #52 reports two problems in `cmd/azath/client.go`:

- `azath synology` makes one share pass and one Unseal attempt per share per endpoint. If the KMS host boots after the NAS, every attempt fails with a transport error and the boot task exits before the server is available. If Telegram approval is missed, the failed pass also exits.
- Every pass attempts every configured share even when a share is already mounted. On DSM 7.2, a rerun with all shares mounted still sent Unseal RPCs and requested fresh Telegram approvals.

Current code and contract facts on this branch:

- `newSynologyCmdWithMount` (`cmd/azath/client.go:26`) accepts one mount function seam. The command loops `cfg.Shares` once in configuration order, has no mount-state check, calls `tryUnseal` for each endpoint, validates the plaintext, calls the mount function with a one-minute context, and prints outcomes after processing each share.
- `--timeout` defaults to `10m` and accepts positive values up to `30m`. Each endpoint attempt uses that deadline; each mount uses a one-minute deadline. A nonempty Unseal response ends endpoint failover for that share.
- Text output is one `<name>: <status>` line per share. `--json` writes one object `{"success":bool,"shares":[{"name":...,"status":...}]}`. Existing test `TestSynologyCommandJSONOutput` asserts this single-document contract.
- Existing tests call `newSynologyCmdWithMount` in `cmd/azath/synology_test.go`, `synology_validation_test.go`, `synology_config_test.go`, and `endpoint_tls_test.go`.
- `deploy/synology/azath-unseal.sh` invokes `azath synology --config /etc/azath/client-synology.yaml` once and redirects stdout and stderr to `/var/log/azath-unseal.log`. `cmd/azath/synology_script_test.go` asserts the exact invocation.
- `docs/runbooks/synology.md`, `docs/reference/clients.md`, `docs/reference/runtime.md`, `docs/reference/installer.md`, `docs/deployment.md`, and `docs/runbooks/deploy-lan-vps.md` document the single-pass, rerun-attempts-mounted-shares behavior.
- The Docker suite injects a fixed fake `/usr/syno/sbin/synoshare` that accepts only `--enc_mount`. `/proc/self/mountinfo` is available in the Linux container but cannot contain positive test mounts under `/volume<digits>/<share>`.
- No new Go dependencies are required.

## Key decisions and rejected alternatives

- **Read `/proc/self/mountinfo` for mount state instead of parsing `synoshare` output.** `synoshare --enum ENC+` and `--is_accessible` output are not documented in the repository or an authoritative DSM command reference, and text parsing could break across DSM releases or locales. The kernel mountinfo format is a stable Linux interface and is directly testable. The parser accepts only decoded mount points with the exact shape `/volume<digits>/<share-name>`; other paths and the ciphertext source field do not count as mounted.
- **Read mountinfo once per pass.** One bounded snapshot per pass gives every share the same mount-state baseline and bounds file I/O to one read per pass instead of one per share. A share mounted during a pass is skipped on the next pass.
- **Fail closed when mountinfo cannot be read.** The command returns an error before any Unseal RPC or mount attempt. Treating an unreadable mount table as "nothing mounted" could prompt for every already-mounted share during a local system fault.
- **Count skipped and newly mounted shares as `mounted`.** The status code stays unchanged as the issue requests, so a later pass and the final result do not distinguish how a share became mounted.
- **Keep the CLI `--retry-for` default at `0s`, and pass `--retry-for 12h` from the boot helper.** A manual invocation with a wrong passphrase, disabled device, or wrong key must not sit for 12 hours before returning. The boot helper owns the unattended 12-hour window. `--retry-for 0` disables retries explicitly.
- **Use deterministic capped exponential backoff: `2m`, `4m`, `8m`, `16m`, `32m`, then `1h` for every later retry.** Starting at `2m` matches the documented default `approval_cache_ttl`; the gate's `5m` prompt interval also suppresses duplicate Telegram sends. The `1h` cap keeps the first two hours responsive while reducing an overnight 12-hour window to roughly ten prompts instead of about 48. Delays do not reset after partial success. No jitter is needed because one boot helper runs per NAS and prompts are keyed per device UUID; deterministic delays are easier to test and predict.
- **Treat `invalid_blob` as terminal and all other failure statuses as retryable.** `invalid_blob` is a local file or encoding failure with no RPC. Re-reading it for the full window cannot recover, so the share keeps its `invalid_blob` result and is not retried. Other retryable shares continue retrying; the command stops as soon as no retryable failures remain. `unseal_failed`, `invalid_passphrase`, and `mount_failed` are retryable because the client cannot distinguish transient transport or gate denial from a wrong key.
- **Output only the final pass on stdout and `--json`; emit one safe progress line on stderr before each retry sleep.** This preserves the single JSON document contract and existing text consumers. The stderr line makes retries visible in `/var/log/azath-unseal.log` without exposing passphrases, blobs, keys, or subprocess diagnostics.
- **The retry window bounds waits and the start of the final pass, not an in-flight pass.** `--timeout` keeps each endpoint attempt bounded and mounts keep the one-minute bound. A pass started at the window boundary completes under those existing deadlines.
- **Use one narrow internal dependency seam for mount, mount-state snapshot, sleep, and time.** Production code fixes `/usr/syno/sbin/synoshare --enc_mount`, `/proc/self/mountinfo`, `time.Now`, and a context-aware sleep. Unit tests inject fakes without environment overrides or executable overrides.

## Affected components and files

| Component | Files |
|---|---|
| Synology client | `cmd/azath/client.go` |
| Client unit tests | `cmd/azath/synology_test.go`, `synology_validation_test.go`, `synology_config_test.go`, `endpoint_tls_test.go`, plus focused new test files or cases under `cmd/azath/` |
| Boot helper | `deploy/synology/azath-unseal.sh`, `cmd/azath/synology_script_test.go` |
| Reference and runbooks | `docs/reference/clients.md`, `docs/reference/runtime.md`, `docs/reference/installer.md`, `docs/runbooks/synology.md`, `docs/runbooks/deploy-lan-vps.md`, `docs/deployment.md` |
| Test documentation | `docs/testing.md` |
| Agent instructions | `AGENTS.md` |

## Contracts

### Mount-state contract

- A share is mounted when the per-pass `/proc/self/mountinfo` snapshot contains a mount point matching `/volume<digits>/<share-name>` after decoding kernel octal escapes. The share name must equal the configured share name and the parent path must be `/volume` followed by one or more ASCII digits.
- `/proc/self/mountinfo` field 5 is the mount point. Lines with fewer than five fields are ignored. Paths outside `/volume<digits>/<name>` and source fields are ignored.
- The default read limit for `/proc/self/mountinfo` is 1 MiB. An open, read, or limit error aborts the command with a safe error before any Unseal RPC or mount attempt.
- A share present in the snapshot reports `mounted`, does not read its sealed blob, does not call Unseal, does not call any endpoint, and does not invoke the mount function.
- The snapshot is taken once at the start of each pass.

### Outcome and retry contract

| Outcome | Retryable | Meaning |
|---|---|---|
| `mounted` | No | Share was already mounted or mounted during the pass. |
| `invalid_blob` | No, terminal | Sealed blob could not be read or decoded; no RPC was sent. The result is retained without re-reading the blob. |
| `unseal_failed` | Yes | Every endpoint produced an RPC error or empty response, or the unseal returned no plaintext. |
| `invalid_passphrase` | Yes | Unseal plaintext contained NUL or exceeded 4096 bytes. |
| `mount_failed` | Yes | The mount function returned an error. |

- `--retry-for` accepts a non-negative duration and defaults to `0s`. A negative value is rejected before config loading and before any mount attempt.
- Retry delays start at `2m`, double after each failed retry pass, and cap at `1h`: `2m`, `4m`, `8m`, `16m`, `32m`, `1h`, `1h`, and so on. The schedule advances only after a pass with retryable failures and never resets when some shares succeed.
- The retry deadline is `start + --retry-for`. After a pass with retryable failures, if the deadline has passed, the command stops without another pass. Otherwise it sleeps for `min(next delay, remaining window)` and runs another pass. The pass after a truncated sleep is the final pass and may start at the window boundary. If that pass still has retryable failures, the deadline has passed and the command stops.
- A pass in flight is not canceled by the retry deadline. Cancellation from the caller during a pass or sleep stops immediately, runs no further pass, and returns the existing `synology canceled: <cause>` error.
- The loop stops when all shares are `mounted`, when no retryable failures remain after a pass, or when the retry deadline has passed. At stop, the command exits zero only when every configured share reports `mounted`; otherwise it returns `one or more shares failed`.
- Each retry pass re-evaluates every share from the latest mount-state snapshot. A share mounted in an earlier pass reports `mounted` with no RPC or mount. Endpoint failover and per-endpoint deadlines are unchanged in every pass.

### Output contract

- Text stdout emits one `<name>: <status>` line per configured share, in config order, for the final pass only.
- `--json` emits one object with `success` and `shares` array in config order for the final pass only. Its schema and field names do not change.
- If a final result includes a terminal `invalid_blob` retained from an earlier pass, the output still includes every configured share in config order with retained and final-pass statuses.
- Before each scheduled retry sleep, write one stderr progress line: `retrying in <duration>: <name>=<status> ...` with failed share names and statuses in config order and the actual sleep duration. For example, `retrying in 4m0s: homes=unseal_failed media=mount_failed`.
- Do not write a progress line when no retry will run, including `--retry-for 0`, an exhausted window, terminal-only failures, and cancellation.
- Neither stdout, stderr, nor JSON may contain passphrases, sealed blob data, key material, endpoints, RPC errors, or subprocess diagnostics.

## Acceptance criteria

| # | Tier | Observable behavior | Check |
|---|---|---|---|
| 1 | `local` | The mountinfo parser decodes kernel octal escapes and returns share names only for mount points matching `/volume<digits>/<share>`. It ignores the source field, nested paths, non-volume paths, and paths with extra components. | Table tests with synthetic mountinfo lines, including names with spaces and tabs. |
| 2 | `local` | When the mount-state snapshot contains a configured share, the command reports `mounted`, reads no blob, sends no Unseal RPC, and calls no mount function. When every share is mounted, exit is zero with no RPC and no mount call. | Unit command test with counting unsealer and mount stub. |
| 3 | `local` | A mount made during pass N is skipped with no repeated RPC or mount on pass N+1 and still reports `mounted`. | Retry unit test whose mount function updates the injected snapshot. |
| 4 | `local` | A mount-state read error returns a safe error and causes zero Unseal RPCs and zero mount calls. | Unit test with injected mount-state error. |
| 5 | `local` | `--retry-for` defaults to `0s`, rejects negative values before RPC/mount, accepts zero as single-pass mode, and accepts a positive window. | Flag tests and command tests with recording sleep. |
| 6 | `local` | Retry delays are `2m`, `4m`, `8m`, `16m`, `32m`, `1h`, `1h` and do not reset after a partially successful pass. The final sleep is truncated to the retry deadline, one final pass may start at the boundary, and no pass starts after it. | Deterministic retry tests with fake clock and recording sleep; assert exact delay sequence and pass count. |
| 7 | `local` | A share that fails with a retryable result in pass 1 and succeeds in a later pass produces final `mounted` output, exit zero, and one JSON document with `success: true`. | Unit command test with flaky fake unsealer or mount function. |
| 8 | `local` | `invalid_blob` is reported once, never retried or re-read, and causes nonzero exit. Other retryable shares still retry and mount; the command exits as soon as no retryable failures remain without waiting out the window. | Unit test mixing an invalid blob with a retryable share. |
| 9 | `local` | Cancellation during a retry sleep or a pass returns the cancellation error, runs no later pass or mount, and emits no final JSON. | Context-cancel unit tests with recording sleep and mount. |
| 10 | `local` | Text stdout and `--json` describe only the final pass in config order. One stderr progress line is written before each scheduled retry sleep and contains only share names, statuses, and the sleep duration. No progress line is written when no retry is scheduled. | Unit tests capturing stdout, stderr, and JSON separately; assert secrets and diagnostic strings are absent. |
| 11 | `local` | A pass started at the retry boundary uses the existing per-endpoint `--timeout` and one-minute mount deadlines. Plaintext is zeroed after every use on retry and failure paths. | Code review of all plaintext paths plus existing deadline tests and `go test -race`. |
| 12 | `local` | `deploy/synology/azath-unseal.sh` invokes `azath synology --config /etc/azath/client-synology.yaml --retry-for 12h`, preserves partial-failure log output, and propagates the command exit status. | `cmd/azath/synology_script_test.go`, `sh -n`, and available `shellcheck --shell=sh`. |
| 13 | `local` | Documentation and `AGENTS.md` describe mount-state skipping, the `--retry-for` flag and default, the `12h` boot helper window, backoff schedule, final-only output, stderr progress, terminal `invalid_blob`, and test limits. | Documentation review and `make test` / `make lint`. |
| 14 | `local` | Existing Docker E2E flows still unlock, deny, fail partially, reject corrupt blobs, and reject disabled devices with the mountinfo mount-state source. | `docker build -f tests/docker/Dockerfile -t azath-docker-e2e .` and `docker run --rm --network none azath-docker-e2e`. |

## Slice 1: Skip already-mounted shares

**Execution writer:** opencode-go/deepseek-v4.1-flash

### Task 1: Add mount-state parsing and skip behavior

Files: `cmd/azath/client.go`, existing `cmd/azath/*_test.go` files listed above, plus focused unit tests.

- [x] Add bounded mountinfo reading from `/proc/self/mountinfo` with a 1 MiB limit and a parser that decodes kernel octal escapes in field 5 and returns share names found at matching `/volume<digits>/<share>` mount points. Keep the parser independent from config validation so it can be table-tested directly.
- [x] Replace the single mount-function seam with a narrow internal dependency seam that carries the mount function and mount-state snapshot function. The production constructor fixes the DSM executable path and `/proc/self/mountinfo`; no environment or executable override is added.
- [x] Update every existing `newSynologyCmdWithMount` test call to inject an empty mount-state snapshot so existing behavior and assertions remain valid.
- [x] In the share pass, take one mount-state snapshot before processing shares. If snapshot reading fails, return a safe `reading mount table:` error before any blob read, RPC, or mount. For each share, if its name is in the snapshot, set result `mounted` and skip blob reading, unsealing, and mounting. Otherwise preserve the existing blob, endpoint failover, plaintext validation, mount, and zeroing behavior.
- [x] Keep text and JSON output in config order and preserve the current single-document JSON schema. Already-mounted shares report `mounted`.
- [x] Add parser tests covering `/volume1/homes`, multiple volumes, share names with decoded spaces/tabs/backslashes, `/volume12/media`, ignored `/volume/homes`, `/volume1/homes/extra`, `/opt/homes`, extra source fields, short lines, and malformed lines.
- [x] Add command tests for: one mounted share plus one unmounted share sends an RPC only for the unmounted share; all shares mounted sends zero RPCs and zero mount calls and exits zero; an already-mounted share with an invalid blob still reports `mounted`; mount-state read failure sends zero RPCs and zero mount calls; JSON remains one document with expected share order.
- [x] Run `go test ./cmd/azath/... -run 'Synology|Mount' -race -count=1` and confirm pass.

### Task 2: Document mount-state skipping

Files: `docs/reference/clients.md`, `docs/runbooks/synology.md`, `docs/reference/runtime.md`, `docs/runbooks/deploy-lan-vps.md`, `docs/testing.md`.

- [x] In `docs/reference/clients.md`, describe the `/proc/self/mountinfo` mount-state check, the `/volume<digits>/<share>` match rule, the one-read-per-pass snapshot, fail-closed read errors, the `mounted` result, and the unchanged synoshare invocation and passphrase exposure.
- [x] In `docs/runbooks/synology.md` and `docs/runbooks/deploy-lan-vps.md`, replace manual-rerun warnings that say reruns attempt already-mounted shares. State that a rerun reports `mounted` for those shares without a Telegram prompt and continue to require inspection of non-mounted failure outcomes.
- [x] In `docs/reference/runtime.md`, update the Synology client bullets with mount-state skipping before RPCs and unchanged endpoint failover and deadlines.
- [x] In `docs/testing.md`, note that unit tests cover positive mount-state skips through the injected snapshot while the Docker container cannot create test mount points under `/volume<digits>/<share>`.
- [x] Run `go test ./cmd/azath/... -race -count=1` after the documentation-only edits to confirm no behavioral regression.

## Slice 2: Retry window and boot helper

**Execution writer:** opencode-go/deepseek-v4.1-flash

**Execution ledger:**
- Progress lines list only retryable failed shares in config order; terminal `invalid_blob` results appear only in final output.
- Negative `--retry-for` fails with `retry-for must be non-negative` before config loading.
- `sleepContext` wraps cancellation internally; the command returns `synology canceled: <cause>` when the caller context cancels.
- Verification run in the worktree: `make test`, `make vet`, `make lint` (0 issues), `go test ./cmd/azath/... -race -count=1`, `sh -n deploy/synology/azath-unseal.sh`, `shellcheck --shell=sh deploy/synology/azath-unseal.sh`, `docker build -f tests/docker/Dockerfile -t azath-docker-e2e .`, and `docker run --rm --network none azath-docker-e2e` all passed.

### Task 3: Add retry loop, backoff, and final-only output

Files: `cmd/azath/client.go`, `cmd/azath/synology_*.go` tests and focused new test cases.

- [x] Add `--retry-for <duration>` with default `0s`. Validate non-negative before loading config, resolve the CA pool, or call mount state. Keep `--timeout` validation and mount deadlines unchanged.
- [x] Refactor one share pass into a reusable helper that takes the mount-state snapshot, evaluates all configured shares in order, records outcomes by index, and returns whether retryable failures exist. Preserve per-endpoint failover, plaintext validation, mount timeout, and plaintext zeroing.
- [x] Implement the retry loop using the same dependency seam extended with an injected clock and sleep; production uses `time.Now` and a context-aware sleep. After the first pass, if `--retry-for` is zero or no retryable failures remain, stop. Otherwise compute the next delay from the `2m`/doubling/`1h`-cap schedule, compare the current time to the retry deadline, stop when expired, sleep for the smaller of the delay and remaining window, write the safe stderr progress line with that actual sleep duration, and run the next pass. Do not reset the delay sequence on partial success. Return the existing cancellation error immediately if the caller context cancels during a pass or sleep.
- [x] Retain terminal `invalid_blob` results across passes without reading the blob again. Retry only shares whose status is `unseal_failed`, `invalid_passphrase`, or `mount_failed`. Stop early when no retryable failures remain even if the window has time left.
- [x] Print text and JSON results only after the final pass, in config order. Keep the existing aggregate nonzero error when any final status is not `mounted`.
- [x] Add deterministic retry tests with fake clock and recording sleep covering: `2m`, `4m`, `8m`, `16m`, `32m`, `1h`, `1h` delays; partial success does not reset backoff; truncated final sleep and boundary pass; no pass after deadline; zero window runs one pass; negative flag rejected; cancellation during sleep and during pass; retry recovery to zero exit; terminal `invalid_blob` mixed with a retryable share; per-pass mount snapshot skip; JSON single document; text final-pass lines; progress line content and absence when no retry is scheduled; no secret or diagnostic leakage in stdout, stderr, or JSON; per-endpoint and mount deadlines still present.
- [x] Run `go test ./cmd/azath/... -race -count=1`.

### Task 4: Update boot helper, reference docs, and AGENTS.md

Files: `deploy/synology/azath-unseal.sh`, `cmd/azath/synology_script_test.go`, `docs/runbooks/synology.md`, `docs/reference/clients.md`, `docs/reference/runtime.md`, `docs/reference/installer.md`, `docs/deployment.md`, `docs/testing.md`, `AGENTS.md`.

- [x] Change `deploy/synology/azath-unseal.sh` to invoke `azath synology --config /etc/azath/client-synology.yaml --retry-for 12h`. Keep the single invocation, log redirection, `set -eu`, and exit propagation.
- [x] Update `TestSynologyScriptSingleInvocation` to expect `--retry-for 12h`, retain both success and failure cases, and check partial results still reach the log. Add a check that the script remains valid with `sh -n` and shellcheck when available.
- [x] In `docs/runbooks/synology.md`, document the helper's 12-hour retry window, backoff schedule, first two hours versus overnight cadence, skipped mounted shares, final-only log results plus retry progress lines, and manual rerun behavior after partial failure.
- [x] In `docs/reference/clients.md`, document the full `--retry-for` contract, outcome retry table, backoff schedule, deadline and cancellation rules, terminal `invalid_blob`, final-only stdout/JSON, and stderr progress format. Keep the live DSM validation limit explicit.
- [x] In `docs/reference/runtime.md`, update the Synology client bullets with `--retry-for`, default `0s`, backoff cap, retry window behavior, and unchanged per-endpoint and mount deadlines.
- [x] In `docs/reference/installer.md` and `docs/deployment.md`, state that the boot helper invokes `azath synology` once with `--retry-for 12h` and that already-mounted shares are skipped without prompts.
- [x] In `docs/testing.md`, update Docker coverage and limits: the helper argument is covered by the script test; retry backoff and mount-state skipping positives are unit-tested; Docker covers command wiring and existing unlock/failure flows but not DSM mount state or 12-hour wall-clock behavior.
- [x] In `AGENTS.md`, replace the Synology CLI contract with the new behavior: `/proc/self/mountinfo` mount-state snapshot and fail-closed errors, skip already-mounted shares, `--retry-for` default `0s`, `2m` doubling to `1h` cap, terminal `invalid_blob`, final-only stdout/JSON with safe stderr progress, unchanged fixed `synoshare --enc_mount` call and one-minute mount deadline, unchanged endpoint failover rules, and the narrow internal seam wording. Keep the Docker E2E and test conventions current.
- [x] Run the full verification commands below.

## Verification commands

```sh
make test
make vet
make lint
go test ./cmd/azath/... -race -count=1
sh -n deploy/synology/azath-unseal.sh
shellcheck --shell=sh deploy/synology/azath-unseal.sh
docker build -f tests/docker/Dockerfile -t azath-docker-e2e .
docker run --rm --network none azath-docker-e2e
```

`make test` and `make lint` are required before marking the plan complete. The Docker suite is required because the Synology boot helper and client flow change. `shellcheck` is optional only when the tool is unavailable; `sh -n` is always required.

## Risks, limits, and rollback

- The mount-state rule depends on DSM mounting encrypted shared folders at `/volume<digits>/<share-name>`. Live DSM 7.2 validation on the target DS420+ remains pending. If DSM uses another mount-point shape, the check fails open to unmounted attempts and requires a parser update; the fail-closed read error path still protects against missing mountinfo.
- A share mounted by another process between the per-pass snapshot and its attempt receives one unnecessary Unseal prompt or mount attempt. The next pass observes the mount and skips it.
- The client cannot distinguish Telegram denial, disabled device, wrong key, or decrypt failure from a random-byte Unseal response, so all of them remain retryable up to the configured window. The gate's prompt interval and approval cache still apply; `--retry-for 0` restores single-pass behavior.
- A final pass may extend total runtime beyond `--retry-for` by its existing per-endpoint and mount deadlines; this is intentional so a prompt at the boundary can complete.
- In-progress retries add only local sleep and progress output; no persistent state or new files are written. Rollback to single-pass behavior is `--retry-for 0`; rolling back the helper is removing the flag. Rolling back mount skipping requires restoring the previous binary; mounted-share reruns then return to prompting for each share.
- Documentation and `AGENTS.md` must change in the same commits as the CLI and helper behavior.

## Post-publication validation

- Owner: deployer. Trigger: a release containing this change is installed on the target DSM 7.2 device. After installation, run `azath synology --config /etc/azath/client-synology.yaml --retry-for 0` while every configured share is already mounted. This blocks declaring rerun skipping verified on DSM. Required evidence: exit status 0, one `<name>: mounted` line per configured share, and no new Telegram approval prompt in the bot chat or server logs.
- Owner: deployer. Trigger: the updated `azath-unseal.sh` is installed as the root boot task. Perform a cold start where the azath server becomes reachable after the NAS boot task's first attempt. This blocks relying on the boot task for full-restart recovery. Required evidence: the helper log shows at least one retry progress line and final `mounted` results, and the shares unlock without a manual rerun.
- Owner: deployer. Trigger: a disposable encrypted shared folder is available with a short retry window and short approval timeout. Let one Telegram request expire unanswered and approve a later retry. This blocks claiming missed-prompt recovery on live DSM. Required evidence: the log shows the retry delay sequence and later `mounted`, with two Telegram prompts separated by the expected retry cadence.
- Owner: deployer. Trigger: after the deployment stays healthy for one overnight period. Inspect `/var/log/azath-unseal.log` and the Telegram chat. This blocks changing the boot task window or backoff schedule based on unverified assumptions. Required evidence: the number of prompts matches the intended relaxed overnight cadence and the log contains no secrets or subprocess diagnostics.
