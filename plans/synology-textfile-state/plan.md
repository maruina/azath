# Synology Textfile State Implementation Plan
> Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Let `azath synology --state-file PATH` write the configured shares' mounted state and the last fully successful pass timestamp as a node-exporter textfile after each completed pass.
**Out of Scope:** Server-side metrics, new alert rules in `alerts/` for the NAS, a config `state_file` field, changes to `deploy/synology/azath-unseal.sh` (the runbook tells the operator to add the flag), node-exporter installation, and DSM live validation. No state file is written without the flag.
**Skills loaded and used:** skill-loader, feature-worktree, codebase-research, go-best-practices, cli-best-practices, write, learning-lookup (Datadog/Learnings.md returned no matching sections for node-exporter, textfile-collector, prometheus, atomic-write, or synology)

## Scope and context
Input: GitHub issue [#58](https://github.com/maruina/azath/issues/58). The current `azath synology` command (`cmd/azath/client.go`) runs one or more passes over `cfg.Shares`, reads `/proc/self/mountinfo` before each pass, reports an outcome per share, and retries retryable outcomes when `--retry-for` is positive. The shipped boot helper invokes it with `--retry-for 12h`, so a pass can fail and retry for many hours. A state file written only once at command exit would hide failures during that window. The plan writes the file after every completed pass.

Issue proposal says "client-config or flag". This plan uses `--state-file PATH` only. Config already defines identity, endpoints, shares, and TLS; the deployment chooses where node-exporter reads files, so a deployment flag keeps the validated config schema unchanged and keeps the default behavior off. Rejected alternative: a `state_file` client config key, which would extend `internal/config` validation and duplicate a deployment path in a file shared by `seal` and `synology`.

## Design contract
### Output format
The file is Prometheus text format 0.0.4, without sample timestamps, with one metric family per metric:

```text
# HELP azath_share_mounted Whether the configured share is mounted (1) or not (0).
# TYPE azath_share_mounted gauge
azath_share_mounted{share="homes"} 1
azath_share_mounted{share="media"} 0
# HELP azath_last_unseal_success_timestamp Unix time of the last completed pass with all configured shares mounted.
# TYPE azath_last_unseal_success_timestamp gauge
azath_last_unseal_success_timestamp 1700000000
```

Share lines appear in `cfg.Shares` order. A share line is `1` only when its pass status is `mounted`, which includes shares already found in `/proc/self/mountinfo`. Every other status (`invalid_blob`, `unseal_failed`, `invalid_passphrase`, `mount_failed`) is `0`. Share names are already restricted by `shareNameRegex` to ASCII letters, digits, `_`, `.`, space, and `-`, so quoting a validated name with `%q` produces a valid label value without hidden escaping.

`azath_last_unseal_success_timestamp` is updated to the pass completion time (`deps.now().Unix()`) only when every configured share has status `mounted`. Any other completed pass keeps the timestamp found in the existing file at the same path. A missing, unreadable, oversized (> 64 KiB), or malformed prior file yields `0`.

### State table
| Event | File action |
|---|---|
| Flag `--state-file` absent | Read nothing, write nothing; stdout, stderr, JSON, and exit code stay unchanged |
| Flag set to empty, NUL, or longer than 4096 bytes | Return an error before config load or mount-state read |
| Config load/validation, TLS CA, empty shares, or mount-table read fails before a pass completes | Leave the existing file unchanged |
| Pass completes, all shares `mounted` | Write every share as `1` and timestamp `now` |
| Pass completes, any share not `mounted` | Write `1`/`0` per share and keep the prior timestamp (or `0`) |
| `--retry-for` sleep and later pass | Rewrite the file after every completed pass |
| Cancellation or error inside a pass | Leave the last completed pass file unchanged and return the existing error |
| Write failure | Return `writing state file: ...` immediately and run no later pass or sleep |

The write is atomic through `internal/fsutil` using temp file, fsync, rename, and directory fsync. The file mode is `0644`, independent of umask, because node-exporter commonly runs as an unprivileged user. The parent directory must already exist; `azath synology` does not create it. The temp file suffix stays `.tmp`, so a node-exporter textfile collector that reads `*.prom` never reads a partial file.

### Write location and dependencies
Add a mode-aware atomic write function in `internal/fsutil/atomic.go`; `fsutil.Write` keeps its `0600` behavior by delegating to it. Existing `fsutil.Write` callers are `cmd/azath/seal.go`, `cmd/azath/config_newdevice_cmd.go`, and `cmd/azath/config_toggle_cmd.go`; their mode and behavior do not change.

The state logic lives in a new `cmd/azath` file. `newSynologyCmdWithDeps` gains the state path and writes after each pass that `runSynologyPass` returns without error. The existing `synologyDeps.now` supplies the timestamp so tests control time without new seams. Rendering is a pure function over `*config.ClientConfig`, the pass `statuses` slice, and the timestamp.

Material guidance: `Learning lookup` found no matching sections. `Writing the timestamp before the pass outcome is known` would mark failed retries as successful, so the write occurs after `runSynologyPass` returns `statuses`.

## Acceptance criteria
- **AC1 (local):** With `--state-file PATH` and a completed pass, PATH contains one `azath_share_mounted{share="..."}` sample per configured share in config order, `1` for `mounted` and `0` for each failure status, plus one `azath_last_unseal_success_timestamp` sample. `expfmt.TextParser` parses the file without error, the file mode is `0644`, and no `.azath-*.tmp` file remains.
- **AC2 (local):** A pass where every share is `mounted` writes the injected current Unix time. A pass with any non-mounted share preserves the non-zero timestamp from the existing file, and yields `0` when the prior file is missing, oversized, unreadable, or lacks a valid non-negative decimal timestamp.
- **AC3 (local):** With retries, each completed retry pass rewrites the file: failed shares show `0` while retrying, and the first fully successful pass writes all `1` and the new timestamp. A state write failure after a pass returns an error, stops later passes and mounts, and returns nonzero even when all shares mounted.
- **AC4 (local):** Without `--state-file`, no file is created or read and existing `synology` output and exit behavior are unchanged. `--state-file ""`, a NUL byte, or a path longer than 4096 bytes fails before config loading. Pre-pass failures and cancellation inside a pass leave an existing state file byte-for-byte unchanged. A missing parent directory returns an error containing `writing state file:`.
- **AC5 (local, Docker):** The network-isolated Docker E2E suite runs `azath synology --state-file` with a denied pass and an approved pass and observes `0`/`0` timestamp then `1`/`1` with a nonzero timestamp from the same container path.
- **AC6 (production):** On a NAS with node-exporter reading the configured textfile directory, a scrape exposes the shares as `azath_share_mounted` and the last success value as `azath_last_unseal_success_timestamp`; an alert such as `azath_share_mounted == 0` or `time() - azath_last_unseal_success_timestamp > 900` evaluates against those series.

## Tasks
### Task 1: Add mode-aware atomic file write
- [x] Change `internal/fsutil/atomic.go` so an exported mode-aware function takes the target path, bytes, and `os.FileMode`, creates the temp file in the target directory, applies the requested mode with `Chmod`, writes, fsyncs, closes, renames, and fsyncs the directory. Keep `fsutil.Write(path, data)` calling it with `0600` so config and seal writes keep their restrictive permissions.
- [x] Add `internal/fsutil/atomic_test.go` covering `0600` for `Write`, the requested mode including `0644` under a restrictive umask, replacement of an existing file, no leftover `.azath-*.tmp` on success or failure, and an error for a missing parent directory.

### Task 2: Write and read the synology state file
- [x] Add `--state-file` to `newSynologyCmdWithDeps`, validate its length/content before config loading when the flag is set, and leave the command behavior unchanged when it is absent.
- [x] Add pure rendering and bounded prior-timestamp parsing functions plus the write call after each pass that `runSynologyPass` completes without error, using `deps.now().Unix()` and `fsutil` with mode `0644`. Propagate a write error immediately as `writing state file: ...`.
- [x] Add focused tests in `cmd/azath` using `t.TempDir()`, the existing fake unsealer or mount/state seams, and injected `now`: success, partial failure, failure statuses, timestamp carry-forward and malformed prior file, retries with a failing then successful pass, write failure stopping retries, absent flag, invalid flag values, pre-pass errors, and cancellation. Parse the produced file with `github.com/prometheus/common/expfmt`; run `go mod tidy` to mark `github.com/prometheus/common` as a direct module requirement.

### Task 3: Cover the flag in Docker E2E
- [x] Extend the synology section of `tests/docker/e2e_test.go` to pass `--state-file` with a container-local path, assert `0` values and timestamp `0` after the denied pass, and assert all shares `1` with a nonzero timestamp after the approved pass.

### Task 4: Update documentation and agent guidance
- [x] Update `docs/reference/clients.md` Synology section with the flag, output format, state table, mode, timestamp rules, parent-directory requirement, and per-pass retry write behavior.
- [x] Update `docs/runbooks/synology.md` with a node-exporter textfile how-to: add `--state-file /var/lib/node_exporter/textfile/azath.prom` to the installed helper's `exec` line, mount the same directory into node-exporter with `--collector.textfile.directory`, explain the `0644` read access, and show example query expressions for unmounted shares and a stale success timestamp.
- [x] Update `AGENTS.md` Synology CLI section and `docs/testing.md` Docker coverage text for the flag and the new checks.

**Execution writer:** GLM-5.3-Flash (opencode-go/glm-5.3-flash)

**Ledger notes:**
- The Docker E2E denied pass observes one share (`homes`) because the denial flow intentionally uses a single-share config so no second waiting request can remain; the approved pass observes both `homes` and `media` as `1` with a nonzero timestamp. This satisfies the AC5 intent (share values `0` and timestamp `0`, then share values `1` and a nonzero timestamp) with the existing single-share denial design.
- `go mod tidy` also removed stale `go.sum` hashes for older `golang.org/x/crypto`, `x/net`, and `x/sys` versions; no module version changed.
- The mode-aware write is `fsutil.WriteMode`; platform umask tests use two tiny build-tagged test files (`umask_unix_test.go`, `umask_other_test.go`) because `syscall.Umask` returns the old mask only on Unix.
- The simplify pass moved the `setUmask` test helper into test files so production builds contain no test-only hook.

## Learning candidates

- 2026-01-27: A parent test's `defer closeServer()` runs when the parent test function returns, which happens before parallel subtests resume, so a gRPC server started at parent level is already stopped when parallel subtests execute their RPCs and every unseal fails with `connection refused` — start shared servers per parallel subtest. — evidence: `cmd/azath/synology_state_test.go` `TestSynologyStateFilePriorFileProblemsYieldZeroTimestamp` comment, reproduced with a minimal parallel-subtest test returning `unseal_failed` until the server moved into each subtest.

## Documentation and AGENTS.md impact
`docs/reference/clients.md`, `docs/runbooks/synology.md`, `docs/testing.md`, and `AGENTS.md` change because the command gains a flag, a file contract, and a deployment step. `deploy/synology/azath-unseal.sh` stays unchanged, so `cmd/azath/synology_script_test.go` and installer tests keep their current coverage. `examples/client-synology.yaml` stays unchanged because the flag is not config.

## Verification
Run from the feature worktree:

```sh
make test
make lint
docker build -f tests/docker/Dockerfile -t azath-docker-e2e .
docker run --rm --network none azath-docker-e2e
sh -n deploy/synology/azath-unseal.sh
shellcheck --shell=sh deploy/synology/azath-unseal.sh
```

Limits: container tests verify binary wiring and format, not node-exporter, DSM Task Scheduler, or real `/volume<digits>/<share>` mounts. A textfile written only during a pass persists between runs, so monitoring also needs a timestamp-age or missing-series check; the runbook shows both.

## Post-publication validation
- Before relying on the NAS monitor, the operator enables `--state-file` in the installed boot helper and node-exporter's textfile collector, then confirms one scrape exposes both metric families with the expected share labels. Owner: operator deploying the NAS; evidence: scrape output or query result.
- After a real approved boot pass on DSM 7, confirm the file shows `1` for each mounted share and a current timestamp. Owner: operator; evidence: textfile contents and `azath-unseal.log` from the same pass.
