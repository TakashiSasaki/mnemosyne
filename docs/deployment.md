# Deploy Mnemosyne MCP on a Linux host

Use this guide to build the Mnemosyne service stack on a Linux host with systemd user services. Run the installation as the account that will own the SQLite stores. Install Bash, Git, tar, sha256sum, curl, jq, Python 3.12, uv and a Go toolchain that can select the version declared in `go.mod`. Building needs access to GitHub, Python package indexes and the Go module proxy configured on the destination.

## Build a release from GitHub

```bash
git clone --branch mcp-bridge --single-branch https://github.com/TakashiSasaki/mnemosyne.git mnemosyne-mcp-bridge
cd mnemosyne-mcp-bridge

mnemo_runtime="$HOME/.local/opt/mnemosyne-runtime"
mnemo_home="$HOME/.local/share/mnemosyne"
mnemo_units="$HOME/.config/systemd/user"
mnemo_config="$HOME/.config/mnemosyne"
mnemo_release="$mnemo_runtime/releases/$(git rev-parse --short=12 HEAD)-$(date -u +%Y%m%dT%H%M%SZ)"

./scripts/build-host-release.sh "$mnemo_release"
cat "$mnemo_release/source-revisions"
(cd "$mnemo_release" && sha256sum --check SHA256SUMS)
```

The builder archives the checked-out bridge commit and exports the exact proxy and backend commits pinned in [deploy/revisions.env](../deploy/revisions.env). It uses local Git objects when available and fetches missing commits by full ID. It checks the declared core version before stamping the exported source with the commit ID. The proxy is published on [mcp-bridge-openai-compat-proxy](https://github.com/TakashiSasaki/mnemosyne/tree/mcp-bridge-openai-compat-proxy). The [backend deployment branch](https://github.com/TakashiSasaki/mnemosyne/tree/fix/v4.0.0-kg-extraction-transactions) provides long-document embedding, scoped repair and coordinated snapshots. The output includes the binaries, standalone Python environment, unit templates, configuration examples, source revisions and the installed dependency inventory. Build at the final release path so the Python environment's absolute paths stay valid.

Keep the runtime and its `current` symlink, the SQLite stores, backups, credentials and service logs on a filesystem available whenever the services must run. On a host where the source checkout is on a removable filesystem, put the release and service data elsewhere. The units start their executables from the installed release.

## Run independently of Hermes

Hermes and other agents can connect to the same Streamable HTTP endpoint at `http://127.0.0.1:8787/mcp`. The build and runtime require no Hermes installation, profile, gateway, plugin or virtual environment. Use a Python 3.12 installation that will remain available if a client is removed. Check the resolved interpreter path with `readlink -f "$mnemo_release/core/bin/python"`.

The service units select `MNEMOSYNE_STANDALONE=1` before starting Python in isolated mode. The launcher clears inherited Hermes settings. The Core uses `MNEMOSYNE_HOME` (default `~/.local/share/mnemosyne`) for logs, blobs, plugins, caches and sync state. `MNEMOSYNE_DATA_DIR` selects the SQLite and YAML directory and defaults to `$MNEMOSYNE_HOME/data`. The private systemd environment file is `~/.config/mnemosyne/env`. In standalone mode MCP skips automatic dotenv discovery, importing legacy triples and inferring a fleet from neighboring profiles. An explicitly supplied `--env-file` still works. Existing installations running the Python package without this mode keep their profile defaults.

Before retiring a client, check for older stores, blobs, plugins or model files in its home and preserve any needed data. Back up non-SQLite assets separately. Test a cold start, reads and writes, retrieval, embedding recovery, a snapshot and its restore with the client directories unavailable. Check any tunnel supervisor for inherited client paths too. No agent needs direct access to the service's data directory or provider credentials.

## Unified shared keys

The example units use a separate shared store. If the default bank already stores keys in `shared_revisions` (snapshot format 2), keep the unified settings and [switch releases](#switch-a-release-with-a-compatible-database) without repeating the migration. For a fresh unified installation or an upgrade from bridge-managed keys, prepare the data **before starting the new release**.

1. For an upgrade, rehearse on a copy. Pause clients and all writers, drain ongoing calls and take a final coordinated v1 snapshot with the old release. Save the old release path, configuration and non-SQLite data. Stop the timers, maintenance jobs, bridge and backend before switching data or executables.
2. Run the new release's offline converter on the verified v1 snapshot. It restores into a new directory, checks every slot and history field, and preserves the original snapshot. Review target discrepancies in its report. A historical ID can differ from the live ID after an earlier bank move. A missing or edited backing row remains reserved. Resolve any keys that still depend exclusively on the separate surface before converting.

```bash
mnemo_python="$mnemo_release/core/bin/python"
MNEMOSYNE_STANDALONE=1 "$mnemo_python" -I -m mnemosyne.host_migrate_keys \
  --snapshot "$mnemo_home/backups/host-snapshots/<v1-archive>" \
  --into "$mnemo_home/verified-unified-data"
```

3. Follow the [restore procedure](#restore-and-roll-back) to switch the entire data directory, preserving configuration and non-SQLite files. Keep the old directory together with all sidecars. The new layout has `shared_revisions` in the default `mnemosyne.db`. Keep the separate surface database for historical data. Leave `shared/bridge_shared_keys.db` and its sidecars in the old directory.
4. **Fresh installation only**. Skip steps 1–3 and initialize the empty store once with the following command.

```bash
MNEMOSYNE_STANDALONE=1 "$mnemo_release/core/bin/python" -I -m mnemosyne.host_migrate_keys \
  --init-empty "$mnemo_home/data"
```

5. Set `MNEMOSYNE_CORE_SHARED_KEYS=1` in the backend environment file and add `--unify-shared-to-default` to the bridge's effective `ExecStart` using a systemd override. Keep its other settings, including the maintenance lock. The bridge ignores both SQLite path flags in this mode. Keep the backend on loopback and expose only the bridge to clients. Restart the matching backend and bridge together. The bridge refuses to start if the modes disagree or if the backend lacks either private tool.
6. Check `/healthz` for `core_shared_keys=true` and `ready=true`. Verify public keyed reads, history and known IDs. Test a synthetic create, compare-and-set update, stale write, deletion and re-creation on a disposable copy. Take a v2 snapshot and verify restore before resuming normal operation. A rollback requires the old binaries, configuration and matching v1 data. Reconcile subsequent writes first.

## Install and start a new host

The following installs the default units for a fresh account. On an existing stack, review the effective units and overrides with `systemctl --user cat` and use the release-switch procedure below.

```bash
install -d -m 700 "$mnemo_home" "$mnemo_config"
install -d -m 755 "$mnemo_units"
if [ ! -e "$mnemo_config/env" ]; then
  install -m 600 "$mnemo_release/host.env.example" "$mnemo_config/env"
fi
ln -s -- "$mnemo_release" "$mnemo_runtime/current"
install -m 644 "$mnemo_release"/units/* "$mnemo_units/"
systemctl --user daemon-reload
systemctl --user enable --now openai-compat-proxy.service mnemosyne-mcp-upstream.service mnemosyne-mcp.service

curl -fsS --retry 20 --retry-connrefused --retry-delay 1 http://127.0.0.1:8787/healthz
"$mnemo_runtime/current/bin/mnemosyne-check-host"
loginctl show-user "$(id -un)" -p Linger
```

The check initializes the default and shared stores, verifies the MCP catalog and reads statistics. The example environment supports this initial test without paid APIs. To exercise a synthetic write, search and exact retrieval on a disposable store, run `mnemosyne-check-host --write-probe`. For boot before the first login, enable linger for the service account with the destination's administrative permissions.

### Long notes

Preserve `--max-write-chars 65000 --max-shared-write-chars 65020` when overriding the bridge command. The extra 20 characters cover the longest automatic shared prefix. Keep the backend's `MNEMOSYNE_RECALL_CONTENT_CAP=100000` aligned with the bridge's `--recall-cap` default. Check the limits in MCP `tools/list` after startup. On an isolated store, compare the full Unicode body returned by `get`, `shared_get` and recall with the submitted text.

### Embedding and consolidation providers

In the private `$mnemo_config/env` file, set `OPENAI_API_KEY` and change `MNEMOSYNE_NO_EMBEDDINGS` to `false` to enable direct embeddings. The example uses `text-embedding-3-small` with dimension 1536 and an 8191-byte per-input cap. Long documents are split on UTF-8 character boundaries, each section is embedded, and the existing indexes store a normalized average. The document and full-text index retain the entire text. Reuse the same model, dimension and prefixes when migrating an existing index.

Set `MNEMOSYNE_LLM_API_KEY` and change `MNEMOSYNE_LLM_ENABLED` to `true` to enable the Chat Completions route through the local proxy. The proxy translates the legacy parameters for `gpt-6-luna`. Restart the upstream and bridge after editing the file. Keep the environment file and API keys on the destination host.

Check the effective configuration before sending a test request. In 4.2.5 a nonempty `llm_base_url` in `data/config.yaml` overrides the environment. Leave that YAML field empty to honor `MNEMOSYNE_LLM_BASE_URL=http://127.0.0.1:8798/v1`. Verify Chat Completions through the proxy and direct embeddings separately on synthetic data.

### Working-memory retention

The example sets `MNEMOSYNE_WM_TTL_HOURS=4320` (180 days). With the default `MNEMOSYNE_WM_HARD_EXPIRY=0`, unsummarized working memories survive that age threshold. The row limit still applies. Automatic trimming protects current unified key targets, including unpinned rows. Monitor working-memory counts and disk usage after upgrading. Set `MNEMOSYNE_WM_HARD_EXPIRY=1` only if the site's policy allows age-based deletion of unsummarized notes.

### HTTPS or Secure MCP Tunnel

For direct HTTPS, adapt [Caddyfile.example](../deploy/Caddyfile.example) with the destination's hostname and authorized client networks. The example limits access to loopback until the operator adds networks. If another proxy terminates client connections, configure client identity and authorization for that topology. Keep the backend and OpenAI proxy on loopback. After installing Caddy, check the authorized endpoint with `mnemosyne-check-host https://<hostname>/mcp`.

For a host with a configured `tunnel-client@mnemosyne.service`, point that profile at the bridge's MCP endpoint `http://127.0.0.1:8787/mcp`. Use the host's existing tunnel supervisor and credential handling. See the [Secure MCP Tunnel documentation](https://developers.openai.com/api/docs/guides/secure-mcp-tunnels).

```bash
mkdir -p "$mnemo_units/tunnel-client@mnemosyne.service.d"
cat >"$mnemo_units/tunnel-client@mnemosyne.service.d/20-mnemosyne-bridge-readiness.conf" <<'UNIT'
[Unit]
Wants=mnemosyne-mcp.service
After=mnemosyne-mcp.service

[Service]
Environment=PATH=/usr/local/bin:/usr/bin:/bin
UnsetEnvironment=HERMES_HOME HERMES_PROFILE PYTHONHOME PYTHONPATH
ExecStartPre=/usr/bin/curl --fail --silent --show-error --output /dev/null --max-time 2 --retry 15 --retry-delay 1 --retry-max-time 20 --retry-connrefused http://127.0.0.1:8787/healthz
UNIT

systemctl --user daemon-reload
systemctl --user enable tunnel-client@mnemosyne.service
systemctl --user restart tunnel-client@mnemosyne.service
```

Use the destination's `curl` executable path in `ExecStartPre`. The HTTP readiness check matters because the bridge process can start before its MCP backend is ready. For HTTPS clients, route the authorized reverse proxy to the bridge's `/mcp` and enable that reverse proxy at boot. The three internal listeners stay on loopback.

## Daily SQLite backup

The installed bridge and snapshot service share the lock at `%t/mnemosyne-maintenance.lock`. The backup includes the default, named-bank and separate shared databases. Format 1 also captures the bridge key database. Format 2 includes the unified revision table in the default bank and rejects a leftover bridge key database or its sidecars.

After the deployment check has initialized both stores, take a backup and enable the daily timer.

```bash
systemctl --user start mnemosyne-snapshot.service
systemctl --user enable --now mnemosyne-snapshot.timer
systemctl --user list-timers --all mnemosyne-snapshot.timer
journalctl --user-unit mnemosyne-snapshot.service -n 10
```

The timer runs at 18:00 UTC daily and catches up after a missed scheduled run. The snapshot job waits up to 100 seconds for maintenance and SQLite writer locks, then uses SQLite's backup API to copy the databases while writes are frozen. It validates and publishes the complete archive under `~/.local/share/mnemosyne/backups/host-snapshots` and leaves prior archives available. The manifest records file checksums, memory counts, and digests of all current and historical shared-key rows.

## Automatic embedding recovery

After checking the embedding route and taking a snapshot, inspect the default bank and enable the user timer. Applying a repair sends the current text of each selected note to the configured embedding provider. Use the same environment file, model, dimension, prefixes and chunking settings as the backend. Keep any host-specific overrides in sync between the two services.

```bash
mnemo_python="$mnemo_runtime/current/core/bin/python"
MNEMOSYNE_STANDALONE=1 MNEMOSYNE_HOME="$mnemo_home" "$mnemo_python" -I -m mnemosyne.host_backfill --db "$mnemo_home/data/mnemosyne.db" --missing --limit 5
systemctl --user enable --now mnemosyne-backfill.timer
systemctl --user start mnemosyne-backfill.service
systemctl --user list-timers --all mnemosyne-backfill.timer
journalctl --user-unit mnemosyne-backfill.service -n 10
```

The timer runs at minutes 07, 22, 37 and 52 each hour, with catch-up after downtime. Each pass attempts at most five active working memories without a stored embedding. The default bank includes shared notes on deployments with `--unify-shared-to-default`. The service leaves named banks, separate shared databases, archived data and episodic summaries alone. The example configuration disables embeddings until you enable the provider.

The scan uses the database as its work list. A private cursor in the user state directory records only the last attempted SQLite row number. Each pass resumes after that number and wraps around. A provider or storage failure stops the pass, preserves prior successful repairs, and leaves missing rows eligible for later passes. A busy lock defers work. The worker shares the bridge maintenance lock for local operations and releases it during inference. It checks the current text again before saving both vector entries in one transaction. A concurrent edit, deletion or completed repair takes precedence.

Use `mnemosyne_diagnose` to check `working_memory_without_embedding`. This count includes inactive rows. The separate `vec_working_missing` check can be zero while a note lacks both entries. For a missing search index entry with a stored vector, `repair_vec_working=true` copies that vector without any API call. See [single-note recovery](#embedding-repair-and-failure-logs) for a targeted retry.

## Restore and roll back

Restore into a new private directory. The command checks each database's checksum and SQLite integrity along with the memory counts, current shared keys, and historical revisions captured at backup time.

```bash
mnemo_python="$mnemo_runtime/current/core/bin/python"
MNEMOSYNE_STANDALONE=1 MNEMOSYNE_HOME="$mnemo_home" "$mnemo_python" -I -m mnemosyne.host_snapshot restore \
  --snapshot "$mnemo_home/backups/host-snapshots/<archive>" \
  --into "$mnemo_home/verified-restore-<archive>"
```

To activate a verified restore, first stop the snapshot and backfill timers and services, the bridge, and the upstream service. Stop any other processes writing the same databases. Copy the active `data/config.yaml`, if present, and any independently managed non-SQLite files into the verified restore at their existing relative paths. The snapshot contains the selected SQLite databases and its manifest. Move the current data directory aside as a unit with its SQLite sidecars, then move the verified restore into the configured data directory. Startup recreates transient caches and lock files. Keep the moved-aside data to preserve writes that occurred after the snapshot. Start the upstream and bridge, repeat the MCP checks, and re-enable the timers. If the restored data must be rolled back, repeat the service stop and directory swap using the moved-aside original.

## Migrate a 4.0 installation to 4.2.5

1. Test the release on a restored snapshot first. Check embedding dimensions, vector type, model, retention, and the LLM route. Keep the existing shared-store mode. Sites using `--unify-shared-to-default` must preserve that option in their bridge service override.
2. Pause clients and scheduled writers. Drain operations, stop the bridge and backend, and take a final coordinated snapshot including every named bank and the shared-key history. Save the configuration and any files outside the snapshot separately.
3. Restore to a new private directory. Run the 4.2.5 core's `init_beam` for each memory database with the intended settings. Check SQLite integrity, row counts and shared-key digests. CJK indexing installs triggers that call `cjk_bigram`. All direct writers must register this function. For an older unified store complete the [key migration](#unified-shared-keys) before starting the new bridge.
4. Switch the data directory, executable paths and maintenance interpreters while clients are paused. Start the backend, verify MCP, then start a fresh bridge. Its previous session cannot reconnect across this catalog change. Use the checks below, verify a snapshot restore and resume clients and scheduled jobs.
5. An older core cannot safely write the migrated databases. A downgrade requires the matching pre-migration data and configuration. Preserve and reconcile any subsequent writes before restoring an earlier snapshot.

## Check both catalogs

From the bridge checkout, run the following against a trusted absolute release
directory built by `scripts/build-host-release.sh`.

```bash
scripts/check-catalog-fingerprints.sh "$release"
```

On Linux this uses Bash 4.3+, iproute2, util-linux, GNU coreutils, awk, curl
and jq. It starts a private Core and bridge on dynamically assigned loopback
ports for each mode. It uses temporary stores, no host credentials and
disabled model providers. The script compares the observed catalogs with
`internal/bridge/catalog.go` in this checkout. Exit 0 means both modes match,
1 indicates drift and 2 indicates a measurement error. A mismatch requires
reviewing the schema, arguments, permissions and retry behavior before
changing either constant. Commit reviewed pins and verify a fresh build.
See the [Core integration guide](https://github.com/TakashiSasaki/mnemosyne/blob/fix/v4.0.0-kg-extraction-transactions/docs/host-upstream.md)
for the merge and database checks.

## Switch a release with a compatible database

The new [recall filters](behaviors.md) change the backend catalog even though Core still reports 4.2.5. Restart the bridge with the backend in the same maintenance window. Compare `catalog_fingerprint` in `/healthz` with the [pinned value](../internal/bridge/catalog.go) for the active mode before resuming clients. Use `expectedCoreKeysFingerprint` when `core_shared_keys` is true and `expectedCatalogFingerprint` otherwise.

Build and test the candidate in a new release directory. Take a fresh backup and save the previous `current` target. Stop the maintenance timers and services before changing the active release. Put the candidate unit files in the user unit directory and move the release symlink atomically.

```bash
if systemctl --user cat mnemosyne-backfill.timer >/dev/null 2>&1; then
  systemctl --user stop mnemosyne-backfill.timer mnemosyne-backfill.service
fi
systemctl --user stop mnemosyne-snapshot.timer mnemosyne-snapshot.service
install -m 644 "$mnemo_release"/units/* "$mnemo_units/"
mnemo_switch=$(mktemp -d "$mnemo_runtime/.switch-XXXXXX")
ln -s -- "$mnemo_release" "$mnemo_switch/current"
mv -Tf -- "$mnemo_switch/current" "$mnemo_runtime/current"
rmdir -- "$mnemo_switch"
systemctl --user daemon-reload
systemctl --user restart openai-compat-proxy.service mnemosyne-mcp-upstream.service mnemosyne-mcp.service
curl -fsS --retry 20 --retry-connrefused --retry-delay 1 http://127.0.0.1:8787/healthz
"$mnemo_runtime/current/bin/mnemosyne-check-host"
systemctl --user start mnemosyne-snapshot.service
systemctl --user enable --now mnemosyne-snapshot.timer
if [ -f "$mnemo_release/units/mnemosyne-backfill.timer" ]; then
  systemctl --user enable --now mnemosyne-backfill.timer
fi
```

For configuration rollback, repeat the switch with the previous release and its unit files. Retain the live data only when the replacement writer is compatible with the current schema. Use the separate restore procedure for a data rollback. If migrating a previous manual installation, archive any drop-ins that override `ExecStart`, the interpreter, or the snapshot path, and verify the effective commands with `systemctl --user cat` before starting the new release.

### Check that the release can run without the source volume

Inspect the effective units on the new host. Include override files, timer-driven jobs, the proxy and any tunnel or HTTPS entry point. Check the release, interpreter, configuration, state, backup and log paths after following symlinks. For example, these commands show the installed bridge and its actual working directory.

```bash
pid=$(systemctl --user show mnemosyne-mcp.service -p MainPID --value)
test "$pid" -gt 1
for path in "/proc/$pid/exe" "/proc/$pid/cwd" "$mnemo_runtime/current" "$mnemo_home"; do
  findmnt -T "$(readlink -e -- "$path")" -o TARGET,FSTYPE
done
```

A service can hold a volume open through a file descriptor or a mapped file. Check both before maintenance. A shared reverse proxy can also hold a log for another site.

In an isolated mount and network namespace, start the installed executables with an empty home, temporary stores, loopback listeners and external providers disabled. Write a synthetic shared key. Remove the source mount inside that namespace only. Read and update the same key, restart both processes, then verify the content and version again. Check the scheduled backup against the temporary stores and restore into a fresh directory.

### Check protocol readiness before switching or rolling back

Check the bridge's `/healthz` response and run `mnemosyne-check-host` without its optional write probe. The script checks bridge discovery, tool listing and statistics. For a direct backend check, send MCP `initialize` and `notifications/initialized`, then call `tools/list`. A plain GET to the backend MCP endpoint can return HTTP 400 while the backend is healthy. Use the same verified protocol check when restoring a previous release.

Core manages revisions and deletions in unified mode. Full-text expansion can use the core's optional `fullGetV1` extension. Individual lookups cover records omitted by older cores. See [bridge behavior](behaviors.md) for the response and logging contracts.

## Embedding repair and failure logs

For a specific active working-memory ID with a missing embedding, run the command below first for inspection. To apply it, run with `--apply` under the same environment file, model, dimension, input caps and chunking setting as the backend. The command writes the two index entries in one transaction, then reports `already_indexed` on a repeat run.

```bash
systemd-run --user --wait --pipe --collect \
  -p "EnvironmentFile=$HOME/.config/mnemosyne/env" \
  -E MNEMOSYNE_STANDALONE=1 -E "MNEMOSYNE_HOME=$mnemo_home" \
  -E MNEMOSYNE_EMBEDDING_CHUNK_DOCUMENTS=true \
  "$mnemo_python" -I -m mnemosyne.host_backfill \
  --db "$mnemo_home/data/mnemosyne.db" --memory-id '<memory-id>' \
  --lock "$XDG_RUNTIME_DIR/mnemosyne-maintenance.lock"
```

Check `journalctl --user-unit mnemosyne-snapshot.service` for snapshot failures. The bridge journal records when the backend startup wait begins and whether it recovers or reaches its deadline. The upstream journal distinguishes embedding generation errors from index write errors. The one-off backfill command reports these two stages separately as well.

## Verify both API routes

After enabling the paid providers, use synthetic content in a disposable store. Save a note and confirm an embedding-bearing recall. Run `mnemosyne_sleep` with `force=true` and confirm an episode plus an HTTP 200 completion in the proxy journal. Loopback health checks cover service readiness. These separate calls exercise the configured providers. Repeat the read check through the client-facing endpoint after a restart.

If Chat Completions returns 401, check the backend environment file for `MNEMOSYNE_LLM_API_KEY`. An OpenAI 400 for `max_tokens` indicates that the legacy request reached a model endpoint before conversion. A tunnel reporting connection refused during discovery should have the local readiness check above.
