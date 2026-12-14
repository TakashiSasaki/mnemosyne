# Mnemosyne Memory Usage Guide

This Mnemosyne MCP server serves persistent cross-session and cross-agent memory shared across all agents on this host.

## 1. Single Shared Bank Policy (`default`)

- **Always use the `default` bank**: Omit `bank` (or pass `bank="default"`) for all normal reads, writes, updates, and consolidation.
- **Do not create per-agent banks**: Only pass a different `bank` name when the user explicitly requests an isolated tenant bank.
- **Unified `mnemosyne_shared_*` tools**: On this server, `mnemosyne_shared_*` tools are unified into the `default` bank. Prefer `mnemosyne_remember` / `mnemosyne_recall_full` for normal memories, and use `mnemosyne_shared_remember(key=...)` when you need key-based idempotent revisions.

## 2. Memory Inflow Routes (Choosing the Right Tool)

1. **Working Memory (`mnemosyne_remember`, `mnemosyne_shared_remember`, `mnemosyne_batch`)**:
   - Use for durable facts, findings, preferences, handoffs, and troubleshooting notes.
   - Pass `extract=True` on high-value facts to also extract `(subject, predicate, object)` knowledge-graph triples via LLM.
   - Pass `key="<stable-key>"` to `mnemosyne_shared_remember` for idempotent single-active-revision rules (`expected_version` / `expected_memory_id` for optimistic concurrency).
   - Set `veracity` accurately (`stated` for user assertions, `tool` for verified tool/command output, `inferred` for derived conclusions).
2. **Direct Structured Facts**:
   - `mnemosyne_remember_canonical`: Single-source-of-truth identity/constant `(category, name)` slots that must not contradict themselves over time.
   - `mnemosyne_triple_add`: Temporal `(subject, predicate, object)` knowledge-graph edges with `valid_from` / `valid_until`.
3. **Ephemeral Scratchpad (`mnemosyne_scratchpad_write`)**:
   - Temporary session-only working notes not intended for long-term consolidation.

## 3. Querying Memories Completely

- **Avoid truncation**: Prefer `mnemosyne_recall_full` to retrieve full untruncated content in one call. When using `mnemosyne_recall`, follow up with `mnemosyne_get(memory_id=...)` if `truncated=true`.
- **Structured lookups**: Use `mnemosyne_shared_get(key=...)` for keyed revisions, `mnemosyne_recall_canonical` for canonical slots, and `mnemosyne_triple_query` / `mnemosyne_graph_query` for knowledge graph queries.
- **Query phrasing**: In hybrid recall, prefer space-separated technical keywords, identifiers, service names, or hostnames rather than particle-heavy full sentences.
- **`metadata` is payload-only**: Metadata is not embedded or FTS-indexed; include searchable keywords in `content`.

## 4. Attribution & Non-Destructive Updates

- **Mandatory attribution**:
  - On create: append `[written_by: <agent> @ YYYY-MM-DD]` to `content` and pass `metadata={"written_by": "<agent>"}`.
  - On update (`mnemosyne_update`): fetch the current memory first, preserve the existing `[written_by: ...]` tag, and append `[updated_by: <agent> @ YYYY-MM-DD]`.
- **Non-destructive policy**: Do not delete (`mnemosyne_forget`, `mnemosyne_shared_forget`, `mnemosyne_forget_canonical`) memories written by another agent without explicit user approval; prefer `mnemosyne_update` or a superseding revision.
