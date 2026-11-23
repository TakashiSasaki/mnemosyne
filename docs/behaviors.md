# Behaviours Adjusted by `mnemosyne-mcp-bridge`

Source: Mnemosyne shared memory `sf_81bf481304dc9836742e07b5` (2026-11-23, "Mnemosyne共有メモ改善要望") plus known pitfalls from the `mnemosyne-mcp` skill and live verification against upstream `mnemosyne` 4.0.0.

| # | Behaviour | Layer | Status | Implementation Summary |
|---|---|---|---|---|
| B1 | Content truncation is invisible (`shared_remember` / `shared_recall` / `recall` truncated at 500 chars; `remember` preview is 100 chars; `validate` previous_content is 200 chars) | config + bridge | Implemented | Upstream service sets `MNEMOSYNE_RECALL_CONTENT_CAP=100000` so `recall` / `shared_recall` return full untruncated content. Bridge adds `input_length`, `stored_length`, `content_length`, `recall_cap` (`100000`), and `truncated` flags, and enforces write limits (`--max-write-chars=2000` for normal/update/canonical/batch, `--max-shared-write-chars=1000` for `shared_remember`). |
| B2 | `mnemosyne_get` returns `not_found` for shared-surface IDs (`sf_...`) even with `bank="shared"` (`banks/shared/` vs `data/shared/`) | config + bridge (D2) | Implemented | Verified `get(bank="shared")` returns `not_found`. With `MNEMOSYNE_RECALL_CONTENT_CAP=100000`, `mnemosyne_shared_recall` returns full text for all existing shared memories (up to 7,141 chars), while new `mnemosyne_shared_remember` writes are capped at `1000` effective chars. |
| B3 | `recall` result `content` truncated at 500 chars; recall + get is always needed for long notes | bridge (D3) | Implemented | Added composite tool `mnemosyne_recall_full`, which runs `mnemosyne_recall` and automatically fetches full untruncated `content` and `metadata` via `mnemosyne_get` for each hit. |
| B4 | `metadata` passed as a JSON list fails (`list indices must be integers or slices, not str`) | bridge | Implemented | Input schemas allow `["object", "array"]` for `metadata`, and `preprocessToolCall` normalizes arrays (e.g. `["a","b"]` -> `{"tags":["a","b"]}`) in `mnemosyne_remember`, `mnemosyne_shared_remember`, and `mnemosyne_batch`. |
| B5 | Missing `written_by` attribution | bridge | Implemented | Extracts `[written_by: <agent> ...]` from `content` (or resolves from `author_id` / `clientInfo.name` / `--default-author`) and populates `metadata.written_by` (and `source` on `mnemosyne_remember_canonical`), reporting `attributed_to` and `content_has_written_by_footer`. |
| B6 | Multi-word queries return 0 results due to upstream lexical gate `_minimum_recall_relevance` (0.5 for 3 tokens, 0.3 for 4+ tokens) | config (D4) + bridge | Implemented | Upstream service sets `MNEMOSYNE_LEXICAL_GATE_MIN=0.15`. When any multi-token query still returns 0 hits, the bridge runs an automatic `token_decomposition` fallback across top distinctive tokens and merges/reranks hits. |
| B7 | `chatgpt` bank hits show `dense_score`/`vec` = 0.0 (`embedding_rows: 0` on 2 rows) | upstream ops | Documented | `default` bank vector coverage is 100% (294/294). `chatgpt` bank has 2 unindexed rows; reindexing is an offline upstream CLI operation. |
| B8 | `mnemosyne_stats.total_memories` (26) disagrees with `working_memory` total (294) | bridge | Implemented | Upstream `total_memories` counts the legacy `memories` table. Bridge enriches `stats` with `legacy_total_memories`, `active_beam_total_memories` (`working_memory.total + episodic_memory.total`), and `total_memories_note`. |
| B9 | Japanese particles and CJK single-character scatter inflate FTS scores (`fts_score=1.0` on unrelated long Japanese notes; working memory weights lexical+importance at 80% and `vec` at only 20%) | bridge | Implemented | Bridge re-ranks recall results using balanced hybrid weights (`0.5 vec + 0.3 fts + 0.2 importance` modulated by `recency_decay`) and dampens CJK single-character scatter using contiguous non-particle query-token match ratios (`token_match_ratio`), preserving `upstream_score`. |

## B1 details: where the limits come from

Verified against Hermes-managed upstream `mnemosyne` 4.0.0 (read-only inspection, 2026-11-23). Line numbers refer to `mnemosyne/core/beam.py` and `mnemosyne/mcp_tools.py` of that install.

| Limit | Value | Where | Configurable | Effect |
|---|---|---|---|---|
| Stored content size | no cap found | `mcp_tools.py`, `core/` (no `len(content)` rejection on write) | n/a | default DB has rows up to 6715 chars, shared DB up to 7141 chars, stored in full |
| Recall output cap | 500 chars | `RECALL_CONTENT_CAP = _env_int("MNEMOSYNE_RECALL_CONTENT_CAP", 500)` (`beam.py` L411) | env `MNEMOSYNE_RECALL_CONTENT_CAP`, resolved **once at import** (restart required) | `recall` / `shared_recall` results are cut to 500 chars |
| Store response preview | 100 chars (surface: 120) | `mcp_tools.py` L347 `content[:100]`, L492 `surface_content[:120]` | hard-coded literals | display only; does not affect stored content |
| Validate previous preview | 200 chars | `mcp_tools.py` L735 `prev_content[:200]` | hard-coded literal | display only in `mnemosyne_validate` response |
| Embedding input | `text-embedding-3-small` limit of 8191 tokens | `core/embeddings.py` | optional caps `MNEMOSYNE_EMBEDDING_MAX_CHARS` / `MNEMOSYNE_EMBEDDING_MAX_BYTES` | over-long inputs may fail embedding if uncapped; 0 errors in journal |
| Episodic degradation | 300 chars at tier 3 | `TIER3_MAX_CHARS` (`beam.py` L454), `SMART_COMPRESS` (L453) | env `MNEMOSYNE_TIER3_MAX_CHARS`, `MNEMOSYNE_SMART_COMPRESS` | degraded tier-3 episodic memories are summarized |
