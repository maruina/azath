# Test the unlock flow with Docker
Run from the repository root:

```sh
docker build -f tests/docker/Dockerfile -t azath-docker-e2e .
docker run --rm --network none azath-docker-e2e
```

The build downloads Go modules and base images. The test run has no external network access, uses disposable secrets, publishes no ports, and needs no host mounts. Containers are removed after the run; the local image remains.

## What runs
The suite starts the built `azath serve` as UID/GID 1000, Caddy with an internal CA, and a local Telegram API stub in one container. azath keeps its loopback-only listener. Real `azath seal` and `azath synology` processes connect through Caddy using HTTPS URLs and trust the generated CA. A test executable stands in for `synoshare` and accepts only the expected disposable passphrase. The Go script test covers the boot helper's `--retry-for 12h` argument; retry backoff and positive mount-state skips are unit-tested with an injected clock and snapshot. The `synology --state-file` rendering, timestamp carry-forward, invalid flag values, and write-failure paths are unit-tested with an injected clock and parsed with the Prometheus text parser; the Docker suite passes `--state-file` and asserts share values `0` with timestamp `0` after the denied pass and share values `1` with a nonzero timestamp after the approved pass.

The Telegram stub enforces the 64-byte callback limit and records `/answerCallbackQuery` and `/editMessageText` payloads. Callback updates include the message ID and current prompt text. Tests return captured button data through `getUpdates` to the real Telegram gate. They cover approval of the original waiting RPC, callback answers and prompt edits with the configured device name and removed inline keyboard, repeated approve handling answering `Already decided` without changing the edited prompt, silent wrong user/chat callbacks, multiple shares, partial mount failure, denial, approval, cache hits, corrupt blobs, restart with persistent key/config and cleared approvals, and disabled devices without prompts. Process and command waits have deadlines. Cleanup sends SIGTERM and bounds the drain before forcing a stop.

## Telegram API override
Use `azath serve --dev --telegram-api-base http://127.0.0.1:9000` to target a local Telegram API stub. The flag requires `--dev` and accepts an HTTP or HTTPS origin without credentials, paths, queries, or fragments. The default remains `https://api.telegram.org`.

Only use disposable bot tokens with a test endpoint. Development mode reads secret references from environment variables and skips memory locking. This suite does not validate the production 1Password resolver or memory-locking setup.

## Limits
This is an assembled-software test, not a DSM emulator. It does not validate actual shared-folder mounting, DSM Task Scheduler, DSM certificate storage, systemd sandboxing, live Telegram or 1Password, or two-server failover. Expired/tampered/replayed callback and blocked-send shutdown cases remain covered by focused Go tests rather than this Docker suite. The container's `/proc/self/mountinfo` cannot contain positive test mounts under `/volume<digits>/<share>`, so positive mount-state skips are covered by Go unit tests through the injected snapshot. Docker covers command wiring and the existing unlock, partial failure, corrupt blob, denial, and disabled-device flows plus the textfile state written after denied and approved passes; it does not exercise DSM mount state, the 12-hour retry wall-clock window, or node-exporter reading the textfile.

Keep manual recovery available. After this test passes, validate one disposable encrypted shared folder on the target NAS before enabling boot automation for existing folders.
