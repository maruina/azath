# Unlock Synology encrypted shares
Run one dedicated command for all configured shares. The command waits for Telegram approval of the original request, then mounts each share sequentially. Later shares can use the same device approval while its cache entry remains valid. `gate.telegram.approval_cache_ttl` defaults to `2m`; explicit values must be positive. The server config does not accept `0s`.

## Prepare the NAS
Install the binary with [the DSM installer](../install-synology.md). Keep the binary, config, sealed blobs, and boot helper on storage available before the encrypted shares mount. The server's storage, DNS, and network must not depend on these shares.

## Configure identity and shares
Use `/etc/azath/client-synology.yaml` for both `seal` and `synology`:

```yaml
device:
  name: synology
  uuid: 550e8400-e29b-41d4-a716-446655440000
endpoints:
  - https://azath-lan.example:443
shares:
  - name: homes
    sealed_blob: /etc/azath/secrets/homes.key.sealed
  - name: media
    sealed_blob: /etc/azath/secrets/media.key.sealed
# Optional: pin TLS to a CA bundle instead of the system trust store.
# tls:
#   ca_file: /etc/azath/ca.pem
```

Configure the same UUID as an enabled device on every server (generated via `azath config new-device --name synology --config /etc/azath/server.yaml`). Names must be unique within `shares`. Use one reliable LAN endpoint first. Additional endpoints provide transport failover, not independent retries of a failed mount. Servers have independent approval caches.

## Seal each passphrase
On a trusted machine, use the same client config. Create `/etc/azath/secrets` before writing output; `seal --out` does not create parent directories:

```sh
azath seal --config /etc/azath/client-synology.yaml --out /etc/azath/secrets/homes.key.sealed --prompt
```

Repeat for `media` with its own passphrase and output path. Transfer only the config and sealed blobs to the NAS. Keep config and blobs root-owned and restrict access; see [deployment permissions](../deployment.md#backup).

## Unlock and schedule at boot
Pin the server CA in the client config before connecting. A Caddy `tls internal` host verifies against Caddy's own root, not a public authority. Export that root from the azath host, install it on the NAS, and reference it from `tls.ca_file`:

1. Export the root on the azath host. The Debian package default is `/var/lib/caddy/.local/share/caddy/pki/authorities/local/root.crt`; confirm the location with `systemctl show caddy -p Environment` or the `HOME` Caddy runs with.
2. Copy the root to the NAS, for example as `/etc/azath/ca.pem`.
3. Reference the bundle in `/etc/azath/client-synology.yaml`:

   ```yaml
   tls:
     ca_file: /etc/azath/ca.pem
   ```

The bundle replaces the system trust store for verification; there is no WebPKI fallback. One bundle can hold several roots, so the same file can cover both a Caddy internal LAN root and a VPS internal root. Importing a certificate through DSM Control Panel > Security > Certificate is not verified to update the trust store the Go client uses; use `tls.ca_file` instead.

Run as root on DSM:

```sh
azath synology --config /etc/azath/client-synology.yaml
```

Approve the waiting request in Telegram. The per-endpoint deadline is 10 minutes; `--timeout` accepts a positive duration up to 30 minutes. Each mount has a one-minute execution deadline. Shares already mounted at `/volume<digits>/<share>` report `mounted` without an Unseal RPC, Telegram prompt, or mount call. `--retry-for` defaults to `0s`, so a manual run makes one pass. With a positive `--retry-for`, retryable failed shares retry after `2m`, `4m`, `8m`, `16m`, `32m`, and then `1h` for every later retry until the window expires. The command prints only final share names and outcome codes after the final pass, writes one `retrying in <duration>: <name>=<status>` line to stderr before each scheduled retry sleep, continues after a failed share, and returns nonzero if any share fails. Cancellation stops further mounts and passes.

Install `deploy/synology/azath-unseal.sh` as `/etc/azath/azath-unseal.sh`, make it executable, and create a root Boot-up task in DSM Control Panel > Task Scheduler. The helper makes one invocation with `--retry-for 12h` and writes safe final results and retry progress lines to `/var/log/azath-unseal.log`. The 12-hour window covers a delayed KMS server boot or a missed Telegram prompt. The first two hours retry after `2m`, `4m`, `8m`, `16m`, `32m`, and `1h` as needed; later retries wait `1h` each, so an overnight window produces roughly ten prompts instead of about 48. The log shows progress lines before each retry sleep and final share results when the command ends. A manual rerun reports `mounted` for shares that are already mounted without a Telegram prompt. Use `--retry-for 0` for a manual single pass. To expose the mounted state to monitoring, add `--state-file` to the helper's `exec` line; see [Expose state to node-exporter](#expose-state-to-node-exporter).

## Expose state to node-exporter

`azath synology --state-file PATH` rewrites a node-exporter textfile after every completed pass, including retry passes, so monitoring sees failed shares while a `--retry-for` window is still running. To enable it on the NAS:

1. Create the textfile directory before the first boot pass; the command does not create it:

   ```sh
   mkdir -p /var/lib/node_exporter/textfile
   ```

2. Add the flag to the `exec` line in the installed `/etc/azath/azath-unseal.sh` helper:

   ```sh
   exec "$AZATH" synology --config "$CONFIG" --retry-for 12h \
     --state-file /var/lib/node_exporter/textfile/azath.prom
   ```

3. Run node-exporter with the same directory mounted: `--collector.textfile.directory=/var/lib/node_exporter/textfile`.

The file mode is `0644` regardless of umask, so an unprivileged node-exporter can read it; keep the directory root-owned so only root can replace the file. The command writes through a temp file named `.azath-*.tmp` and renames it over the target, so the collector never reads a partial file.

The file contains two metric families. Each configured share has one `azath_share_mounted` sample in config order: `1` when the share is mounted for that pass, `0` for any failure outcome. The `azath_last_unseal_success_timestamp` gauge is the Unix time of the last pass in which every configured share mounted; a pass with any failure keeps the previous value, and the file starts with `0`.

Example queries:

```promql
azath_share_mounted == 0
time() - azath_last_unseal_success_timestamp > 900
```

The file persists between runs, and the timestamp only resets when a pass fully succeeds, so a stopped helper ages the timestamp without changing share values. Alert on both a missing series and a stale timestamp: `absent(azath_share_mounted)` catches a helper that never wrote the file, and `time() - azath_last_unseal_success_timestamp > 900` catches a helper that stopped rewriting it. The command validates `--state-file` before loading the config: an empty value, a NUL byte, or a path longer than 4096 bytes fails before any pass.

## Handle failures
If a share fails, inspect the reported outcome and correct the server, config, or blob problem before a manual rerun. A nonempty RPC response ends endpoint failover for that share. `invalid_blob` is terminal: the command reports it without retrying or re-reading the blob, while `unseal_failed`, `invalid_passphrase`, and `mount_failed` continue retrying until the window expires. A rerun reports already-mounted shares as `mounted` without a Telegram prompt, so inspect non-mounted failure outcomes.

For input limits, retry behavior, endpoint failover rules, and DSM passphrase exposure, see [Client integration](../reference/clients.md#synology).

Live DSM 7 and DS420+ behavior remains unverified. Container tests verify command wiring with a fixed fake DSM executable, not NAS compatibility.
