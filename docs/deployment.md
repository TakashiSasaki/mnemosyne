# Deploy Mnemosyne MCP on a Linux host

This setup uses systemd user services, a standalone Python environment, and the Go toolchain declared in the bridge's `go.mod`. The example uses Python 3.12, `uv`, `make`, `curl`, and `jq`. Run the installation as the user who will own the services and the SQLite stores.

## Source branches

| Repository | Branch or release | Role |
| --- | --- | --- |
| `TakashiSasaki/mnemosyne-mcp-bridge` | `main` | MCP bridge, launcher, and systemd templates |
| `TakashiSasaki/mnemosyne-mcp-bridge` | `feature/openai-compat-proxy` | Go Chat Completions compatibility proxy and its systemd unit |
| `mnemosyne-oss/mnemosyne` | `v4.0.0` at `1302fd66c3efc99a19e16d9079c9782e957aea51` | Published backend |
| `TakashiSasaki/mnemosyne` | `fix/v4.0.0-kg-extraction-transactions` | Optional backend with KG, packaging, trim, and host maintenance changes |

Include both bridge refs and the selected core ref when handing off the repositories. Check that the transferred refs contain the expected commits and docs. The instructions below take the published backend by default. For a fork backend, follow the fork branch's root `AGENTS.md` to build a separate, revision-stamped Python installation.

## Install the binaries and units

Set these two paths to the checkouts of the corresponding bridge branches.

```bash
mnemo_bridge_checkout=/absolute/path/to/bridge-main
mnemo_proxy_checkout=/absolute/path/to/openai-compat-proxy-checkout
mnemo_bin="$HOME/.local/bin"
mnemo_units="$HOME/.config/systemd/user"
mnemo_home="$HOME/.local/share/mnemosyne"

make -C "$mnemo_bridge_checkout" build
make -C "$mnemo_proxy_checkout" build-openai-compat-proxy

install -Dm755 "$mnemo_bridge_checkout/bin/mnemosyne-mcp-bridge" "$mnemo_bin/mnemosyne-mcp-bridge"
install -Dm755 "$mnemo_bridge_checkout/scripts/run-upstream.sh" "$mnemo_bin/mnemosyne-run-upstream"
install -Dm755 "$mnemo_proxy_checkout/bin/openai-compat-proxy" "$mnemo_bin/openai-compat-proxy"
install -Dm644 "$mnemo_bridge_checkout/deploy/mnemosyne-mcp-upstream.service" "$mnemo_units/mnemosyne-mcp-upstream.service"
install -Dm644 "$mnemo_bridge_checkout/deploy/mnemosyne-mcp-bridge.service" "$mnemo_units/mnemosyne-mcp.service"
install -Dm644 "$mnemo_proxy_checkout/deploy/openai-compat-proxy.service" "$mnemo_units/openai-compat-proxy.service"

"$mnemo_bin/mnemosyne-mcp-bridge" --version
"$mnemo_bin/openai-compat-proxy" --version
```

Each Go binary reports its source revision as `+local.<sha>`. For the published Python backend, create a fresh environment at the path used by the launcher. Run under the service account with a Python 3.12 interpreter on `PATH`.

```bash
install -d -m 700 "$mnemo_home"
uv venv --python python3.12 "$mnemo_home/venv"
uv pip install --python "$mnemo_home/venv/bin/python" \
  'mnemosyne-memory[mcp]==4.0.0' 'mcp==2.3.0' \
  'numpy>=1.26.4,<3' 'sqlite-vec==0.1.9' 'httpx>=0.27,<1'
```

NumPy and sqlite-vec are installed explicitly for this backend. Use `MNEMOSYNE_UPSTREAM_PYTHON` in the environment file to select a different standalone interpreter, such as the fork.

## Configure the two OpenAI API routes

Create `~/.config/mnemosyne/env` as a private file owned by the service user with mode `0600`. Replace the two placeholders with the appropriate OpenAI project credentials. Keep the file outside the source checkouts.

```ini
MNEMOSYNE_EMBEDDING_API_URL=https://api.openai.com/v1
MNEMOSYNE_EMBEDDING_MODEL=text-embedding-3-small
MNEMOSYNE_EMBEDDING_DIM=1536
MNEMOSYNE_EMBEDDING_MAX_BYTES=8191
OPENAI_API_KEY=<embedding-project-key>

MNEMOSYNE_LLM_ENABLED=true
MNEMOSYNE_LLM_BASE_URL=http://127.0.0.1:8798/v1
MNEMOSYNE_LLM_MODEL=gpt-6-luna
MNEMOSYNE_LLM_API_KEY=<chat-completions-project-key>
```

- The backend sends embeddings directly to OpenAI. With the host-maintenance fork and `MNEMOSYNE_EMBEDDING_CHUNK_DOCUMENTS=true`, it splits documents at UTF-8 character boundaries and embeds each section within the configured cap. The existing indexes store a normalized average of the sections for each document. The document and full-text index retain the complete text. Reuse the embedding model, dimension, and prefixes when moving an existing database. A model-space or dimension change needs a planned reindex.
- The backend sends Chat Completions to the loopback proxy. The proxy forwards requests to OpenAI with the configured bearer key, maps `max_tokens` to `max_completion_tokens`, and removes legacy `temperature` and `stop`. Mnemosyne 4.0.0 reads `MNEMOSYNE_LLM_API_KEY` for this route. Its separate conflict detector defaults to off and requires an HTTPS endpoint if enabled.
- The service defaults use `~/.local/share/mnemosyne/data`. Use explicit environment paths for a different location. Keep the default DB, named banks, shared DB, and `shared/bridge_shared_keys.db` together when transferring an existing installation. Use the coordinated snapshot described below or stop the source writers while taking a consistent copy.
- Working-memory retention defaults to 168 hours in the backend. Set `MNEMOSYNE_WM_TTL_HOURS` to the host's retention policy. Ordinary `sleep` considers unpinned pending memories after half that period. The operator can select larger bridge write limits with `--max-write-chars` and `--max-shared-write-chars` in a service override.

## Start at boot

The service order is the Go OpenAI proxy on loopback port 8798, the Python MCP backend on 8797, then the Go MCP bridge on 8787. Add the proxy dependency to the backend. The bridge unit already orders itself after the backend.

```bash
mkdir -p "$mnemo_units/mnemosyne-mcp-upstream.service.d"
cat >"$mnemo_units/mnemosyne-mcp-upstream.service.d/20-openai-compat-proxy.conf" <<'UNIT'
[Unit]
Wants=openai-compat-proxy.service
After=openai-compat-proxy.service
UNIT

systemctl --user daemon-reload
systemctl --user enable --now openai-compat-proxy.service mnemosyne-mcp-upstream.service mnemosyne-mcp.service
loginctl show-user "$(id -un)" -p Linger
```

Use `loginctl enable-linger "$(id -un)"` with the host's normal administrative permissions if linger is off and the stack must start before the first login.

For a host with a configured `tunnel-client@mnemosyne.service`, point that profile at the bridge's MCP endpoint `http://127.0.0.1:8787/mcp`. Use the host's existing tunnel supervisor and credential handling. See the [Secure MCP Tunnel documentation](https://developers.openai.com/api/docs/guides/secure-mcp-tunnels).

```bash
mkdir -p "$mnemo_units/tunnel-client@mnemosyne.service.d"
cat >"$mnemo_units/tunnel-client@mnemosyne.service.d/20-mnemosyne-bridge-readiness.conf" <<'UNIT'
[Unit]
Wants=mnemosyne-mcp.service
After=mnemosyne-mcp.service

[Service]
ExecStartPre=/usr/bin/curl --fail --silent --show-error --output /dev/null --max-time 2 --retry 15 --retry-delay 1 --retry-max-time 20 --retry-connrefused http://127.0.0.1:8787/healthz
UNIT

systemctl --user daemon-reload
systemctl --user enable tunnel-client@mnemosyne.service
systemctl --user restart tunnel-client@mnemosyne.service
```

Use the destination's `curl` executable path in `ExecStartPre`. The HTTP readiness check matters because the bridge process can start before its MCP backend is ready. For HTTPS clients, route the authorized reverse proxy to the bridge's `/mcp` and enable that reverse proxy at boot. The three internal listeners stay on loopback.

## Daily SQLite backup

Build the maintenance fork in a separate, revision-stamped Python environment with `sqlite-vec` installed. Point `~/.local/opt/mnemosyne-runtime/maintenance-core` to that environment. The bridge and snapshot unit must use the same stable lock path, `%t/mnemosyne-maintenance.lock` in the unit templates. When the bridge uses an `ExecStart` override, include `--maintenance-lock %t/mnemosyne-maintenance.lock` there as well. Keep traffic that changes shared-key state on the bridge so a tool call holds the lock for the entire update. Keep the lock file in place while either process is active.

```bash
install -Dm644 "$mnemo_bridge_checkout/deploy/mnemosyne-snapshot.service" "$mnemo_units/mnemosyne-snapshot.service"
install -Dm644 "$mnemo_bridge_checkout/deploy/mnemosyne-snapshot.timer" "$mnemo_units/mnemosyne-snapshot.timer"
systemctl --user daemon-reload
systemctl --user restart mnemosyne-mcp.service
curl -fsS --retry 20 --retry-connrefused --retry-delay 1 http://127.0.0.1:8787/healthz
systemctl --user start mnemosyne-snapshot.service
systemctl --user enable --now mnemosyne-snapshot.timer
systemctl --user list-timers --all mnemosyne-snapshot.timer
```

The timer runs at 18:00 UTC daily and catches up after a missed scheduled run. The snapshot job waits up to 100 seconds for maintenance and SQLite writer locks, then uses SQLite's backup API to copy the databases while writes are frozen. It validates and publishes the complete archive under `~/.local/share/mnemosyne/backups/host-snapshots` and leaves prior archives available. The manifest records file checksums, memory counts, and digests of all current and historical shared-key rows.

## Restore and roll back

Restore into a new private directory. The command checks each database's checksum and SQLite integrity along with the memory counts, current shared keys, and historical revisions captured at backup time.

```bash
mnemo_python="$HOME/.local/opt/mnemosyne-runtime/maintenance-core/bin/python"
"$mnemo_python" -m mnemosyne.host_snapshot restore \
  --snapshot "$mnemo_home/backups/host-snapshots/<archive>" \
  --into "$mnemo_home/verified-restore-<archive>"
```

To activate a verified restore, first stop the snapshot timer and service, the bridge, and the upstream service. Stop any other processes writing the same databases. Copy the active `data/config.yaml`, if present, and any independently managed non-SQLite files into the verified restore at their existing relative paths. The snapshot contains the selected SQLite databases and its manifest. Move the current data directory aside as a unit with its SQLite sidecars, then move the verified restore into the configured data directory. Startup recreates transient caches and lock files. Keep the moved-aside data to preserve writes that occurred after the snapshot. Start the upstream and bridge, repeat the MCP checks, and re-enable the timer. If the restored data must be rolled back, repeat the service stop and directory swap using the moved-aside original.

To switch back to an earlier maintenance release, restore the previously active bridge and upstream drop-ins and point `maintenance-core` at that release's Python environment. Check the effective configuration with `systemctl --user cat`. An upstream `40-backend-release.conf` takes precedence over `30-host-maintenance.conf` and can also set the interpreter used by `ExecStartPre`.

To roll back to the stack before host maintenance, disable `mnemosyne-snapshot.timer` and stop `mnemosyne-snapshot.service`. Move `30-host-maintenance.conf` out of both service drop-in directories and move the upstream `40-backend-release.conf` out if it is present. The earlier `10-root-runtime.conf` files select the previous bridge binary and stock Python environment. After either configuration rollback, run `systemctl --user daemon-reload`, restart the upstream and bridge, and repeat the MCP checks. Document chunking uses the existing index schema, so a configuration rollback can keep the new vectors and current databases. Use the separate data restore procedure if a database rollback is required.

## Embedding repair and failure logs

For a specific active working-memory ID with a missing embedding, run the command below first for inspection. To apply it, run with `--apply` under the same environment file, model, dimension, input caps and chunking setting as the backend. The command writes the two index entries in one transaction, then reports `already_indexed` on a repeat run.

```bash
systemd-run --user --wait --pipe --collect \
  -p "EnvironmentFile=$HOME/.config/mnemosyne/env" \
  -E MNEMOSYNE_EMBEDDING_CHUNK_DOCUMENTS=true \
  "$mnemo_python" -m mnemosyne.host_backfill \
  --db "$mnemo_home/data/shared/mnemosyne.db" --memory-id '<memory-id>'
```

Check `journalctl --user-unit mnemosyne-snapshot.service` for snapshot failures. The bridge journal records when the backend startup wait begins and whether it recovers or reaches its deadline. The upstream journal distinguishes embedding generation errors from index write errors. The one-off backfill command reports these two stages separately as well.

## Check the deployment

```bash
systemctl --user is-enabled openai-compat-proxy.service mnemosyne-mcp-upstream.service mnemosyne-mcp.service
systemctl --user is-active openai-compat-proxy.service mnemosyne-mcp-upstream.service mnemosyne-mcp.service
curl -fsS http://127.0.0.1:8798/healthz | jq -e '.status == "ok"'
curl -fsS http://127.0.0.1:8787/healthz | jq -e '.ready == true'
curl -fsS http://127.0.0.1:8787/mcp \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -H 'MCP-Protocol-Version: 2026-07-28' \
  -H 'Mcp-Method: tools/list' \
  --data '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"deployment-check","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}}}}' |
  jq -e '.result.tools | any(.name == "mnemosyne_stats")'
```

Repeat the MCP read through the actual client entry point after initial deployment and after reboot. For an API check, use a disposable store with synthetic text. Save one note, run `mnemosyne_sleep` with `force=true` against that store, and verify an episode and an HTTP 200 `gpt-6-luna` completion in the proxy journal. Check a vector-bearing recall for the embedding path. Both `/healthz` checks cover local service readiness, so these separate calls verify the two paid API paths.

If Chat Completions returns 401, check that the backend's environment supplies `MNEMOSYNE_LLM_API_KEY`. An OpenAI 400 for `max_tokens` indicates the legacy request reached a model endpoint before conversion. A tunnel that reports connection refused during discovery should have the startup dependencies and bridge readiness check above. Use the service journals to distinguish discovery, tunnel polling, and actual tool delivery.
