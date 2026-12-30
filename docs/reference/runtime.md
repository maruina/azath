# Runtime behavior
## Server
- `azath serve` binds gRPC to loopback only (e.g. `127.0.0.1:7800`).
- Caddy or another TLS proxy terminates TLS and forwards h2c gRPC to azath on loopback.
- Metrics listener also binds to loopback (`127.0.0.1:9090`) with no authentication.
- Master key source is a local file (`master_key.source: file`).
- Gate type is Telegram only (`gate.type: telegram`).
- Device UUIDs are authorization lookups, not client authentication. `Seal` has no Telegram or bearer-token check; configured, enabled UUIDs can seal. `Unseal` additionally requires a valid blob and Telegram approval or an approval-cache hit.
- No Tailscale gate, no YubiKey, no 1Password master key source in MVP.

## Approval and key lifetime
Unseal validates the blob before prompting, clears the validation plaintext, waits for approval, and decrypts again only after approval. Concurrent requests for one UUID share a prompt. Approval releases current waiters; the approval cache authorizes later requests for that UUID until expiry. `gate.telegram.approval_cache_ttl` defaults to `2m` and must be positive when set. The internal gate supports zero TTL in tests, but server config validation rejects `0s`. Denial, timeout, cancellation, API error, and shutdown fail closed. Prompt rate limits include unsuccessful attempts.

Authorized Telegram approval callbacks answer the callback query and edit the prompt message that supplied the callback. The edit removes the inline keyboard and appends an outcome such as `Approved at 18:14 UTC · synology` to the prompt text. Repeated edits replace the existing outcome suffix instead of appending a duplicate. The answer and edit outcome include the registered device name from the server's config-derived `devices[]` lookup keyed by canonical UUID; an unknown UUID falls back to the first eight UUID characters. Answer text stays within Telegram's 200-character limit and edit text within 4096 characters. An oversized device name is omitted from the answer or outcome, and an edit that still exceeds the limit is skipped.

Callback feedback reports each outcome and changes approval state only for an applied approve or deny decision. A callback that matches the current pending request approves or denies it. A signed, unexpired approval callback that arrives after the pending request ended still adds an approval-cache entry when the cache TTL is positive and no unexpired entry exists; it never extends an existing unexpired expiry. A signed, unexpired callback for a replacement request with a different pending timestamp answers `Request no longer pending`, edits only the callback's own message, and does not change the replacement request or cache. A duplicate callback matching the recorded decision history answers `Already decided` and redraws the recorded outcome without changing pending state, extending the approval cache, or recreating an expired cache entry. A valid signed callback with an expired timestamp answers `Request expired` and edits the prompt with an expired outcome. Short-lived decision history entries are pruned after the callback expiry, bounded to 1024 entries, and evict the earliest-expiring entry when full. Malformed, tampered, or unsigned callback data from the authorized user and chat answers `Request no longer pending` without editing the prompt. Callbacks from the wrong user, wrong chat, or a missing chat send no Telegram request.

Callback answers and prompt edits are best-effort. They share the gate send concurrency limit, use non-blocking send-slot acquisition, have 10-second request timeouts, bound response JSON reads to 64 KiB, and redact transport errors. Failed, slow, or dropped feedback logs a warning and never changes the approval decision, delays `Check`, or delays shutdown beyond cancellation. `Close` waits for pending notification goroutines before it zeros the bot token and callback HMAC key.

The gate admits at most 64 pending devices, 32 waiters per device, and 8 HTTP sends. Cache and prompt-history maps each hold at most 1024 devices, and decision history holds at most 1024 entries. HTTP requests time out after 40 seconds, beyond Telegram's 30-second long poll; JSON reads are limited to 64 KiB for sends and 1 MiB for updates.

The server codec clears application-owned response bytes after protobuf serialization. Clients own and clear decoded plaintext after each mount. Transport/runtime copies, DSM argument strings, and the AES expanded key schedule cannot be reliably cleared by this code.

The device list is loaded at startup. Config edits, including disablement, require a process restart on every server; there is no config watcher or reload command. The gRPC receive-message limit is 1 MiB, including protobuf overhead.

On Linux, production startup attempts memory locking and disables core dumps. Failure logs a warning but does not prevent startup. Development mode skips these operations. `/readyz` checks that the master key is loaded and includes the `gate_last_poll_age_seconds` field when a Telegram gate is configured. That field is observability only and never changes the HTTP status. `/readyz` does not test Telegram, 1Password token validity after startup, or client access through Caddy.

## Gate health and startup notification
- `azath_gate_last_successful_poll_timestamp` is an unlabelled gauge in Unix seconds. It records the completion time of the last successful Telegram `getUpdates` poll. A configured Telegram gate initializes it to gate construction time, so it is nonzero from startup and measures poll age before the first success. A server with no Telegram gate leaves the gauge at 0.
- `azath_gate_poll_failures_total` is an unlabelled counter of failed poll attempts: transport errors, non-200 HTTP responses, decode errors, and `ok=false` responses. Shutdown cancellation of the in-flight long poll is not a poll failure.
- `/readyz` includes `gate_last_poll_age_seconds` as a JSON number only when a Telegram gate is configured. It reports the age since the last successful poll, or since gate construction before the first success. A large age is informational: the HTTP status still depends only on the master key check, and the field does not test Telegram connectivity. Inspect this field and the poll metrics on port 9090 instead of issuing direct `getUpdates` requests, which displace the live long poll with HTTP 409 responses.
- The `AzathGatePollStale` rule in `alerts/azath.yml` fires when the gauge is set and `time()` is more than 600 seconds past it for one minute. The rule cannot read server config, so align its threshold with the configured `approval_ttl` (default `10m` in the examples).
- `gate.telegram.announce_startup` is an optional boolean that defaults to `false`. When true, `serve` sends one best-effort Telegram message to the configured chat after the listeners start. The message contains the server name, version, master key source, and `mlock_addr_locked`, and has no inline keyboard. The announcement shares the gate send path and concurrency limit, logs failures as warnings, and never delays listener startup, blocks approval checks, or changes approval state.

## Clients
- `azath seal` is a bootstrap CLI used once per secret to create sealed blobs. It reads the plaintext interactively (`--prompt`) or from stdin and calls the KMS `Seal` RPC for the configured device UUID.
- `azath synology` reads `/proc/self/mountinfo` once per pass and reports shares already mounted at `/volume<digits>/<share>` as `mounted` without reading the blob, sending an Unseal RPC, or calling the DSM executable. A mount-table read error fails closed before any RPC or mount. It unlocks unmounted configured shares sequentially at boot using only the fixed DSM executable. It continues after share failure and returns nonzero on partial failure.
- `azath synology` tries endpoints in order after an RPC failure or empty response. A nonempty response ends endpoint failover for that share. A failed mount does not stop later shares. Denied, wrong-key, and decrypt-error responses contain random bytes, so a reachable failing server can prevent use of a later endpoint. Endpoint failover and per-endpoint deadlines are unchanged in every retry pass.
- `azath synology` accepts `--retry-for` with a default of `0s`, which runs one pass. A positive window retries `unseal_failed`, `invalid_passphrase`, and `mount_failed` shares after `2m`, `4m`, `8m`, `16m`, `32m`, and then `1h` for each later retry until the window expires; `invalid_blob` is terminal. Text stdout and `--json` contain only final-pass results, and one safe progress line per scheduled retry sleep goes to stderr.
- `azath seal` validates all selected endpoints up front and tries them in order with a 30-second per-endpoint RPC deadline, failing over to the next endpoint on dial or RPC error unless the caller cancels the command.
- Synology Unseal has a per-endpoint deadline of 10 minutes by default (`--timeout`, maximum 30 minutes). Each mount has a one-minute deadline. Caller cancellation during a pass or retry sleep stops later mounts and passes. A pass started at the retry boundary uses the same per-endpoint and mount deadlines, and retry does not cancel an in-flight pass.

Production CLI connections use system certificate verification and require TLS 1.3 or later. The optional client config key `tls.ca_file` replaces the system trust pool with a pinned PEM bundle; see [Client integration](clients.md#tls-pinning). Endpoints accept `https://host:port` or bare `host:port`, including bracketed IPv6 addresses. Paths, credentials, queries, and fragments are rejected. `--insecure-dev` selects plaintext transport for local tests and is rejected when `tls.ca_file` is set.

## Example deployment ports
| Port | Service | Interface | Notes |
|------|---------|-----------|-------|
| 7800 | gRPC (h2c) | loopback | Caddy proxies external 443 → loopback 7800 |
| 9090 | Metrics, health | loopback | Prometheus scrape, `/healthz`, `/readyz` |
| 443 | gRPC (TLS) | external | Caddy listener, forwarded as h2c to 7800 |

For design context, see [Architecture and threat model](../architecture/mvp.md). For deployment steps, see [Deploy LAN + VPS servers](../runbooks/deploy-lan-vps.md).
