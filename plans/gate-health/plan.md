# Telegram Gate Health Implementation Plan

> Steps use checkbox (`- [x]`) syntax for tracking.

**Goal:** Expose whether the Telegram approval poll loop is alive through Prometheus metrics, an observability-only `/readyz` field, and an optional best-effort startup notification.
**Out of Scope:** A separate `gatez` endpoint, folding Telegram health into the `/readyz` HTTP status or Kubernetes readiness decision, changes to Unseal fail-closed behavior or approval decisions, startup notifications through any channel other than the existing Telegram gate, and changes to the bot API probing model.
**Skills loaded and used:** skill-loader, codebase-research, learning-lookup, feature-worktree, write, go-best-practices (via skill-loader routing for Go work), diataxis (docs alignment). Learning lookup against `Datadog/Learnings.md` (terms: telegram, metrics, prometheus, readiness, health) returned only unrelated distributed-systems sections; no material advisory guidance applied.

**Execution writer:** opencode-go/deepseek-v4.1-flash

## Background

Issue #50 describes the problem: `pollLoop` in `internal/gate/telegram.go` retries failed `getUpdates` calls every 5 seconds and logs each failure, but successful polls emit no signal. `/readyz` currently checks only `master_key_loaded` (`cmd/azath/serve.go`), and the metrics registry has no poll gauges or counters (`internal/observability/metrics.go`). Operators cannot distinguish an idle gate from a broken poll loop without issuing out-of-band `getUpdates` requests, which displace the live long poll with HTTP 409 responses.

Confirmed code facts:

- `TelegramGate.pollLoop` calls `getUpdates(ctx)` and treats any returned error as a failed poll. Transport errors, non-200 responses, decode errors, and `ok=false` all return errors. The HTTP client timeout is 40 seconds, beyond the 30-second long poll.
- `observability.NewMetrics` creates one custom registry per process with scalar metrics and labelled gate counters. There is no existing poll metric.
- `HealthChecker.ReadyzHandler` returns JSON with only `status` and sets HTTP 503 only when a registered check fails. Registered check names and errors stay out of the response.
- `cmd/azath/serve.go` constructs `TelegramGate` only when `gate.type` is `telegram`. `notifications.telegram` is legacy configuration sharing bot token, chat ID, rate limit, and approval TTL; it has no sender implementation.
- `alerts/azath.yml` carries Prometheus alert rules and `alerts/alerts_test.go` asserts expected rule names.
- `docs/runbooks/deploy-lan-vps.md` states that `/readyz` does not test live Telegram connectivity. `docs/reference/runtime.md` describes `/readyz` and gate behavior.

## Key decisions and rejected alternatives

- **Readyz field, not a separate `gatez` endpoint or readiness status.** The issue lists an observability-only body field first. A separate endpoint adds a route, scrape configuration, and operator workflow, while changing the readiness status would make Telegram outages trigger service restarts that cannot fix an external dependency.
- **Poll age before the first success is measured from gate construction.** Reporting no value leaves an operator without a signal during a startup outage; reporting zero is misleading. This also lets an alert use the gate start time as a baseline.
- **Alert rule excludes a zero timestamp.** Metrics are always registered, so a server with no Telegram gate has a zero gauge. Initializing the gauge to gate construction time when a gate exists and requiring `azath_gate_last_successful_poll_timestamp > 0` in the alert prevents false alerts on gate-less configs without hiding startup failures for configured gates.
- **Alert threshold is a fixed 600 seconds in the shared rule file.** The alert rule cannot read `approval_ttl` from server config. The default `approval_ttl` is 10 minutes in the examples, so 600 seconds matches the common deployment and the rule description tells operators to align the threshold with their configured `approval_ttl`.
- **Shutdown cancellation is not a poll failure.** Closing the gate cancels the in-flight long poll, which returns `context.Canceled`. Counting that error as a poll failure would create a false failure at every restart.
- **Startup announcement reuses the gate's `sendMessage` path and concurrency semaphore, not the per-device prompt interval.** The per-device interval is keyed by device UUID and the announcement has no device. The process sends at most one announcement, so a separate rate limiter adds no protection. The shared semaphore and HTTP helper bound the send, and `Close` cancels it through `sendCtx`.
- **Announcement is asynchronous and logs its own failures.** It returns no error to `serve`, so Telegram latency or failure cannot delay listener startup or change the exit code. The startup values are server name, version, key source, and `mlock_addr_locked`; no paths, tokens, or addresses appear in the message.
- **Concrete `*TelegramGate` method, not a new `Gate` interface method.** Only the Telegram gate exists and only it has a bot chat to notify. Keeping the method on the concrete type avoids widening the interface for hypothetical gates.

## Scope

- Add two unlabelled Prometheus metrics: `azath_gate_last_successful_poll_timestamp` (gauge, Unix seconds) and `azath_gate_poll_failures_total` (counter).
- Instrument the Telegram poll loop for success and non-cancellation failure.
- Add the `gate_last_poll_age_seconds` JSON field to `/readyz` when a Telegram gate is configured, without changing the HTTP status decision.
- Add the `gate.telegram.announce_startup` boolean key, default false, and send one best-effort startup message when true.
- Add a stale-poll alert rule and update runtime, deployment, and `AGENTS.md` documentation.

## Affected components and files

| Component | Files |
|---|---|
| Metrics | `internal/observability/metrics.go`, `internal/observability/metrics_test.go` |
| Telegram gate | `internal/gate/telegram.go`, new tests in `internal/gate/` |
| Health response | `internal/observability/health.go`, `internal/observability/health_test.go` |
| Server config | `internal/config/config.go`, `internal/config/validate.go`, config tests |
| Serve wiring | `cmd/azath/serve.go`, `cmd/azath/serve_test.go` |
| Alerts | `alerts/azath.yml`, `alerts/alerts_test.go` |
| Documentation | `docs/reference/runtime.md`, `docs/runbooks/deploy-lan-vps.md`, `AGENTS.md` |

## Acceptance criteria

| # | Tier | Observable behavior | Check |
|---|---|---|---|
| 1 | `local` | `NewMetrics` registers `azath_gate_last_successful_poll_timestamp` and `azath_gate_poll_failures_total` as single-series metrics with no labels. | Metrics registration test and `/metrics` output. |
| 2 | `local` | A successful `getUpdates` response, including an empty update list, sets the gauge to the completion time in Unix seconds. Each transport, HTTP status, decode, or `ok=false` failure while the gate is running increments the counter once. A context cancellation during `Close` does not increment the counter. | Gate unit tests with fake observer callbacks and a stub HTTP server; serve test scraping `/metrics`. |
| 3 | `local` | With a Telegram gate configured, `/readyz` returns HTTP 200 and a JSON body containing numeric `gate_last_poll_age_seconds`. The value starts from gate construction time until the first successful poll and then measures age from the last successful poll. A large age never changes the HTTP status. Without a Telegram gate, the field is absent. | Gate age tests, health handler tests, and serve `/readyz` test. |
| 4 | `local` | `alerts/azath.yml` contains `AzathGatePollStale` with a zero-timestamp guard and a documented threshold that operators align with `approval_ttl`. | Alert YAML tests and `go test ./alerts/...`. |
| 5 | `local` | A server config omitting `gate.telegram.announce_startup` does not send a startup message. Unknown fields and non-boolean values remain rejected. | Config tests and gate test with announcement disabled. |
| 6 | `local` | With `announce_startup: true`, serve sends one message to the configured chat containing server name, version, key source, and `mlock_addr_locked`. The message has no inline keyboard. `AnnounceStartup` returns before the HTTP request completes. A failed or slow send logs a warning and does not delay listener startup, block a concurrent `Check`, or delay `Close` beyond request cancellation. | Gate tests with blocking and failing stubs, plus a serve wiring test. |
| 7 | `local` | Documentation describes the new metrics, the `/readyz` field and its non-readiness semantics, the startup notification key and best-effort behavior, and the alert rule; `AGENTS.md` records the gate invariants. | Documentation review and `make test` / `make lint`. |
| 8 | `test-drive/staging` | On the deployed LAN server, `/readyz` shows a fresh `gate_last_poll_age_seconds`, and Prometheus shows `azath_gate_last_successful_poll_timestamp` advancing without an out-of-band `getUpdates` probe. | Deployment check recorded in Post-publication validation. |

## Slice 1: Poll metrics and stale alert

### Task 1: Add poll metrics and instrument the Telegram poll loop

Files: `internal/observability/metrics.go`, `internal/observability/metrics_test.go`, `internal/gate/telegram.go`, new or extended gate tests, `cmd/azath/serve.go`, `cmd/azath/serve_test.go`.

- [x] Add `GateLastSuccessfulPoll prometheus.Gauge` with metric name `azath_gate_last_successful_poll_timestamp` and help text that states Unix seconds and the gate start baseline, and `GatePollFailures prometheus.Counter` with metric name `azath_gate_poll_failures_total`. Register both in `NewMetrics`. Add both names to the registration test.
- [x] Give `TelegramGate` a way to receive poll outcome callbacks from `serve` without importing Prometheus into `internal/gate`. The callbacks must be safe to call from the poll goroutine and nil-safe when not configured. Record success with the completion time when `getUpdates` returns nil. Record failure once per failed poll attempt only when the gate context is not canceled.
- [x] In `serve`, wire the gate callbacks to `metrics.GateLastSuccessfulPoll.Set(float64(t.Unix()))` and `metrics.GatePollFailures.Inc()`. When a Telegram gate is created, initialize the gauge to the current Unix time so a configured gate has a nonzero baseline from startup; leave it at zero when no gate is configured.
- [x] Gate tests: a stub returning `{"ok":true,"result":[]}` invokes the success callback with a timestamp near now; a stub returning HTTP 500 invokes the failure callback; a stub that blocks `getUpdates` until `Close` increments no failure on cancellation. Keep tests bounded with existing `waitFor` style and `t.Cleanup(g.Close)`.
- [x] Serve test: boot `runServe` in dev mode against a stub Telegram endpoint that returns success and scrape `/metrics` until `azath_gate_last_successful_poll_timestamp` is greater than zero. Run a second case with a stub returning HTTP 500 and assert `azath_gate_poll_failures_total` becomes at least 1. Reuse the bounded boot/shutdown pattern from `TestServeCmd_DevModeBootAndShutdown`.
- [x] `go test ./internal/observability/... ./internal/gate/... ./cmd/azath/... -race -count=1` passes.

### Task 2: Add the stale-poll alert rule

Files: `alerts/azath.yml`, `alerts/alerts_test.go`.

- [x] Add `AzathGatePollStale` to the `azath` rule group. Use the exact expression `azath_gate_last_successful_poll_timestamp > 0 and time() - azath_gate_last_successful_poll_timestamp > 600`, `for: 1m`, and severity `warning`. The description must state that the threshold should match the configured `approval_ttl` and that operators must not probe `getUpdates` directly.
- [x] Add `AzathGatePollStale` to `TestAlertRules_ExpectedAlerts` and add a focused expression assertion that the rule references the new gauge and has a zero-timestamp guard.
- [x] `go test ./alerts/... -count=1` passes.

## Slice 2: Readyz gate poll age

### Task 3: Track last poll age and expose it in `/readyz`

Files: `internal/gate/telegram.go`, gate tests, `internal/observability/health.go`, `internal/observability/health_test.go`, `cmd/azath/serve.go`, `cmd/azath/serve_test.go`.

- [x] Record gate construction time and last successful poll time in `TelegramGate` under synchronization that also remains race-free while the poll goroutine updates and `/readyz` reads. Add a method that returns the age from the last successful poll, or from gate construction time when no poll has succeeded yet.
- [x] Extend `HealthChecker` with one readiness-detail registration point for observability-only JSON fields. A detail provider returns a value and an enabled flag; the readyz handler merges enabled fields into the existing JSON object. A disabled or panicking provider omits its field and logs the failure, and the HTTP status remains determined only by registered checks. Keep the existing guarantee that check names and errors never appear in the response.
- [x] In `serve`, register the detail `gate_last_poll_age_seconds` only when a Telegram gate is configured. Its value is the gate age in seconds as a JSON number. Update the `ReadyzHandler` comment to name this intentional observability field.
- [x] Gate tests: before a successful poll, age measures from construction; after setting a synthetic last-success time five seconds in the past, age is approximately five seconds; concurrent reads and poll updates pass `go test -race`.
- [x] Health tests: a registered detail appears alongside `status`; an unregistered or disabled detail is absent; a panicking detail is omitted and logged without changing a 200 status; a valid large age value does not change the 200 status.
- [x] Serve test: with a Telegram stub returning success, GET `/readyz` and assert status 200 plus a numeric `gate_last_poll_age_seconds` field. Keep the existing master-key readiness behavior unchanged.
- [x] Update the `/readyz` description in `docs/reference/runtime.md` and the deployment verification section in `docs/runbooks/deploy-lan-vps.md`: the field reports gate poll age for operators, does not test Telegram as a readiness decision, and avoids out-of-band Telegram probes.
- [x] `go test ./internal/gate/... ./internal/observability/... ./cmd/azath/... -race -count=1` passes.

## Slice 3: Optional startup notification

### Task 4: Add the `announce_startup` config key

Files: `internal/config/config.go`, `internal/config/validate.go`, config tests.

- [x] Add `AnnounceStartup bool \`yaml:"announce_startup,omitempty"\`` to `TelegramGateConfig` and a corresponding boolean field to `ValidatedConfig`. Set the validated field from `gate.telegram.announce_startup` in `validateGate`. Missing configuration must yield false.
- [x] Table tests cover: omitted key yields false; `announce_startup: true` yields true; a non-boolean value is rejected by YAML decoding; an unknown key under `gate.telegram` is still rejected.
- [x] `go test ./internal/config/... -race -count=1` passes.

### Task 5: Send one best-effort startup message from the Telegram gate

Files: `internal/gate/telegram.go`, gate tests, `cmd/azath/serve.go`, `cmd/azath/serve_test.go`.

- [x] Extract the existing Telegram `sendMessage` HTTP request, response bound, and error handling into an internal helper used by both approval prompts and announcements. Preserve the existing request contract, 64 KiB response bound, redacted transport errors, and no token logging.
- [x] Add a concrete `AnnounceStartup` method on `TelegramGate` that takes version, key source, and `mlock_addr_locked`, and builds text containing the gate server name and those three values. It must launch at most one asynchronous send, return immediately, skip if the gate is closed, acquire the existing `sends` concurrency slot without blocking or dropping another send, and use a context bounded by shutdown and a short send timeout. Failures log a warning and never return to `serve` or alter approval state.
- [x] Test the shared send helper and announcement: a stub receives one `sendMessage` to the configured chat with the four fields and no inline keyboard; a stub returning HTTP 500 causes a warning log and no error to the caller, and a later `Check` still succeeds; a stub blocking `sendMessage` proves `AnnounceStartup` returns before the response and `Close` cancels the request promptly. Update the existing fake Telegram stub so it tolerates a message with no `reply_markup`.
- [x] In `serve`, after the listeners start and the startup log is emitted, call `AnnounceStartup` only when the validated config enables it. Pass `version`, `string(cfg.MasterKey.Source)`, and `mlocked`. Keep the existing `gate.Gate` interface unchanged; keep a concrete `*gate.TelegramGate` reference for the call.
- [x] Serve test: boot in dev mode with `announce_startup: true` and a stub Telegram endpoint; wait for a captured `sendMessage` body containing the server name, version value, `file`, and `false`. Add a slow-send variant that confirms the gRPC listener and `/readyz` respond before the announcement response completes.
- [x] `go test ./internal/gate/... ./cmd/azath/... -race -count=1` passes.

### Task 6: Update documentation and `AGENTS.md`

Files: `docs/reference/runtime.md`, `docs/runbooks/deploy-lan-vps.md`, `AGENTS.md`.

- [x] In `docs/reference/runtime.md`, document both poll metrics, the gate start baseline and zero value for unconfigured gates, the non-readiness semantics of `gate_last_poll_age_seconds`, and `gate.telegram.announce_startup` with default false and best-effort behavior.
- [x] In `docs/runbooks/deploy-lan-vps.md`, replace the statement that `/readyz` gives no live Telegram signal with instructions to inspect `gate_last_poll_age_seconds` and the poll metrics, and document the optional startup announcement. Keep the rule that operators do not issue direct `getUpdates` probes.
- [x] In `AGENTS.md` under Telegram gate requirements, record that poll metrics count non-cancellation failures, `/readyz` reports gate age without changing the readiness status, and startup announcements are best-effort and share the gate send path. Note that the poll gauge uses no labels.
- [x] Review documentation changes with `make test` and `make lint`.

## Verification

Run from the feature worktree:

- `make test` passes, including `internal/gate`, `internal/observability`, `internal/config`, `cmd/azath`, and `alerts` tests.
- `make lint` passes with no new `go vet` or `golangci-lint` findings.
- Telegram gate wiring and server endpoint changes require the Docker E2E suite: run `docker build -f tests/docker/Dockerfile -t azath-docker-e2e .` and `docker run --rm --network none azath-docker-e2e`.
- Confirm the plan's documentation and `AGENTS.md` updates match the implemented behavior.

## Post-publication validation

- Operator: after the PR merges and the LAN server is redeployed, verify `curl http://127.0.0.1:9090/readyz` includes a numeric `gate_last_poll_age_seconds`, verify Prometheus shows `azath_gate_last_successful_poll_timestamp` advancing and `azath_gate_poll_failures_total` stable, and verify the `AzathGatePollStale` alert loads with a threshold aligned to the server's configured `approval_ttl`. This check blocks closing issue #50 as verified; expected evidence is the recorded `/readyz` output and Prometheus query results without any direct `getUpdates` probe.

## Simplify pass
- 2026-06-12: Test-only simplification in `cmd/azath/serve_test.go` `TestServeCmd_ReadyzGatePollAge`: removed the duplicated JSON decode and the post-`pollHTTP` status re-check; the condition now filters on status and field presence and the decoded body drives all assertions. Production code left unchanged.

## Learning candidates
- 2026-06-12: An httptest handler that blocks on `r.Context().Done()` with an unread request body never observes client disconnect, so it hung on server close; gate send-cancellation tests use a custom `http.RoundTripper` like `internal/gate/telegram_regression_test.go` instead — evidence: `internal/gate/announce_test.go` `TestAnnounceStartupReturnsBeforeSendAndCloseCancels`, `go test ./internal/gate/... -race -count=1`.
