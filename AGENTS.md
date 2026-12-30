# azath
Homelab KMS for Talos Linux disk encryption and Synology encrypted shared-folder unsealing. Implements the Talos KMS gRPC protocol with AES-256-GCM, Telegram approval, and config-driven device disablement.

This file is the agent reference for working in the repo. Keep only `README.md` and `AGENTS.md` as root Markdown files. Keep implementation plans under `plans/` and all other documentation under `docs/`. Source code, scripts, configuration, examples, and `LICENSE` stay in their functional directories. `README.md` is the project entry point; `docs/README.md` indexes the guides, reference, architecture, and security policy. Keep task steps in how-to guides, factual behavior and limits in reference, and design context in explanation. Add a tutorial only for a tested, guided learning path.

## Commands
```bash
make build              # build bin/azath (version + commit injected via ldflags)
make test               # go test ./... -v -race -count=1
make lint               # go vet + golangci-lint
make vet                # go vet only
make mutation-test      # diff-scoped Gremlins mutation testing (internal/ packages)
make mutation-test-pkg  # full Gremlins run on MUTATION_PKG (default ./internal/gate)
make release-check      # read-only GoReleaser snapshot & archive validation in a temp copy
make clean              # remove bin/
```

## MVP scope
- Master key source: local raw 32-byte file only.
- Gate: Telegram only. Every successful Unseal must pass Telegram approval or approval cache.
- Device source of truth: `devices[]` in server config.
- Theft response: set `devices[].disabled: true` and deploy the config and restart every server.
- Config is the sole device authority; no persistent registry or wipe state.
- azath serves plaintext h2c gRPC on loopback only; Caddy terminates TLS externally.
- One LAN server is sufficient; LAN + VPS is optional redundancy. The server's storage, networking, and DNS must not depend on a shared folder it unlocks.
- Synology unlocks all configured shares in one sequential invocation.

## Module
`github.com/maruina/azath` — Go 1.27. Entry point: `cmd/azath/main.go`.
Subcommands: `serve`, `synology`, `seal`, `config validate`, `config new-device`,
`config enable-device`, `config disable-device`.

## Directory structure
```text
alerts/          # Prometheus alert rules + tests
cmd/azath/       # cobra entry point + subcommands
internal/
  config/        # Load, LoadFromBytes, Validate, SafeAttrs
  crypto/        # Sealer, Zero, ZeroOnReturn
  fsutil/        # atomic file write
  gate/          # Telegram approval gate
  keymanager/    # master key lifecycle and sealer creation
  observability/ # slog, Prometheus, health HTTP
  secret/        # op:// resolution
  server/        # KMS gRPC server
  testutil/      # shared test helpers
```

## Code conventions
- Errors: `fmt.Errorf("context: %w", err)`, lowercase, no trailing punctuation.
- Stubs: `fmt.Errorf("<cmd>: not yet implemented")`.
- Prefer `strings.CutPrefix` over `HasPrefix` + `TrimPrefix`.
- Prefer `cmp.Compare` in sort comparators.
- Sets use `map[K]struct{}`.
- No testify.
- Table tests use a `mutate func(*T)` field instead of switching on test names.
- Shared test helpers go in `internal/testutil/`.

## Testing conventions
- `t.Parallel()` on top-level tests and subtests unless using `t.Setenv`.
- Use `t.Context()` in tests.
- Use `httptest.NewRequestWithContext`.
- Do not call `t.Fatalf` from goroutines; use `t.Errorf` plus return or collect errors in a channel.
- Run `make test` before marking work complete; it does not run Docker E2E.
- Use `pgregory.net/rapid` for stateful invariant property tests (such as `TestTelegramGateInvariants` in `internal/gate/property_test.go`) with deterministic clocks and in-memory transports. `make mutation-test` (`.gremlins.yaml`) is an advisory check for assertion strength on changed lines in `internal/`; pass `BIN_DIR=/tmp/azath-bin` (or `GREMLINS=<path>`) when running `make build` or `make mutation-test` in a read-only worktree.
- For changes to the Telegram gate, client/server wiring, endpoints, or Synology boot helper, also run `docker build -f tests/docker/Dockerfile -t azath-docker-e2e .` and `docker run --rm --network none azath-docker-e2e`. CI runs the same suite in the `Docker E2E` job. Coverage and limits are in `docs/testing.md`.
- Keep Docker tests isolated: disposable secrets, no real Telegram/1Password/NAS access, bounded waits, and process cleanup. Container success does not establish DSM or systemd compatibility.

## Config rules
- `server.listen` and `server.metrics_listen` must be explicit loopback addresses, e.g. `127.0.0.1:7800` and `127.0.0.1:9090`.
- `server.name` is required with Telegram gate.
- `master_key.source` must be `file`.
- `gate.type` must be `telegram`.
- `devices[].name` must be unique. Server device UUIDs must parse and be unique after canonicalization; client config requires canonical UUID strings.
- `devices[].disabled: true` denies Seal and Unseal before Telegram.
- An empty `devices: []` is valid as a `config new-device` bootstrap stub; `config new-device` appends, it does not synthesize a complete config.
- `*_ref` fields must be `op://<vault>/<item>/<field>`.

## Crypto and key handling
- Blob format: `[4-byte instance tag | 12-byte nonce | ciphertext + GCM tag]`.
- Nonce = 4-byte random prefix + 8-byte atomic counter seeded at construction.
- Every plaintext key/passphrase/master-key slice must be zeroed immediately after use with `crypto.Zero` or `crypto.ZeroOnReturn`.
- Do not log or return key material, sealed blobs, passphrases, or bot tokens in errors.
- Do not convert key/passphrase bytes to strings except at unavoidable external API/exec boundaries; document any exception.
- Known limitation: Go's AES expanded key schedule cannot be zeroed.

## Server invariants
- `Seal` only accepts configured, enabled devices in `devices[]`.
- `Unseal` returns `codes.OK` plus random bytes for every failure path.
- Disabled, unknown, gate-denied, decrypt-error, wrong-instance, and panic paths must be indistinguishable to callers.
- Disabled devices must not trigger Telegram prompts or use approval cache.
- `NewGRPCServer` must keep `grpc.MaxRecvMsgSize(1 << 20)` and panic recovery.
- Drain RPCs with gRPC graceful shutdown before shutdown. Gate close drains its own work before zeroing secrets.

## Telegram gate requirements
- Gate zero value is denied.
- Wrong user, wrong chat, malformed callback data, stale callback data, and tampered callback data must not approve.
- One pending approval per device UUID.
- Telegram button `callback_data` must be 1–64 bytes. Test stubs must enforce this limit.
- Approval callbacks must be bound to the original pending request; an old callback must not approve or remove a replacement request.
- Authorized Telegram callbacks answer the callback query and edit the callback's own prompt message to append the outcome and remove the inline keyboard. Wrong user, wrong chat, or missing chat sends no outbound Telegram request. Malformed, tampered, or unsigned serialized data answers `Request no longer pending` without an edit.
- Stale, expired, and duplicate callbacks must not mutate pending state or extend or recreate approval-cache expiry. A stale replacement callback edits only its own message. A duplicate matching recorded decision history answers `Already decided` with the recorded outcome. Late approval preserves unexpired cache entries and adds a cache entry only when TTL is positive and no unexpired entry exists.
- Callback answers and prompt edits are best-effort, share the send semaphore and non-blocking slot acquisition, use bounded request timeouts and response bounds, and join the gate wait group under the mutex so `Close` drains them before zeroing secrets. Failures and dropped slots log warnings and never change decisions, block `Check`, or delay `Close` beyond cancellation.
- Device names in callback answers, prompt outcomes, and approval-denial logs come from the config-derived canonical UUID to `devices[]` name lookup passed to the gate. An unknown UUID falls back to the UUID prefix. Callback answer and edit text must stay within Telegram's 200-character and 4096-character limits.
- `serve --telegram-api-base` requires `--dev`. Use only disposable tokens with test endpoints; never use the override in production.
- Pending entries must be deleted on approve, deny, timeout, context cancellation, and API error.
- Check waits for approval or denial. There is no Pending result or retry protocol.
- Approval cache is in-memory only. The gate supports zero TTL internally and still completes current waiters, but server config validation rejects zero TTL. Do not document `approval_cache_ttl: 0s` as a supported server setting.
- HTTP timeout must exceed the 30-second Telegram long poll. Bound JSON response reads (64 KiB send, 1 MiB updates).
- Telegram API failures fail closed.
- Poll metrics count non-cancellation failures: `azath_gate_poll_failures_total` increments for transport, HTTP status, decode, and `ok=false` errors, but not for the long poll canceled by gate shutdown. The `azath_gate_last_successful_poll_timestamp` gauge uses no labels, is baselined at gate construction time for a configured gate, and stays 0 without a Telegram gate.
- `/readyz` reports `gate_last_poll_age_seconds` when a Telegram gate is configured. It is observability only: the HTTP status still depends only on the master key check.
- Startup announcements (`gate.telegram.announce_startup`, default `false`) are best-effort, sent at most once after listeners start, share the gate send path and concurrency limit, and alter no approval state.

## Deploy
- `deploy/` contains deployment examples and installer scripts. `cmd/azath/synology_script_test.go` reads the shipped Synology helper to test the `--retry-for 12h` invocation and per-share failure handling; preserve that coverage when changing the script.
- Installer candidate staging: verify `azath --version` from a root-only staging file in `/usr/local/bin` and never execute the candidate from the temporary directory. Remove the staging file on same-identity runs, failures, and signals.
- Installer validation: run `docker run --rm -e AZATH_INSTALL_TEST_CONTAINER=1 -v "$PWD:/src:ro" -w /src debian:13-slim dash deploy/scripts/install_test.sh`, then the equivalent `busybox:1.37` command with `sh`; run `sh -n` and `shellcheck --shell=sh` for both installer scripts.
- Release validation: run `make release-check` (which exports `HEAD` to a disposable temporary directory, runs `goreleaser check` and `goreleaser release --snapshot --clean`, and asserts that both stable archives contain only `azath` and `deploy/systemd/azath.service` and that `checksums.txt` names both archives without modifying the selected worktree).
- Releases are automatic: pushing to `main` runs semantic-release, and a merge containing `feat`, `fix`, `perf`, `revert`, or breaking commits publishes a tagged GoReleaser release. Never tag releases by hand. See `docs/releasing.md`.
- Before public rollout, audit history with Gitleaks, verify public assets through unauthenticated latest and pinned URLs, smoke-test Debian 13 and DSM 7, and upgrade redundant Debian servers one at a time with `/readyz` between them.
- `systemd-analyze verify` and `caddy validate` validate systemd/Caddy files when tools are available.

## Synology CLI
Use the same config for `seal` and `synology`: `device` identity, `endpoints`, `shares` entries with `name` and `sealed_blob`, and the optional `tls.ca_file` PEM bundle that replaces the system trust pool for verification. See `examples/client-synology.yaml` and `docs/runbooks/synology.md`.

Run `azath synology --config /etc/azath/client-synology.yaml`. Each pass reads `/proc/self/mountinfo` once with a 1 MiB limit, decodes kernel octal escapes in field 5, and treats a share as mounted only at an exact `/volume<digits>/<share>` mount point. A mount-table open, read, or limit error fails closed with a `reading mount table:` error before any blob read, RPC, or mount. Already-mounted shares report `mounted` without reading their blob, contacting an endpoint, or calling the mount function. It calls only `/usr/syno/sbin/synoshare --enc_mount NAME PASSPHRASE`, directly, once per unmounted share. Continue after failure and return aggregate nonzero. Never expose subprocess diagnostics or plaintext. Only transport errors or empty responses permit endpoint failover; never retry a mount across endpoints. `--retry-for` defaults to `0s` and rejects negative values; retryable failures (`unseal_failed`, `invalid_passphrase`, `mount_failed`) retry after `2m`, `4m`, `8m`, `16m`, `32m`, then `1h` per retry until the window expires. `invalid_blob` is terminal and is not re-read. Emit stdout and `--json` only for the final pass in config order, with one safe `retrying in <duration>: <name>=<status>` stderr progress line before each scheduled retry sleep. `--state-file PATH` (optional) rewrites a node-exporter textfile after every completed pass, including retries: `azath_share_mounted{share="..."}` 1/0 per configured share in config order plus `azath_last_unseal_success_timestamp`, which updates to `deps.now().Unix()` only when all shares are `mounted` and otherwise carries the prior file's timestamp forward (missing, unreadable, oversized, or malformed prior files yield 0). Empty, NUL, or >4096-byte flag values fail before config load; writes use `fsutil` mode-aware atomic write with mode `0644` and fail immediately with `writing state file:`, stopping later passes and sleeps. Cancellation during a pass or sleep stops further mounts and passes with `synology canceled: <cause>`. Unseal defaults to a 10-minute per-endpoint deadline (maximum 30 minutes); mounts have a one-minute deadline, unchanged in retry passes. Seal has a fixed 30-second RPC deadline. Use one narrow internal dependency seam for mount, mount-state snapshot, clock, and sleep in unit tests and the fixed DSM path in Docker. No generic runner or compatibility command is supported.
