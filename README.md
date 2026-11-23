# mnemosyne-mcp-bridge

A Go MCP bridge that sits in front of the Hermes-managed, **unmodified** Mnemosyne MCP server (`mnemosyne.cli mcp`) and adjusts its behavior without touching upstream Python code or adding Python virtual environments.

```text
client (Antigravity / ChatGPT tunnel / Caddy HTTPS / Hermes)
   -> 127.0.0.1:8787   mnemosyne-mcp-bridge        (this Go bridge)
   -> 127.0.0.1:8797   upstream Mnemosyne MCP      (unmodified, started from the Hermes venv)
```

## Features

1. **Zero Upstream Monkey-Patching**: Replaces `/data/mnemosyne-mcp` Python monkey-patches (`Server.version`, `uvicorn server_header=False`, `/healthz`) in a single static Go binary while running `python -m mnemosyne.cli mcp` unmodified on `127.0.0.1:8797`.
2. **Untruncated Recall & Write-Length Guardrails (`B1`, `B2/D2`)**:
   - Upstream runs with `MNEMOSYNE_RECALL_CONTENT_CAP=100000` so `mnemosyne_recall` and `mnemosyne_shared_recall` return full untruncated memories (matching `--recall-cap=100000`).
   - Enriches `mnemosyne_remember`, `mnemosyne_shared_remember`, `mnemosyne_recall`, `mnemosyne_shared_recall`, and `mnemosyne_validate` responses with `input_length`, `stored_length`, `content_length`, `recall_cap`, and `truncated` flags.
   - Returns full `stored_content` on `mnemosyne_shared_remember` and enforces write-size caps (`--max-write-chars=2000` on `remember`/`update`/`remember_canonical`/`validate(update)`/`batch`, `--max-shared-write-chars=1000` effective chars on `shared_remember`), rejecting over-length writes with split guidance.
3. **Composite Full-Text Recall (`B3`, `mnemosyne_recall_full`)**:
   - Adds `mnemosyne_recall_full`, which runs hybrid `mnemosyne_recall` and automatically fetches full, untruncated `content` (and `metadata`) via `mnemosyne_get` for each hit in a single call.
4. **Metadata & Attribution Normalization (`B4`, `B5`)**:
   - Normalizes array `metadata` (e.g. `["tag1", "tag2"]` -> `{"tags": ["tag1", "tag2"]}`) across `mnemosyne_remember`, `mnemosyne_shared_remember`, and `mnemosyne_batch`.
   - Extracts `[written_by: <agent> ...]` footers or client metadata to populate `metadata.written_by` automatically.
5. **Lexical Gate Recovery & Hybrid CJK Re-Ranking (`B6`, `B9`)**:
   - Pairs with `MNEMOSYNE_LEXICAL_GATE_MIN=0.15` on the upstream service and adds automatic token-decomposition fallback when a multi-token query returns 0 hits.
   - Re-ranks recall results using balanced hybrid weights (`0.5 vec + 0.3 fts + 0.2 importance` modulated by `recency_decay`) and dampens CJK single-character scatter FTS inflation using contiguous query-token match ratios.
6. **Active BEAM Memory Counts (`B8`)**:
   - Enriches `mnemosyne_stats` with `active_beam_total_memories` (`working_memory.total + episodic_memory.total`) alongside `legacy_total_memories`.
7. **Session Resilience & Schema Drift Detection**:
   - Maintains a keepalive-probed upstream session with automatic session replacement and SHA-256 catalog fingerprint verification.
   - Exposes `GET /healthz` with readiness, version (`<base>+local.<short-sha>[.dirty]`), tool count, and catalog fingerprint.

## Build & Verify

```bash
make check
make build
./bin/mnemosyne-mcp-bridge --version
```

## Service Units

- `deploy/mnemosyne-mcp-upstream.service`: runs unmodified upstream Mnemosyne MCP on `127.0.0.1:8797` via `scripts/run-upstream.sh`.
- `deploy/mnemosyne-mcp-bridge.service`: runs `bin/mnemosyne-mcp-bridge` on `127.0.0.1:8787`.

Licensed under the [MIT License](LICENSE).
