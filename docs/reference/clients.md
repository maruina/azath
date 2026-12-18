# Client integration
## Synology
The command executes only `/usr/syno/sbin/synoshare --enc_mount NAME PASSPHRASE`, directly without a shell. There is no executable override or arbitrary argument support. Subprocess stdout, stderr, and errors are not printed because DSM diagnostics can contain arguments. DSM requires a passphrase argument, which can be visible to privileged process inspection; Go cannot reliably clear the argument string.

The command reads `/proc/self/mountinfo` once at the start of each pass with a 1 MiB limit and decodes kernel octal escapes in the mount-point field. A configured share is already mounted when the snapshot contains a mount point whose path is exactly `/volume<digits>/<share-name>`, where `<digits>` is one or more ASCII digits. Other paths and mount source fields do not count as mounted. An open, read, or size-limit error returns a `reading mount table:` error before any sealed-blob read, Unseal RPC, or mount attempt. Shares found in the snapshot report `mounted` without reading their blob, contacting an endpoint, or calling `synoshare`.

Config input is limited to 64 KiB, 64 shares, and eight endpoints. Share names use 1–80 ASCII letters, digits, underscores, dots, spaces, or hyphens and start with a letter, digit, or underscore. Duplicate names, unknown fields, noncanonical UUIDs, invalid endpoints, and trailing YAML documents are rejected before mounts. Blob files are read with a 16 KiB limit and must decode to 32–4128 bytes. Passphrases must be at most 4096 bytes and contain no NUL.

Each share result is one of the following outcomes:

| Outcome | Retryable | Meaning |
|---|---|---|
| `mounted` | No | The share was already mounted or mounted during the pass. |
| `invalid_blob` | No, terminal | The sealed blob could not be read or decoded, and no RPC was sent. |
| `unseal_failed` | Yes | Every endpoint returned an RPC error or empty response, or the unsealed response had no plaintext. |
| `invalid_passphrase` | Yes | The unsealed plaintext contained NUL or exceeded 4096 bytes. |
| `mount_failed` | Yes | `synoshare` returned an error. |

Only an RPC error or an empty response permits endpoint failover. A nonempty response ends failover for that share, even if mounting fails. Denial, disabled devices, wrong keys, and decrypt errors produce random bytes under the KMS protocol; the client cannot identify these from the response. Endpoint failover and per-endpoint deadlines are unchanged in every retry pass.

`--retry-for` accepts a non-negative duration and defaults to `0s`, which runs one pass. A negative value fails before config loading, CA bundle resolution, or mount-state reading. With a positive window, the command retries only `unseal_failed`, `invalid_passphrase`, and `mount_failed` shares. Retry delays start at `2m`, double after each failed retry pass, and cap at `1h`: `2m`, `4m`, `8m`, `16m`, `32m`, `1h`, and then `1h` for every later retry. The schedule advances only after a pass with retryable failures and does not reset after partial success. A terminal `invalid_blob` result is retained across passes without reading the blob again, and the command stops as soon as no retryable failures remain.

The retry deadline is the command start time plus `--retry-for`. After a pass with retryable failures, the command stops without another pass when the deadline has passed. Otherwise it sleeps for the smaller of the next delay and the remaining window, then runs another pass. A pass in flight is not canceled by the retry deadline and keeps the per-endpoint `--timeout` and one-minute mount deadlines; a pass can start at the window boundary. Cancellation during a pass or sleep stops immediately, runs no further pass or mount, and returns `synology canceled: <cause>`.

Each retry pass reads a fresh `/proc/self/mountinfo` snapshot. Text stdout emits one `<name>: <status>` line per configured share in config order after the final pass. `--json` emits one object with `success` and `shares` fields in the same order for the final pass. Before each scheduled retry sleep, the command writes one stderr line `retrying in <duration>: <name>=<status> ...` that lists retryable failed shares in config order and the actual sleep duration. No progress line is written when no retry runs. Stdout, stderr, and JSON do not include passphrases, sealed blob data, key material, endpoints, RPC errors, or subprocess diagnostics.

Live DSM 7.2 validation of the `/volume<digits>/<share>` mount-point shape remains pending. If DSM uses another mount-point shape, configured shares appear unmounted and the client attempts them; a missing or unreadable mount table still fails closed.

## TLS pinning
The optional `tls.ca_file` config key names a PEM bundle used to verify `seal`, `synology`, and `config validate` connections. When the key is set, the bundle replaces the system trust pool for verification (pin-only); there is no WebPKI fallback. One bundle can contain several root certificates, which covers setups with multiple Caddy internal roots. The bundle is read with a 64 KiB limit and must contain at least one certificate; unreadable, oversized, or certificate-free bundles raise a `loading CA bundle:` error before any RPC. TLS 1.3 is the minimum version in both modes. `--insecure-dev` combined with `tls.ca_file` exits with an error naming both options. `config validate` reads the bundle and fails on an invalid file. Removing the `tls` section restores system trust-store verification.

## Talos
### Authorization
azath authorizes Talos requests via the server's configured `devices[]` list. When Talos calls `Seal` during initial partition encryption or `Unseal` during boot, it transmits its node UUID. If the node UUID is configured and enabled in `server.yaml`, azath serves the request. `Unseal` additionally requires Telegram approval or a valid device-scoped approval-cache entry.

### Boot timing
If Telegram is unavailable at boot and there is no valid approval-cache entry:

- `Unseal` returns `codes.OK` with random bytes.
- Talos gets a wrong encryption key and fails to unlock the disk.
- The node will not boot until the key is re-provisioned or Telegram becomes available and the admin approves.

For recovery steps, see [Configure Talos disk encryption](../runbooks/talos.md).

### Sealed blobs
Unlike the Synology flow, Talos does not use `azath seal` or `azath synology`. Talos calls `Seal` internally when provisioning the encryption key with `kms` key slot. Talos manages the sealed key's on-disk storage; azath does not write a client blob file for it. The exact storage layout is outside this repository and depends on the Talos version.

See [Runtime behavior](runtime.md) for RPC deadlines and approval-cache behavior. See [Unlock Synology encrypted shares](../runbooks/synology.md) or [Configure Talos disk encryption](../runbooks/talos.md) for setup steps.
