# Telegram Callback Feedback Implementation Plan

> Steps use checkbox (`- [x]`) syntax for tracking.

**Goal:** Answer Telegram approval callbacks, edit prompts to show their outcome, and use configured device names in callback outcomes and logs.
**Out of Scope:** Share names and client-supplied share metadata; KMS protocol changes; changes to approval authority, gate configuration, approval-cache scope, or new metrics.
**Skills loaded and used:** skill-loader, go-best-practices, codebase-research, learning-lookup (no relevant sections), write, feature-worktree

**Execution writer:** opencode-go/deepseek-v4.1-flash

## Scope

- Answer authorized callback queries with `answerCallbackQuery` for approved, denied, expired, already-decided, and no-longer-pending outcomes.
- Edit the prompt that supplied the callback to append its outcome and remove the inline keyboard.
- Keep callback feedback best-effort and bounded so it cannot change approval state, delay approval waiters, or prevent gate shutdown from zeroing the bot token.
- Resolve canonical device UUIDs through the server's config-derived `devices[]` lookup and use the registered device name in callback outcomes and logs.
- Update runtime, testing, and `AGENTS.md` documentation.

## Context and decisions

- Issue #50's follow-up comment reports four UX gaps from the LAN deploy: no callback answer, no prompt edit, no signal for which share an unseal request belongs to, and cache-hit logs that show the UUID prefix instead of the device name. This plan addresses callback feedback and device names; share names are explicitly excluded.
- The gate currently performs every Telegram HTTP call through send paths that share the `sends` semaphore, redact transport errors, and bound response reads. Callback feedback must follow the same contract.
- `cmd/azath/serve.go` already builds a canonical UUID to `server.DeviceInfo` map from validated `devices[]` config. The gate receives the same names in `gate.Device` during `Check`, but callbacks for an expired, denied, or cache-hit prompt can arrive when no pending request holds that name.
- `internal/gate/telegram.go` currently applies an approval callback even when no pending request exists, and repeated approve clicks overwrite the approval-cache expiry. The new behavior preserves late approval for an undecided request, records a bounded decision history so repeated callbacks answer `Already decided`, and never extends or recreates the approval cache for a duplicate callback.
- Learning lookup: `Datadog/Learnings.md` returned no relevant section for Telegram callbacks; no advisory guidance applied.
- Rejected alternative: perform `answerCallbackQuery` and `editMessageText` synchronously in `getUpdates`. That would hold the poll loop and approval coordination on Telegram network latency, adding a new availability failure to the gate.
- Rejected alternative: pass share or device names in client metadata. Share names have no authenticated source and are spoofable. Device names come from validated local config, so the server already has the authoritative mapping.
- Rejected alternative: store the current prompt message ID on the pending request and edit that ID from a callback. An old callback could then edit a replacement prompt. The callback query's own message ID identifies the correct message.

## Callback behavior contract

| Callback state | Answer text | Prompt edit | Pending and cache effect |
|---|---|---|---|
| Wrong user, wrong chat, or missing chat | None | None | None; no outbound Telegram request |
| Signed, unexpired, and timestamp matches current pending, approve | `Approved ✓` | Approved outcome and empty inline keyboard | Finish pending as approved; record bounded decision history; set cache when TTL is positive |
| Signed, unexpired, and timestamp matches current pending, deny | `Denied ✗` | Denied outcome and empty inline keyboard | Finish pending as denied; record bounded decision history; no cache |
| Previously decided callback matching decision history for its UUID and timestamp | `Already decided` | Recorded outcome and empty inline keyboard | Do not change pending, extend cache, or recreate expired cache |
| Signed, unexpired approve, no pending, and no recorded decision | `Approved ✓` | Approved outcome and empty inline keyboard | Record bounded decision history; add cache only when TTL is positive and no unexpired cache entry exists; preserve late-approval behavior |
| Signed, unexpired deny, no pending, and no recorded decision | `Request no longer pending` | No-longer-pending outcome and empty inline keyboard | Record bounded decision history; no cache |
| Signed, unexpired callback for a replacement request with a different pending timestamp and no recorded decision | `Request no longer pending` | No-longer-pending outcome on the callback's message only | Do not change the replacement pending request or cache |
| Valid signature but expired timestamp | `Request expired` | Expired outcome and empty inline keyboard | None |
| Malformed, tampered, or unsigned callback data | `Request no longer pending` | None | None |

Outcome text includes the resolved device name, such as `Approved at 18:14 UTC · synology`. Both the answer text and the prompt-edit suffix include the resolved device name; the answer labels in the table show the outcome prefix, for example `Approved ✓ · synology` and `Approved at 18:14 UTC · synology`. An authorized callback with unverifiable data receives only the generic answer. Prompt edits use the callback query's message ID and configured chat ID, and append the outcome to the Telegram-provided message text after signature verification. Repeated edits replace the prior outcome suffix instead of duplicating it. If the message text or message ID is absent, the answer still runs and the edit is skipped. Answer text stays within Telegram's 200-character limit and edit text within its 4096-character limit; an oversized device name is omitted or the edit is skipped without sending an oversized request.

## Affected components and files

| Component | Files |
|---|---|
| Telegram gate | `internal/gate/telegram.go`, `internal/gate/telegram_test.go`, `internal/gate/blocking_test.go`, `internal/gate/announce_test.go`, `internal/gate/poll_test.go`, `internal/gate/telegram_regression_test.go`, `internal/gate/bounds_test.go`, `internal/gate/api_failure_test.go`, `internal/gate/response_bounds_test.go` |
| Device name lookup wiring | `cmd/azath/serve.go` |
| Docker Telegram suite | `tests/docker/e2e_test.go` |
| Documentation | `docs/reference/runtime.md`, `docs/testing.md`, `AGENTS.md` |

## Acceptance criteria

| # | Tier | Observable behavior | Check |
|---|---|---|---|
| 1 | `local` | A valid approve or deny callback matching the current pending request answers the callback with the mapped toast, edits only that callback's prompt message with the outcome and empty inline keyboard, and finishes the pending request. Wrong-user, wrong-chat, and missing-chat callbacks send no answer or edit and change no state. | Gate tests with an extended fake Telegram server that records `/answerCallbackQuery` and `/editMessageText` bodies and counts outbound calls. |
| 2 | `local` | Stale, replacement, expired, duplicate, malformed, and tampered callbacks follow the callback behavior contract. A replacement pending request remains pending, stale callbacks do not approve or cache, and repeated callbacks answer `Already decided` without extending or recreating the approval cache. Prompt edits stay idempotent and within Telegram text limits. | Focused gate tests for each state-table row, including direct cache-expiry comparisons, duplicate callbacks after cache expiry, replacement-request checks, and oversized display-text cases. |
| 3 | `local` | The gate uses the server's canonical UUID to device-name lookup in callback outcomes and approval logs. A cache-hit or stale callback logs and displays the registered `devices[].name`; an unknown UUID falls back to the UUID prefix without failing the callback. | Gate tests with a configured name lookup and a capturing `slog` handler; Docker E2E assertion that a configured device name appears in the answer and edit payloads. |
| 4 | `local` | Callback answers and edits use the shared send concurrency limit, nonblocking slot acquisition, bounded request timeouts, the 64 KiB response bound, and redacted transport errors. A failed, slow, or dropped answer or edit logs a warning and never changes the approval decision, blocks `Check`, or delays `Close` beyond cancellation. New notification goroutines join the gate wait group before shutdown can zero the bot token. | Gate tests with blocking, failing, oversized, and saturated Telegram stubs plus transport error assertions and race detection. |
| 5 | `local` | Documentation describes callback answers and prompt edits, their best-effort limits, stale-callback behavior, and device-name resolution. `AGENTS.md` records the new gate invariants. | Documentation review plus `make test` and `make lint`. |
| 6 | `test-drive/staging` | The Docker E2E Telegram stub handles `/answerCallbackQuery` and `/editMessageText`, includes message ID and text in callback updates, and verifies callback feedback, repeated approve handling, silent hostile callbacks, and the configured device name without exposing credentials. | `docker build -f tests/docker/Dockerfile -t azath-docker-e2e .` and `docker run --rm --network none azath-docker-e2e`. |

## Tasks

### Task 1: Extend the Telegram API helper and callback update parsing

- [x] Update `getUpdates` callback parsing in `internal/gate/telegram.go` to retain the callback query ID, message ID, and message text. Preserve the 1 MiB update response bound and existing authorization checks.
- [x] Generalize the Telegram HTTP request helper so `sendMessage`, `answerCallbackQuery`, and `editMessageText` share the same request creation, bot-token URL handling, 64 KiB response bound, `ok` decoding, HTTP status handling, and redacted transport errors. Do not log request bodies, callback data, or message text.
- [x] Separate callback signature verification from expiry classification so the gate can distinguish a valid signed expired callback from malformed or tampered data.
- [x] Update all gate test stubs that treat unknown Telegram paths as `getUpdates` to handle `/answerCallbackQuery` and `/editMessageText` explicitly and record their payloads. Include message ID and text in callback updates.
- [x] Run `go test ./internal/gate/... -race -count=1`.

### Task 2: Add device-name lookup and callback feedback processing

- [x] Add a gate option that accepts a read-only canonical UUID to device-name map, copy the map at construction, and use it to resolve callback names without mutating config-owned data. Existing gate tests without a lookup keep the UUID-prefix fallback.
- [x] Implement callback processing for the behavior contract: decide pending, bounded decision history, and cache changes under the mutex, resolve the device name from the configured lookup or the matching pending request, and launch callback notifications outside the mutex. Record a decision entry for every applied approve or deny decision, including late approvals, keyed by canonical UUID and callback timestamp with the outcome and callback expiry. Prune expired entries, bound the map at `maxTrackedDevices`, and evict the earliest-expiring entry when full. A duplicate callback matching a recorded decision must not recreate or extend the approval cache, even after cache expiry, and a late approval must not overwrite an existing unexpired cache entry.
- [x] Make `answerCallbackQuery` and `editMessageText` best-effort with the shared send semaphore, nonblocking slot acquisition, a bounded send timeout, and wait-group accounting that completes under the gate mutex before `Close` can zero secrets. An edit uses the callback message ID, configured chat ID, the callback message text plus the outcome, and `reply_markup` with an empty `inline_keyboard`. Replace an existing outcome suffix rather than appending a duplicate. Skip the edit when signed data is invalid or message fields are absent, and keep answer and edit text within Telegram's limits.
- [x] Preserve late approval for an undecided request when no pending request exists. Do not refresh, recreate, or extend the approval-cache expiry for repeated or previously decided callbacks, and do not let stale callbacks alter a replacement pending request.
- [x] Replace UUID-prefix approval log names with the resolved device name for matching, late, and cache-hit callbacks where a name is known. Do not write a fresh `gate: unseal approved` log for an ignored stale or duplicate callback.
- [x] Add table and focused gate tests for every callback contract row, prompt edit contents, idempotent outcome replacement, keyboard removal, answer and edit text limits, name resolution and fallback, cache-expiry preservation and post-expiry duplicate rejection, decision-history pruning and bound, stale replacement isolation, failure/slow/dropped notifications, shutdown drain, response bounds, and transport error redaction. Keep existing callback rejection, cancellation, timeout, rate-limit, waiter-limit, and announce tests passing.
- [x] Run `go test ./internal/gate/... -race -count=1`.

### Task 3: Wire the configured device lookup in `serve` and extend Docker E2E

- [x] In `cmd/azath/serve.go`, build the canonical UUID to device-name map from the same validated `devices[]` entries used by the KMS server and pass it to `gate.NewTelegramGate` when a Telegram gate is configured. Keep the existing `gate.Gate` interface unchanged. The Docker E2E assertion in this task verifies this serve wiring through a configured device; do not add a duplicate serve harness.
- [x] In `tests/docker/e2e_test.go`, extend the Telegram stub to accept `/answerCallbackQuery` and `/editMessageText`, include message ID and message text in callback updates, and record answer and edit payloads. Assert that approve and deny callbacks answer and edit the prompt with the configured device name, a repeated approve answers `Already decided` without extending the approval cache, and hostile wrong-user and wrong-chat callbacks produce no answer or edit. Keep the stub's 64-byte callback-data limit, bounded waits, disposable credentials, and process cleanup.
- [x] Run `go test ./cmd/azath/... -race -count=1` and the Docker E2E commands in Verification.

### Task 4: Update documentation and `AGENTS.md`

- [x] In `docs/reference/runtime.md`, document callback answers, prompt edits with keyboard removal, stale and duplicate callback behavior, non-extension and non-recreation of approval-cache expiry, device-name resolution from `devices[]`, and best-effort send limits including shutdown drainage.
- [x] In `docs/testing.md`, describe the Docker Telegram stub's callback answer and prompt edit coverage and its hostile-callback checks. Keep the existing limits on what the Docker suite proves.
- [x] In `AGENTS.md` under Telegram gate requirements, record that authorized callbacks answer and edit their own prompt, stale or duplicate callbacks never mutate pending state or extend or recreate cache TTL, notification sends stay best-effort and share the send path, and device names come from the config-derived UUID lookup. Preserve the existing invariants for one pending approval per device, callback binding, cache scope, and send bounds.
- [x] Confirm no client-config, KMS protocol, share-name, metric, or deployment documentation changes are needed.

## Verification

Run from the feature worktree:

- `make test` passes for all packages, including gate regression, bounds, concurrency, and race tests.
- `make lint` passes with no new `go vet` or `golangci-lint` findings.
- Telegram gate and test-wiring changes require the Docker E2E suite: run `docker build -f tests/docker/Dockerfile -t azath-docker-e2e .` and `docker run --rm --network none azath-docker-e2e`.
- Confirm every callback behavior table row has a focused test and every acceptance criterion maps to a check.

## Documentation and `AGENTS.md` impact

- `docs/reference/runtime.md`: callback feedback, best-effort limits, stale-callback rules, cache TTL behavior, and device-name resolution.
- `docs/testing.md`: Docker Telegram stub callback answer and edit coverage.
- `AGENTS.md`: Telegram gate invariants for callback responses, stale and duplicate callback handling, notification bounds, and config-derived device names.
- `README.md`, client docs, KMS protocol, configuration schema, metrics, and deployment guides need no change.

## Post-publication validation

- Operator: after the PR merges and the LAN server runs the release, approve or deny one disposable request and confirm the Telegram toast and edited prompt with its inline keyboard removed. Trigger a repeated approve and confirm `Already decided` without extending or recreating the approval cache, and confirm the journal logs the registered device name for cache-hit approvals. This check blocks marking issue #50's UX finding resolved; expected evidence is recorded Telegram screenshots or message text plus the matching journal lines.

**Execution ledger (ungrouped run, all tasks in one pass):**

- Focused callback feedback tests live in `internal/gate/callback_feedback_test.go`; existing stubs in `telegram_test.go`, `poll_test.go`, and `api_failure_test.go` now handle `answerCallbackQuery` and `editMessageText` explicitly and record payloads.
- Callback update parsing retains the callback query ID, message ID, and message text. Signature and format verification stay in `decodeCallbackData`; `callbackExpired` classifies valid signed callbacks with future or expired timestamps.
- `WithDeviceNames` copies the canonical UUID to name map at construction. Callback name resolution prefers the configured lookup, then the matching pending request, then the first eight UUID characters. `serve` builds and passes the map from validated `devices[]`.
- Decision history is bounded to `maxTrackedDevices` entries, pruned after the callback expiry, and evicts the earliest-expiring entry when full. Duplicate callbacks answer `Already decided` from history without touching pending state or approval-cache expiry.
- Callback answers and prompt edits share the send semaphore through non-blocking acquisition, use a 10-second timeout per request, join the gate wait group under the mutex, and log warnings on failures, dropped slots, or limit-skipped edits. Oversized device names are omitted from answers/outcomes; an edit over 4096 runes is skipped.
- Verification run in the worktree: `make test` (all packages pass, race), `make lint` (`go vet` and `golangci-lint` report 0 issues), `docker build -f tests/docker/Dockerfile -t azath-docker-e2e .` and `docker run --rm --network none azath-docker-e2e` (`TestDockerUnlock` passes with callback feedback assertions).
- Confirmed no client-config, KMS protocol, share-name, metric, or deployment documentation changes are needed. No new learning candidates: execution matched the plan assumptions.
- Simplify pass: collapsed the three repeated `recordDecisionLocked`/feedback blocks in `applyCallback` into one linear section with a label-and-prefix switch; operation order within the locked section is unchanged. `make test`, `make lint`, and the Docker E2E suite all pass.

## Learning candidates

- 2026-12-18: Plan review found that the late-approval callback row omitted decision-history recording and an unexpired-cache guard, which allowed a second late approve to extend the approval-cache TTL — evidence: `plans/telegram-callback-feedback/plan.md` callback behavior contract and Task 2.
