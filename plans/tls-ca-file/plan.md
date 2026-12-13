# tls.ca_file Client Support Implementation Plan

> Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Let `azath synology` and `azath seal` verify TLS against a pinned CA bundle from an optional `tls.ca_file` client-config key instead of the system trust store.
**Out of Scope:** Talos KMS client (`docs/runbooks/talos.md`), server-side config and gRPC server, anything that removes plaintext h2c on loopback behind Caddy, `docs/releasing.md` `v0.2.0` rollback examples (they describe a hypothetical partial release, not an install command), a `ca_files` list, and WebPKI fallback.
**Skills loaded and used:** skill-loader, codebase-research, learning-lookup, feature-worktree, write, go-best-practices (via skill-loader routing for Go work), diataxis (docs edits). Learning lookup against `Datadog/Learnings.md` (terms: tls, ca, certificate, grpc) returned no matching sections; no material advisory guidance to apply.

## Background

`docs/runbooks/synology.md` and `docs/runbooks/deploy-lan-vps.md` document that the azath client uses system certificate verification and has no custom-CA flag, and that importing a certificate in DSM's UI has not been verified to update the trust store used by the Go client. Because each Caddy `tls internal` host generates its own CA, the LAN and future VPS servers have two different roots, so the client needs one bundle containing both.

Confirmed code facts (base `origin/main`):

- `ClientConfig` (`internal/config/client.go:29`) holds `Shares`, `Device`, `Endpoints`. `LoadClientConfigFromBytes` decodes with `dec.KnownFields(true)`, so unknown keys are already rejected; a new optional field is the only config change needed.
- `buildDialOptions(insecureDev bool)` (`cmd/azath/seal.go:190`) has exactly two call sites: `runSeal` (`cmd/azath/seal.go:91`) and `tryUnseal` (`cmd/azath/client.go:168`). `tryUnseal` runs per share per endpoint (up to 64 shares × 8 endpoints), so the CA pool is loaded once at command startup and threaded through as `*x509.CertPool`, rather than re-reading the file per call. This is a mechanism refinement of the design's "thread the client config through `buildDialOptions`"; the observable behavior is unchanged.
- `azath config validate` (`cmd/azath/config_cmd.go:63`) already calls `config.LoadClientConfig` in its client branch, so the CA-file existence check can stay in `cmd/azath` (package main). No need to promote the helper to `internal/`.
- `readBounded(path, limit)` (`cmd/azath/client.go`) is the existing bounded-read style (blobs use 16 KiB, client config 64 KiB via `internal/config.readBoundedFile`). The CA bundle uses 64 KiB, matching the config limit; two Caddy internal roots fit comfortably.
- Test seams exist and need no new ones: `cmd/azath/endpoint_tls_test.go` (httptest TLS server + `fakeUnsealer`) and `internal/config/client_test.go` (table tests).
- Latest release is `v0.0.4` (verified with `gh release list`). The planning input's `v0.0.2`/`v0.0.3` figures are stale. Releases publish automatically via semantic-release on push to `main`; no manual tagging is required or allowed.

## Key decisions and rejected alternatives

- **Single `tls.ca_file` PEM bundle, not a `ca_files` list** (operator-confirmed). A list adds config surface for a need (two roots in one bundle) that one file already covers. Moving to a list later means a new key and a docs migration.
- **Fail-fast on `--insecure-dev` + `tls.ca_file`** (operator-confirmed). A pinned-CA config silently running plaintext would send passphrases unencrypted on the LAN; azath's posture is fail-closed. A warning or silent precedence would keep that failure mode.
- **Helper `loadCAPool` in `cmd/azath` (package main), not `internal/`.** The only cross-command consumer (`config validate`) lives in the same package. Promoting to `internal/` would also invite reuse by the server, which is out of scope.
- **Pool loaded once at startup, not inside `buildDialOptions`.** `tryUnseal` builds dial options per share per endpoint; loading inside would re-read and re-parse the bundle up to 512 times per `synology` run.
- **Pointer field `TLS *TLSClientConfig`.** With a value struct, `tls:` present but empty is indistinguishable from absent, so "present with empty `ca_file`" could not be rejected.
- **Unpinned install docs** (operator-confirmed). A pinned version example goes stale with every release, and pinning the current release would teach a config that the pinned binary rejects via `KnownFields(true)`. The unpinned `releases/latest/download` URL already works, so the four examples drop the embedded version instead of pinning `v0.0.4`. Rollback needs no downgrade note: azath has no installed deployments.

## Acceptance criteria

Each criterion is observable behavior verified at the stated tier:

1. `local` — A client config without `tls` validates and behaves exactly as today (system root pool, TLS 1.3 minimum).
2. `local` — `tls` present with an empty `ca_file` (`tls: {}` or `tls: {ca_file: ""}`) is rejected by `config.LoadClientConfig` with a message naming `tls.ca_file`; a bare `tls:` key with no value decodes to a nil pointer and is treated as absent.
3. `local` — A config with an unknown key under `tls` is rejected by the existing `KnownFields(true)` decoder.
4. `local` — With `tls.ca_file` set to a bundle containing the CA that signed the endpoint certificate, `seal` and `synology` connect and complete their RPCs.
5. `local` — With `tls.ca_file` set to an unrelated CA, the TLS handshake fails with an x509 verification error. Pin-only semantics (the bundle replaces, never extends, the system root pool) follow from `crypto/tls` when `RootCAs` is set; the code review check is that `RootCAs` is the only root source passed to `tls.Config`.
6. `local` — A missing, unreadable, oversized (>64 KiB), or certificate-free `ca_file` produces an error prefixed `loading CA bundle:`, raised before any RPC, from `synology`, `seal`, and `config validate` alike.
7. `local` — `--insecure-dev` combined with `tls.ca_file` exits with an error naming both options before loading the CA bundle and before any network call, for both `seal` and `synology`.
8. `local` — `azath config validate <client-config>` fails when `tls.ca_file` points to a missing or unparseable file, and succeeds when the file is a valid PEM bundle with at least one certificate.
9. `test-drive/staging` — On the real NAS, a config with `tls.ca_file` pointing to the exported Caddy LAN root unlocks shares over `https://azath-lan...` without system trust-store changes.

## Task 1: Config field and structural validation

Files: `internal/config/client.go`, `internal/config/client_test.go`.

- [x] Add `TLSClientConfig` with `CAFile string \`yaml:"ca_file"\`` and an optional `TLS *TLSClientConfig \`yaml:"tls"\`` field on `ClientConfig`.
- [x] In `LoadClientConfigFromBytes`, reject `TLS != nil` with an empty `CAFile` using an error naming `tls.ca_file` (repo error style: lowercase, no trailing punctuation).
- [x] Table tests in `internal/config/client_test.go` style (existing cases use `name`/`yaml`/`wantErr` rows): `tls` absent stays valid; bare `tls:` with no value stays valid (nil pointer, treated as absent); `tls` with `ca_file` set is structurally valid (`LoadClientConfigFromBytes` touches no filesystem); `tls: {}` and `tls: {ca_file: ""}` are rejected; unknown key under `tls` is rejected; server config path unaffected.
- [x] `go test ./internal/config/... -race -count=1` passes.

Note: `LoadClientConfigFromBytes` deliberately does not stat or read `ca_file`; filesystem checks belong to the `cmd/azath` callers so bytes-based tests stay filesystem-free.

## Task 2: CA bundle loader and dial option threading

Files: `cmd/azath/seal.go`, `cmd/azath/client.go`, `cmd/azath/seal_test.go`, `cmd/azath/synology_validation_test.go`, and a new small file for the loader (suggest `cmd/azath/ca.go`) with its tests beside the existing TLS dial tests.

- [x] Add `loadCAPool(path string) (*x509.CertPool, error)` in package `main`: bounded read via the existing `readBounded` helper with a 64 KiB limit; iterate `pem.Decode` blocks, parse every `CERTIFICATE` block with `x509.ParseCertificate`; require at least one certificate; wrap errors as `loading CA bundle: %w`. Never include file contents or parsed key material in errors.
- [x] Change `buildDialOptions` to `buildDialOptions(insecureDev bool, rootCAs *x509.CertPool)`: `insecureDev` → insecure credentials (unchanged); otherwise `tls.Config{MinVersion: tls.VersionTLS13}` plus `RootCAs` only when `rootCAs != nil`. No `InsecureSkipVerify`, no `ServerName` override; standard hostname verification stays.
- [x] In `runSeal`, after loading the client config: resolve the pool once (`nil` when `cfg.TLS == nil`, else `loadCAPool(cfg.TLS.CAFile)`) and pass it to the `buildDialOptions` call at `cmd/azath/seal.go:91`.
- [x] In `cmd/azath/client.go`, resolve the pool once in the `synology` `RunE` and thread it through `tryUnseal` (`cmd/azath/client.go:161`), which gains a `rootCAs *x509.CertPool` parameter alongside `insecureDev` and passes it to the `buildDialOptions` call at `cmd/azath/client.go:168`. Update every `tryUnseal` caller: the `RunE` loop at `cmd/azath/client.go:64` and the test callers in `cmd/azath/seal_test.go` and `cmd/azath/synology_validation_test.go`.
- [x] Fail-fast check in both commands, after config load and before pool loading and any network call: if `--insecure-dev` is set and `cfg.TLS != nil`, return an error naming both `--insecure-dev` and `tls.ca_file`.
- [x] Tests (extend the `cmd/azath/endpoint_tls_test.go` pattern; `t.Parallel()`, `t.Context()`, no testify):
  - `loadCAPool` accepts a multi-certificate bundle and returns a pool that verifies a leaf signed by one of its roots.
  - `loadCAPool` rejects: nonexistent file, empty file, non-PEM content, PEM with no `CERTIFICATE` blocks, oversized bundle.
  - TLS dial against an httptest TLS server signed by a generated test CA: matching bundle connects and completes an Unseal via `fakeUnsealer`; unrelated bundle fails x509 verification. Test limit: no local test can hold a WebPKI-trusted chain, so pin-only (no system-pool fallback) is established by the `RootCAs`-only `tls.Config` construction, which `crypto/tls` treats as a full replacement, not by a unit test.
  - Command-level wiring test per command against an httptest TLS gRPC server whose root exists only in the bundle: with `tls.ca_file` set, `runSeal` (stdin-pipe pattern from `cmd/azath/seal_integration_test.go`, fake sealer server) and `synology` (`newSynologyCmdWithMount` with a stub mount) complete their RPCs; without the bundle in the pool, the same command fails x509 verification. These tests must fail if the pool is not threaded to the RPC path.
  - Fail-fast: command-level wiring test (the `cmd.SetArgs` pattern used by `cmd/azath/synology_test.go`) asserting `seal --insecure-dev` and `synology --insecure-dev` with a `tls.ca_file` config error before any RPC.
- [x] `go test ./cmd/azath/... -race -count=1` passes.

## Task 3: `config validate` loads the CA bundle

Files: `cmd/azath/config_cmd.go`, `cmd/azath/config_cmd_test.go`.

- [x] In the client-config branch of `config validate`, after `config.LoadClientConfig` succeeds, call `loadCAPool(cfg.TLS.CAFile)` when `cfg.TLS != nil`; on error, fail validation with the `loading CA bundle:` error so a bad bundle fails at validation time, not at first boot.
- [x] Tests: valid client config with a real temp CA bundle file passes; same config with a missing bundle file fails with the wrapped error; `tls` absent skips the file check (no filesystem requirement).
- [x] `go run ./cmd/azath config validate <temp-config>` smoke-checked against a temp config with a missing bundle: exits nonzero.

## Task 4: Documentation and examples

Same PR. Load `diataxis`/`write` guidance while editing prose.

- [x] `examples/client-synology.yaml`: add a commented `tls:` section showing `ca_file`, stating pin-only semantics (system root pool fully replaced, no WebPKI fallback) and the multi-root use case (one bundle can contain both the Caddy LAN and VPS internal roots).
- [x] `docs/runbooks/synology.md`: replace the trust-store paragraph ("Trust the Caddy CA in the trust store used by the azath process before connecting... it has no custom-CA flag...") with the `ca_file` flow: export Caddy's internal root from the azath host (`root.crt` under Caddy's PKI authorities directory; `/var/lib/caddy/.local/share/caddy/pki/authorities/local/root.crt` is the Debian package default — confirm on the target host with `systemctl show caddy -p Environment` or the `HOME` Caddy runs with), install the bundle on the NAS (e.g. `/etc/azath/ca.pem`), and reference it from `tls.ca_file`. Add the commented `tls:` section to the inline YAML block near the top of the runbook so the example matches the new step. Keep the note that live DSM behavior is otherwise unverified.
- [x] `deploy/caddy/Caddyfile.lan.example`: rewrite the comment block (lines 6–10) that directs operators to trust the root via DSM Control Panel > Security > Certificate, so the example points at `tls.ca_file` with the exported root and keeps the caveat that DSM trust-store import is unverified for the Go client.
- [x] `docs/runbooks/deploy-lan-vps.md`: replace the equivalent caveat in the LAN Caddyfile step ("Clients must trust its root CA. The azath CLI uses system certificate verification; importing a certificate in DSM's UI has not been verified...") the same way, and mention the VPS side (its endpoint uses Let's Encrypt; if the bundle also pins the LAN root, keep both roots in the one file).
- [x] `docs/reference/clients.md`: factual section for the Synology client: pin-only semantics, TLS 1.3 minimum, bundle replaces (not extends) the system root pool, multiple roots per bundle, 64 KiB bundle size limit, `loading CA bundle:` error prefix, fail-fast interaction with `--insecure-dev`, and that `config validate` checks the file.
- [x] `docs/reference/runtime.md:29` states that production CLI connections use system certificate verification and require TLS 1.3; keep that as the default and add the pin-only `tls.ca_file` override, cross-linked to `docs/reference/clients.md`.
- [x] Stale version examples: the four pinned install examples in `docs/deployment.md:14`, `docs/runbooks/deploy-lan-vps.md:31`, `docs/install-debian.md:21`, and `docs/install-synology.md:26` embed a nonexistent `AZATH_VERSION=v0.2.0` that 404s when copied. Remove the pinned-example line — the unpinned `releases/latest/download/install.sh` example above it already works — or replace it with a pin instruction that embeds no version, e.g. "to pin a release, replace `latest` with the release tag". Do not pin a version in these docs; a pinned example goes stale with every release.
- [x] Root `AGENTS.md` "Synology CLI" section: add the optional `tls.ca_file` key to the config summary so the agent reference matches the shipped config shape.
- [x] Docs check: `docs/README.md` index needs no new entries (no new files); `docs/testing.md` coverage statement still holds (Docker E2E wires `--insecure-dev`, not pinned TLS).

## Verification

Run in the worktree after each task and before the PR:

```bash
make build
make test
make lint
```

This change touches client wiring, so the Docker E2E suite is also required (AGENTS.md trigger):

```bash
docker build -f tests/docker/Dockerfile -t azath-docker-e2e .
docker run --rm --network none azath-docker-e2e
```

The suite exercises TLS through the system pool: `tests/docker/e2e_test.go:120` supplies the Caddy root via `SSL_CERT_FILE`, not `--insecure-dev`. Test limit: an explicit `RootCAs` makes Go ignore `SSL_CERT_FILE`, so pinned TLS cannot be exercised by extending the suite as-is; wiring it would require the E2E to generate a bundle and pass it through the config file.

Acceptance criteria 1–8 map to the Task 1–3 tests and the `make test` gate; criterion 9 is a manual staging check (below).

Commit style: Conventional Commits — one `feat:` commit for Tasks 1–3, one `docs:` commit for Task 4. After merge, semantic-release publishes the next version automatically (no manual tag; never tag by hand).

## Constraints, risks, and rollback

- Pin-only is fail-closed: a stale or incomplete bundle blocks every endpoint until the file is corrected. This is the intended posture; the `loading CA bundle:` errors and `config validate` check surface it at startup rather than mid-unseal.
- The bundle must contain both Caddy internal roots once the VPS endpoint moves from Let's Encrypt to `tls internal`; `docs/runbooks/deploy-lan-vps.md` notes this.
- Caddy's internal root is stable across restarts; it changes only if Caddy's PKI storage is deleted, so a one-time export is durable. Rollback is config-only: remove the `tls` section to restore system trust-store verification; no data or protocol change involved.

## Post-publication validation

**Execution writer:** glm-5.3-flash (opencode-go/glm-5.3-flash)

**Execution ledger (ungrouped run, all tasks in one pass):**

- Helpers `resolveCAPool` and `checkInsecureDevTLS` live in `cmd/azath/ca.go` alongside `loadCAPool`; both commands call them after config load, before endpoint resolution, pool loading, and any RPC.
- `config validate` wraps the pool error as `config validation failed: loading CA bundle: ...` to match its existing wrapping style; the `loading CA bundle:` prefix survives.
- The `tls` YAML tag carries `omitempty` for marshal symmetry; it does not affect decoding or the empty-`ca_file` rejection.
- Test TLS servers set `NextProtos: ["h2"]` because grpc-go's ALPN enforcement rejects servers that do not negotiate HTTP/2.
- `readBounded` errors carry no file path (existing behavior preserved); the `loading CA bundle:` prefix is the only new context.
- Verification run in the worktree: `make build`, `make lint` (0 issues), `make test` (all packages pass, race), `docker build -f tests/docker/Dockerfile -t azath-docker-e2e .` + `docker run --rm --network none azath-docker-e2e` (PASS). The `go run ./cmd/azath config validate` smoke check ran as a built binary against a temp config with a missing bundle; it exited 1 with the wrapped error.
- No learning candidates: no plan assumption was disproved. The planned mechanism refinement (pool loaded once at startup) and the pin-only test limit (`RootCAs` makes Go ignore `SSL_CERT_FILE`) held as written.

**Simplification writer:** deepseek-v4.1-flash (opencode-go/deepseek-v4.1-flash)

**Simplification ledger:**

- `buildDialOptions` sets `RootCAs: rootCAs` in the `tls.Config` literal instead of assigning it under a nil check; a nil field and an unset field are the same value, so the branch was redundant.
- `config validate` reuses `resolveCAPool` instead of re-testing `cfg.TLS != nil` around a direct `loadCAPool` call, which drops one nesting level and one duplicate nil check.
- `TestCheckInsecureDevTLS`'s sibling helpers `generateTestCA`, `generateTestLeaf`, and `startFakeKMSServiceTLS` are now composed by one `startFakeKMSServiceWithTestCA` helper, removing the same four-line CA/leaf setup from six tests, and the append-based `testClientConfigWithTLS` helper is gone in favor of `writeTLSClientConfig` plus the existing `appendShares`.
- The four installer docs previously said to pin by replacing `latest` in the URL. `deploy/scripts/install.sh:13` defaults `VERSION` to `latest` regardless of the script URL, so that recipe installs the newest binary. The lines now name `AZATH_VERSION`, which the plan already allows as a pin instruction that embeds no version.
- Behavior unchanged: `make test` (race) and `docker run --rm --network none azath-docker-e2e` pass before and after; `make lint` reports 0 issues.

- **Staging TLS check (blocks criterion 9 / manual sign-off).** Owner: Matteo. Trigger: after deploying the released binary to the NAS. Expected evidence: `azath synology --config /etc/azath/client-synology.yaml` with `tls.ca_file` set to the exported Caddy LAN root mounts shares with no system trust-store change; a wrong bundle fails with an x509 error before any Telegram approval is consumed.
- **Automatic release (blocks installer rollout).** Owner: none (automated). Trigger: merge of the `feat:` commit to `main`. Expected evidence: semantic-release publishes v0.1.0 (a `feat:` commit bumps the minor version), and `releases/latest/download/install.sh` serves a binary that accepts `tls.ca_file`. No manual tagging; if semantic-release does not publish, investigate before any manual action.
