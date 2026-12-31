# Mnemosyne Memory Usage Guide

This Mnemosyne MCP server serves persistent cross-session and cross-agent memory shared across all agents on this host.

## 1. Single Shared Bank Policy (`default`)

- **Always use the `default` bank**: Omit `bank` (or pass `bank="default"`) for all normal reads, writes, updates, and consolidation.
- **Do not create per-agent banks**: Only pass a different `bank` name when the user explicitly requests an isolated tenant bank.
- **Unified `mnemosyne_shared_*` tools**: On this server, `mnemosyne_shared_*` tools are unified into the `default` bank. Prefer `mnemosyne_remember` / `mnemosyne_recall_full` for normal memories, and use `mnemosyne_shared_remember(key=...)` when you need key-based idempotent revisions.

## 2. Memory Inflow Routes (Choosing the Right Tool)

1. **Working Memory (`mnemosyne_remember`, `mnemosyne_shared_remember`, `mnemosyne_batch`)**:
   - Use for durable facts, findings, preferences, handoffs, and troubleshooting notes.
   - **When to use `extract=True` (LLM extraction)**: Default background regex extraction (`extract=False`) mainly captures dates/versions and simple English SVO patterns; it rarely extracts structured facts or triples from Japanese prose. Pass `extract=True` on high-value decisions, architecture facts, or relationships you want in the knowledge graph (`triples`), and keep `extract=False` for routine work logs to avoid extra LLM latency and cost.
   - Pass `key="<stable-key>"` to `mnemosyne_shared_remember` for idempotent single-active-revision rules (`expected_version` / `expected_memory_id` for optimistic concurrency). Keyed records are auto-pinned (`pinned=1`, exempt from `mnemosyne_sleep` and TTL/size trimming); unkeyed `mnemosyne_shared_remember` intentionally remains `pinned=0` (eligible for normal `sleep`). Because updating a key replaces `memory_id`, avoid linking `mnemosyne_graph_link` edges to keyed shared memories.
   - Set `veracity` accurately (`stated` for user assertions, `tool` for verified tool/command output, `inferred` for derived conclusions).
2. **Direct Structured Facts (Deterministic, Zero-LLM)**:
   - `mnemosyne_remember_canonical`: Single-source-of-truth identity/constant `(category, name)` slots (recommended for server specs and durable invariants: lives entirely in `mnemosyne.db`, included in JSON export v1.3, does not decay or get touched by `sleep`, and is NOT searched by `mnemosyne_recall` / `mnemosyne_recall_full`). Use `mnemosyne_move_canonical` (not remember+forget) to change a slot's category or name atomically while preserving history.
   - `mnemosyne_triple_add`: Temporal `(subject, predicate, object)` knowledge-graph edges with `valid_from` / `valid_until` and optional `source` provenance label.
3. **Ephemeral Scratchpad (`mnemosyne_scratchpad_write`)**:
   - Temporary session-only working notes not intended for long-term consolidation.
4. **Backup Scope Note**:
   - `mnemosyne_export` (JSON v1.3) includes `working_memory`, `episodic_memory`, `triples`, and `canonical_facts`. It omits the key registry and revision history. Use the host's coordinated snapshot (`mnemosyne-snapshot.service` / `host_snapshot`) for full backups.

## 3. Querying Memories & Recording Identifiers

- **Key registration** requires `mnemosyne_shared_remember(key=...)`. Adding `shared_key` or `shared_version` to ordinary metadata cannot create or advance a revision.
- **Avoid truncation**: Prefer `mnemosyne_recall_full` to retrieve full untruncated content in one call. When using `mnemosyne_recall`, follow up with `mnemosyne_get(memory_id=...)` if `truncated=true`.
- **Structured lookups**: Use `mnemosyne_shared_get(key=...)` for keyed revisions, `mnemosyne_recall_canonical` for canonical slots (separate from `mnemosyne_recall`; supports `list_categories=true`, `query` + `category`, `offset`/`has_more` paging, and `include_history=true`), `mnemosyne_move_canonical` for atomic category/name renames, `mnemosyne_diagnose` to check resolved `canonical.owner_id` and slot counts, and `mnemosyne_triple_query` / `mnemosyne_graph_query` for knowledge graph queries.
- **Query phrasing**: In hybrid recall, prefer space-separated technical keywords, identifiers, service names, or hostnames rather than particle-heavy full sentences.
- **Identifiers & `metadata`**: `metadata` is payload-only (NOT embedded or FTS-indexed). Always include searchable identifiers—commit SHAs, SHA-256 hashes, UUIDs, URLs, ticket IDs—directly inside `content` (and optionally in `canonical` / `triples` when querying a single current value).
- **Host conventions & CanonicalStore registry**: Call `mnemosyne_shared_get(key="guide:mnemosyne:usage")` for the latest host memory conventions (especially for clients without MCP Resource support), and `mnemosyne_shared_get(key="policy:canonical:registry")` for the `CanonicalStore` category registry, naming rules, and domain schemas.

## 4. Attribution & Non-Destructive Updates

- **Mandatory attribution**:
  - On create: append `[written_by: <agent> @ YYYY-MM-DD]` to `content` and pass `metadata={"written_by": "<agent>"}`.
  - On update (`mnemosyne_update`): fetch the current memory first, preserve the existing `[written_by: ...]` tag, and append `[updated_by: <agent> @ YYYY-MM-DD]`.
- **Non-destructive policy**: Do not delete (`mnemosyne_forget`, `mnemosyne_shared_forget`, `mnemosyne_forget_canonical`) or overwrite (`mnemosyne_move_canonical(overwrite=true)`) memories written by another agent without explicit user approval; prefer `mnemosyne_update` or a superseding revision.
