# Core reliability and rollout checks

The six changes between `1847d4ab` and `bc2199c9` on `fix/v4.0.0-kg-extraction-transactions` affect batch diagnostics, snapshots, full-text retrieval and version parsing.

## Check a failed batch

`apply_beam_batch` reports the failing index and operation. The server log also classifies the cause as `memory_not_found`, `write_policy_rejected`, `sqlite_integrity`, `sqlite_operational`, `sqlite_database` or `internal_error`. The classification keeps exception text and memory contents out of the diagnostic.

The regression tests in `tests/test_forget_gist_cascade.py` check that a batch forget removes graph edges pointing to or from the target memory and its gist node. They also check that unrelated and similarly named nodes survive, and that a later failure rolls back both the deletion and the graph changes.

## Interpret a snapshot

New format 1 snapshots include [shared key diagnostics](host-snapshot.md) computed from staged databases after releasing the writer locks. The legacy `current_without_memory` count checks only the shared store. Inspect `target_neither` to find links unresolved in both the default and shared stores. Verify the intended deletion policy before repairing any such link.

Older format 1 snapshots remain supported without the new field. Run `python -I -m mnemosyne.host_snapshot restore --snapshot "$snapshot" --into "$new_target"` with an isolated, unused destination. A restore verifies checksums, SQLite integrity, state and any recorded shared key diagnostics without overwriting active data.

## Check mixed deployments

A bridge that supports [fullGetV1](mcp-full-get-extension.md) can request up to nine extra IDs in the same `mnemosyne_get` call. The core limits the additional serialized data to 2 MiB. The bridge retrieves any missing suffix with individual requests. This fallback also covers a core that ignores the extension. An older bridge continues to request one record at a time. Public tool schemas stay unchanged. The regenerated tool reference marks `mnemosyne_triple_end` as available over MCP.

## Verify a release

1. From an empty directory outside the source checkout, run the installed interpreter with `-I -c "from importlib.metadata import version; print(version('mnemosyne-memory'))"`. Verify the package revision and the locations of the interpreter, package, state and logs on persistent storage.
2. Use MCP `initialize` and `tools/list` against the Python backend. This revision exposes 31 tools. The Go bridge has a separate catalog. A plain GET to the backend MCP URL is insufficient for readiness.
3. Test a restart with synthetic data and the source volume absent in a private mount namespace. Confirm that a value written before the restart is still readable afterward.
4. Run `tests/test_version_regex_backtracking.py` in a test checkout to check version parsing. A fixed-width negative lookbehind now prevents repeated searches inside long runs of ASCII letters. The test compares results with the prior pattern and checks completion in a subprocess.
