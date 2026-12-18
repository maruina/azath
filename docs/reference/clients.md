# Client integration
## Synology
The command executes only `/usr/syno/sbin/synoshare --enc_mount NAME PASSPHRASE`, directly without a shell. There is no executable override or arbitrary argument support. Subprocess stdout, stderr, and errors are not printed because DSM diagnostics can contain arguments. DSM requires a passphrase argument, which can be visible to privileged process inspection; Go cannot reliably clear the argument string.

The command reads `/proc/self/mountinfo` once at the start of each pass with a 1 MiB limit and decodes kernel octal escapes in the mount-point field. A configured share is already mounted when the snapshot contains a mount point whose path is exactly `/volume<digits>/<share-name>`, where `<digits>` is one or more ASCII digits. Other paths and mount source fields do not count as mounted. An open, read, or size-limit error returns a `reading mount table:` error before any sealed-blob read, Unseal RPC, or mount attempt. Shares found in the snapshot report `mounted` without reading their blob, contacting an endpoint, or calling `synoshare`.

Config input is limited to 64 KiB, 64 shares, and eight endpoints. Share names use 1–80 ASCII letters, digits, underscores, dots, spaces, or hyphens and start with a letter, digit, or underscore. Duplicate names, unknown fields, noncanonical UUIDs, invalid endpoints, and trailing YAML documents are rejected before mounts. Blob files are read with a 16 KiB limit and must decode to 32–4128 bytes. Passphrases must be at most 4096 bytes and contain no NUL.

Only an RPC error or an empty response permits endpoint failover. A nonempty response ends failover for that share, even if mounting fails. Denial, disabled devices, wrong keys, and decrypt errors produce random bytes under the KMS protocol; the client cannot identify these from the response. Invalid local blob encoding is reported as `invalid_blob` without an RPC. A failed mount is reported as `mount_failed`.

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
