# Core Reliability and Rollout Notes (2026-12-20)

This note summarizes the six reliability, diagnostics, and documentation updates added on `fix/v4.0.0-kg-extraction-transactions` after `1847d4ab` through `bc2199c9`, along with compatibility behavior and read-only operational checks.

## Summary of Changes

1. **Bounded batch failure logging and graph cascade tests**
   - `mnemosyne/batch_tool.py` classifies exceptions raised inside `apply_beam_batch` into fixed, bounded reason codes (`memory_not_found`, `write_policy_rejected`, `sqlite_integrity`, `sqlite_operational`, `sqlite_database`, or `internal_error`) in server logs without exposing raw exception text or memory payloads to callers.
   - `tests/test_forget_gist_cascade.py` adds regression coverage verifying that `forget()` and `forget_memory()` cascade cleanly to derived gists and knowledge-graph triples when the last parent memory is removed.

2. **Read-only `shared_key_diagnostics` in v1 host snapshots**
   - `mnemosyne/host_snapshot.py` adds an optional top-level `shared_key_diagnostics` object to new format `1` manifests, computed read-only against verified staged databases after writer locks are released.
   - Historic format `1` manifests without `shared_key_diagnostics` remain valid during `restore`, and `state.shared_key_links.current_without_memory` is preserved unchanged as a legacy shared-DB-only count. See [host-snapshot.md](host-snapshot.md) for field definitions and validation rules.

3. **Internal `mnemosyne.local/fullGetV1` MCP extension**
   - `mnemosyne/mcp_server.py` and `mnemosyne/mcp_tools.py` support an optional `params._meta["mnemosyne.local/fullGetV1"]` array on `mnemosyne_get` so a compatible bridge can fetch up to 9 additional memory IDs within the same `_create_instance` call, subject to a 2 MiB serialized response budget.
   - Public tool schemas are unchanged. See [mcp-full-get-extension.md](mcp-full-get-extension.md) for request/response bounds and prefix-fallback behavior.

4. **MCP tool schema documentation alignment**
   - `docs/api/tool-schema.mdx` was regenerated to reflect `mnemosyne_triple_end` as callable over MCP (31 MCP tools and 7 Hermes-plugin-only tools).

5. **Bounded regex matching for explicit version extraction**
   - `mnemosyne/core/beam.py` extracts Pattern B (`_VERSION_EXPLICIT_RE`) as a compiled pattern anchored with a constant-time negative lookbehind `(?<![a-zA-Z])` so long uninterrupted ASCII letter runs do not trigger quadratic backtracking.
   - `tests/test_version_regex_backtracking.py` adds equivalence checks against the prior expression and a subprocess throughput guard. Digit limits, separators, multilingual behavior, and input length limits are unchanged.

## Bridge and Core Compatibility Matrix

- **New bridge + new core (`bc2199c9`)**: The bridge can attach `params._meta["mnemosyne.local/fullGetV1"]` on `mnemosyne_get` to reduce per-call instance initialization during multi-result full-text expansion, while falling back to individual `mnemosyne_get` calls for any unreturned suffix.
- **New bridge + unpatched core**: An unpatched core ignores `params._meta["mnemosyne.local/fullGetV1"]` and omits `result._meta["mnemosyne.local/fullGetV1"]`, so the bridge falls back to ordinary `mnemosyne_get` calls with identical public output.
- **Legacy bridge + new core (`bc2199c9`)**: A legacy bridge does not send `params._meta["mnemosyne.local/fullGetV1"]`, so `mnemosyne_get` executes standard single-item retrieval.
- **Legacy snapshots + new `host_snapshot.py`**: Format `1` snapshots created before `shared_key_diagnostics` pass `restore` checksum, SQLite integrity, and `state` checks without modification.

## Read-Only Operational and Deployment Checks

Run verification against isolated or staged copies rather than live stores:

- **Use an isolated copy for restore checks**: `mnemosyne.host_snapshot restore` validates SHA-256 checksums, SQLite integrity (including `sqlite_vec` tables), `state` counts, and `shared_key_diagnostics` equality against a target directory. Running restore checks into a temporary directory avoids writer-lock contention and prevents accidental mutation of active production databases.
- **Source-independent release and venv checks**: Verify the deployed runtime environment without relying on a source checkout:
  - Confirm the installed package metadata version matches the expected local build stamp (`4.0.0+local.<short-sha>`) via `python -I -c "print(__import__('importlib.metadata', fromlist=['version']).version('mnemosyne-memory'))"`.
  - Confirm `sqlite_vec` and `mcp` import cleanly inside the target venv and that an MCP `initialize` and `tools/list` probe reports 31 MCP tools from the Python backend.
  - When verifying from a source checkout, run `python3 scripts/verify-docs.py` to confirm generated docs match the code.
