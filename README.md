# mnemosyne-mcp-bridge

A Go MCP bridge in front of the standalone Mnemosyne MCP server (`mnemosyne.cli mcp`). To recreate the full stack on a fresh Linux host, use the [deployment guide](docs/deployment.md). It builds the bridge, compatibility proxy and maintenance backend from Git revisions, installs the systemd units and verifies MCP, backup and restore.

```text
client (Antigravity / ChatGPT tunnel / Caddy HTTPS / Hermes MCP)
   -> 127.0.0.1:8787   mnemosyne-mcp-bridge        (this Go bridge)
   -> 127.0.0.1:8797   standalone Mnemosyne MCP    (revision-stamped Python environment)
                       -> 127.0.0.1:8798           OpenAI Chat Completions compatibility proxy
```

## Features

1. **Standalone backend**. The Go bridge fronts `python -m mnemosyne.cli mcp` on `127.0.0.1:8797`. The deployment guide builds the maintained Python fork as a separate package. Hermes is an optional HTTP client. The service owns its environment, data, maintenance jobs and Python runtime.
2. **Untruncated Recall & Write-Length Guardrails (`B1`, `B2/D2`)**:
   - Upstream runs with `MNEMOSYNE_RECALL_CONTENT_CAP=100000` so `mnemosyne_recall` and `mnemosyne_shared_recall` return full untruncated memories (matching `--recall-cap=100000`).
   - Enriches `mnemosyne_remember`, `mnemosyne_shared_remember`, `mnemosyne_recall`, `mnemosyne_shared_recall`, and `mnemosyne_validate` responses with `input_length`, `stored_length`, `content_length`, `recall_cap`, and `truncated` flags.
   - The installed service accepts 65,000 characters per note and reserves up to 20 extra characters for shared prefixes (`--max-write-chars=65000`, `--max-shared-write-chars=65020`). Running the binary without those flags uses the conservative 2,000 and 1,000 defaults. Shared writes return the full `stored_content`. Over-limit writes return split guidance.
3. **Single-Call Shared Memory Readback (`B10`, `mnemosyne_shared_get` & `mnemosyne_get`)**:
   - Adds `mnemosyne_shared_get` (`memory_id` or `key`) for one-call retrieval. The default installation uses a separate shared store. With `--unify-shared-to-default`, shared tools use the default bank.
   - Extends `mnemosyne_get` with `store='surface'|'private'` (and `bank='surface'|'shared'` alias + automatic `sf_...` shared lookup when `bank`/`store` are omitted) and enriches store/recall responses with `get_tool` and `get_arguments`.
4. **Machine-Readable Write Rejections & Public Schema Enums (`B11`)**:
   - Publishes explicit `enum` lists for `kind` (`meta`, `preference`, `correction`, `identity`) and `veracity` (`stated`, `inferred`, `tool`, `imported`, `unknown`) in `tools/list`.
   - Aligns MCP `isError=true` with structured rejection payloads (`ok: false`, `stored: false`, `error_code`, `field`, `received`, `allowed_values`) so clients reliably distinguish saved vs rejected calls.
5. **Keyed Shared Rule Revisions & Optimistic Concurrency (`B12`)**:
   - Adds optional `key`, `expected_version`, and `expected_memory_id` to `mnemosyne_shared_remember`. The same effective text and kind return `unchanged`. A new revision returns `updated`, and stale expectations return `VERSION_CONFLICT`.
   - In unified mode Core commits the memory and its revision history in the default bank. The bridge opens no SQLite database. Existing unified installations need an [offline migration](docs/deployment.md#unified-shared-keys) before upgrading. Separate shared stores continue to use `bridge_shared_keys.db`.
6. **Composite Full-Text Recall (`B3`, `mnemosyne_recall_full`)**:
   - Adds `mnemosyne_recall_full`, which runs hybrid `mnemosyne_recall` and automatically fetches full, untruncated `content` (and `metadata`) via `mnemosyne_get` for each hit in a single call.
7. **Metadata & Attribution Normalization (`B4`, `B5`)**:
   - Normalizes array `metadata` (e.g. `["tag1", "tag2"]` -> `{"tags": ["tag1", "tag2"]}`) across `mnemosyne_remember`, `mnemosyne_shared_remember`, and `mnemosyne_batch`.
   - Extracts `[written_by: <agent> ...]` footers or client metadata to populate `metadata.written_by` automatically.
8. **Lexical Gate Recovery & Hybrid CJK Re-Ranking (`B6`, `B9`)**:
   - Pairs with `MNEMOSYNE_LEXICAL_GATE_MIN=0.15` on the upstream service and adds automatic token-decomposition fallback when a multi-token query returns 0 hits.
   - Re-ranks recall results using balanced hybrid weights (`0.5 vec + 0.3 fts + 0.2 importance` modulated by `recency_decay`) and dampens CJK single-character scatter FTS inflation using contiguous query-token match ratios.
9. **Active BEAM Memory Counts (`B8`)**:
   - Enriches `mnemosyne_stats` with `active_beam_total_memories` (`working_memory.total + episodic_memory.total`) alongside `legacy_total_memories`.
10. **Session Resilience & Schema Drift Detection**:
   - Maintains a keepalive-probed upstream session with automatic session replacement and SHA-256 catalog fingerprint verification.
   - Exposes `GET /healthz` with readiness, version (`<base>+local.<short-sha>[.dirty]`), tool count, and catalog fingerprint.

## Build & Verify

```bash
make check
make build
./bin/mnemosyne-mcp-bridge --version
```

## Service Units

- `deploy/mnemosyne-mcp-upstream.service` runs the standalone backend on `127.0.0.1:8797`.
- `deploy/mnemosyne-mcp-bridge.service` runs the installed Go bridge on `127.0.0.1:8787`.
- `deploy/mnemosyne-snapshot.timer` schedules the coordinated SQLite backup.
- `deploy/mnemosyne-backfill.timer` checks the default bank every 15 minutes and [restores missing working embeddings](docs/deployment.md#automatic-embedding-recovery) in small batches.

## OpenAI API Compatibility Proxy

This repository also contains `openai-compat-proxy` on the `mcp-bridge-openai-compat-proxy` branch. It runs as a separate systemd user service and forwards Mnemosyne 4.2.5 Chat Completions requests from `127.0.0.1:8798` to OpenAI for `gpt-6-luna`. It maps `max_tokens` to `max_completion_tokens` and removes `temperature` and `stop`.

For this route, leave `llm_base_url` empty in the core's `config.yaml`, set `MNEMOSYNE_LLM_BASE_URL=http://127.0.0.1:8798/v1` and supply the bearer credential through `MNEMOSYNE_LLM_API_KEY`. Embedding requests use the independently configured `MNEMOSYNE_EMBEDDING_API_URL`.

With Secure MCP Tunnel, start the user services in the order `openai-compat-proxy.service` → `mnemosyne-mcp-upstream.service` → `mnemosyne-mcp.service` → `tunnel-client@mnemosyne.service`. The tunnel client waits for HTTP 200 from `http://127.0.0.1:8787/healthz` before MCP discovery.

The host builder fetches the proxy at the revision recorded in [deploy/revisions.env](deploy/revisions.env). The proxy branch documents the HTTP transformations and its standalone configuration. [Proxy runbook](https://github.com/TakashiSasaki/mnemosyne/blob/mcp-bridge-openai-compat-proxy/docs/openai-compat-proxy.md)

Licensed under the [MIT License](LICENSE).
