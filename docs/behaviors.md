# Behaviours to adjust (backlog)

Source: Mnemosyne shared memory `sf_81bf481304dc9836742e07b5` (2026-11-23, "Mnemosyne共有メモ改善要望") plus known pitfalls from the `mnemosyne-mcp` skill and live observations. Status of every item: not started.

| # | Behaviour | Layer | Notes |
|---|---|---|---|
| B1 | Content truncation is invisible (`shared_remember` / `shared_recall` / `recall` show only ~500 chars) | bridge | Verified: the DB stores full content (7141 chars for `sf_431f4cc7a3463d0c144cf95b`), so truncation is read-side. Add input/stored length and `truncated`, document the limit, provide full-text retrieval. |
| B2 | `mnemosyne_get` returns `not_found` for shared-surface IDs (`sf_...`) on the default bank | bridge/upstream | `bank="shared"` not yet tested. |
| B3 | `recall` result `content` truncated; recall + get is always needed | bridge | Composite `recall_full`. |
| B4 | `metadata` passed as a list fails (`list indices must be integers or slices, not str`) | bridge | Normalize to an object. |
| B5 | Missing `written_by` attribution | bridge | Auto-append footer/metadata per caller. |
| B6 | Some queries return 0 results (e.g. `"mnemosyne improvement issue"` on `shared_recall`) | investigate | Cause unknown (FTS AND / threshold?). |
| B7 | `chatgpt` bank hits show `dense_score`/`vec` = 0.0 | investigate | Possibly missing vectors; reindex is an upstream operation. |
| B8 | `mnemosyne_stats.total_memories` (26) disagrees with `working_memory` total (293) | investigate | Definition unclear. |
| B9 | Japanese particles inflate FTS scores | bridge | Re-rank using `explain=True` `voice_scores`. |
