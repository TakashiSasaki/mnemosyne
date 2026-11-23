# Behaviours to adjust (backlog)

Source: Mnemosyne shared memory `sf_81bf481304dc9836742e07b5` (2026-11-23, "Mnemosyne共有メモ改善要望") plus known pitfalls from the `mnemosyne-mcp` skill and live observations. Status of every item: not started.

| # | Behaviour | Layer | Notes |
|---|---|---|---|
| B1 | Content truncation is invisible (`shared_remember` / `shared_recall` / `recall` show only ~500 chars) | bridge | Verified: the DB stores full content (7141 chars for `sf_431f4cc7a3463d0c144cf95b`), so truncation is read-side. Add input/stored length and `truncated`, document the limit, provide full-text retrieval. See [B1 details](#b1-details-where-the-limits-come-from). |
| B2 | `mnemosyne_get` returns `not_found` for shared-surface IDs (`sf_...`) on the default bank | bridge/upstream | `bank="shared"` not yet tested. |
| B3 | `recall` result `content` truncated; recall + get is always needed | bridge | Composite `recall_full`. |
| B4 | `metadata` passed as a list fails (`list indices must be integers or slices, not str`) | bridge | Normalize to an object. |
| B5 | Missing `written_by` attribution | bridge | Auto-append footer/metadata per caller. |
| B6 | Some queries return 0 results (e.g. `"mnemosyne improvement issue"` on `shared_recall`) | bridge/config | Cause found (not an index failure): upstream lexical gate `_minimum_recall_relevance` (4+ tokens: 0.3, 3 tokens: 0.5, else 0.15) drops vector-only candidates (`explain`: `kept_count: 0`). Env `MNEMOSYNE_LEXICAL_GATE_MIN` overrides it (read per call; 0.0 admits vector-only). Not yet applied. |
| B7 | `chatgpt` bank hits show `dense_score`/`vec` = 0.0 | investigate | Verified: `chatgpt` bank has `embedding_rows: 0` (2 working memories, no vectors). `default` bank is complete (294/294). Reindex is an upstream operation. |
| B8 | `mnemosyne_stats.total_memories` (26) disagrees with `working_memory` total (293) | investigate | Definition unclear. |
| B9 | Japanese particles inflate FTS scores | bridge | Re-rank using `explain=True` `voice_scores`. |

## B1 details: where the limits come from

Verified against Hermes-managed upstream `mnemosyne` 4.0.0 (read-only inspection, 2026-11-23). Line numbers refer to `mnemosyne/core/beam.py` of that install and may change after a Hermes update.

| Limit | Value | Where | Configurable | Effect |
|---|---|---|---|---|
| Stored content size | no cap found | `mcp_tools.py`, `core/` (no `len(content)` rejection on write) | n/a | default DB has rows up to 6715 chars, shared DB up to 7141 chars, stored in full |
| Recall output cap | 500 chars | `RECALL_CONTENT_CAP = _env_int("MNEMOSYNE_RECALL_CONTENT_CAP", 500)` (L411) | env `MNEMOSYNE_RECALL_CONTENT_CAP`, resolved **once at import** (restart required); invalid or non-positive values fall back to 500 | `recall` / `shared_recall` results are cut to this length; unset in `/home/ubuntu/.hermes/.env` today |
| Store response preview | 100 chars (surface: 120) | `mcp_tools.py` L347 `content[:100]`, L492 `surface_content[:120]` | hard-coded literals | display only; does not affect stored content |
| Embedding input | `text-embedding-3-small` limit of 8191 tokens (OpenAI documented, untested here) | `core/embeddings.py` | optional caps `MNEMOSYNE_EMBEDDING_MAX_CHARS` / `MNEMOSYNE_EMBEDDING_MAX_BYTES` (read per call, disabled by default; truncate embedding input only) | an over-long memory may fail to embed and fall back to FTS-only; no `embedding API request failed` in the journal over the last 2 days |
| Episodic degradation | 300 chars at tier 3 | `TIER3_MAX_CHARS` (L454), `SMART_COMPRESS` (L453, default on), `degrade_episodic` (L12478) | env `MNEMOSYNE_TIER3_MAX_CHARS`, `MNEMOSYNE_SMART_COMPRESS` | long episodic memories are compressed lossily when degraded; which rows degrade in practice was not investigated |

### Decision (proposed, not applied)

- Do not simply raise `MNEMOSYNE_RECALL_CONTENT_CAP`: recall returns `limit x cap` chars into every agent context, the cap applies to all agents, and long multi-topic memories rank worse. If raised at all, keep it modest (1000-2000).
- Keep upstream at 500 and solve it in the bridge: `recall_full` (recall followed by get), `truncated` / length fields in responses, documented limits in tool descriptions.
- Operational guidance: write atomic memories of a few hundred to ~1500 chars; use `mnemosyne_get` for full text; split long documents.
- If memories of several thousand chars become common, set `MNEMOSYNE_EMBEDDING_MAX_CHARS` / `_MAX_BYTES` so embedding does not fail.
