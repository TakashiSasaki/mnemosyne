# Host Snapshot Manifest Semantics (`mnemosyne.host_snapshot`)

`mnemosyne.host_snapshot` produces and verifies coordinated SQLite backups of the default store (`mnemosyne.db`), shared store (`shared/mnemosyne.db`) and any named banks (`banks/*/mnemosyne.db`). The key storage layout determines the manifest version.

| Format | Key storage | Verification |
| --- | --- | --- |
| `1` | Separate `shared/bridge_shared_keys.db` | Counts and ordered row digests for slots and history. The diagnostics object is optional on older snapshots. |
| `2` | `shared_revisions` in the default store | Count and SHA-256 of all revision rows in `state["mnemosyne.db"]["shared_revisions"]`, plus mandatory `shared_key_diagnostics`. |

## Embedded revisions in format 2

Snapshot creation detects the table in the default store. If the table is absent, the legacy key file must exist. If the table is present, the legacy key file and its WAL, SHM and journal must be absent. The tool stops on an ambiguous or incomplete layout. It never creates a missing key database. Keep the complete pre-migration data directory separate during cutover.

The revision digest covers every column of live, superseded and explicitly forgotten revisions, ordered by `(key, version)`. Verification checks the revision columns, primary key, partial unique key index and version ordering. Snapshot creation, restore and the private MCP catalog all check that the unique index on `key` applies to `WHERE superseded_at IS NULL`. A different condition can leave future writes unprotected even while the current data has no duplicates. Each key can have at most one current revision. A current revision must have the highest version, a nonempty `current_memory_id` and an ownership flag. A key with no remaining current revision still contributes its history to the digest. A missing memory target remains reserved and contributes to the diagnostics.

Restore verifies the file set for the declared format, file checksums, SQLite integrity, counts, ordered digests and diagnostic values in a new directory. A format 1 restore preserves the separate key database. Use the offline migration to convert a verified format 1 backup before activating it with the embedded writer. A format 2 restore needs no key sidecar.

## Legacy `state.shared_key_links`

Format `1` manifests preserve `state.shared_key_links` unchanged for backward compatibility with historic snapshots:

- `current_without_history`: count of `shared_key_slots` rows lacking an active (`superseded_at IS NULL`) `shared_key_history` row with the same `(key, version, memory_id)`.
- `current_without_memory`: legacy shared-DB-only check counting `shared_key_slots` whose `current_memory_id` is absent from `shared/mnemosyne.db` (`working_memory` and `episodic_memory`). Because unified writes can target the default store (`mnemosyne.db`), this legacy field can be nonzero even when targets resolve in the default store.

## `shared_key_diagnostics`

Diagnostics are computed after releasing writer locks, using aggregate joins against verified staged databases opened read-only. Format 2 projects the current slots from `shared_revisions WHERE superseded_at IS NULL` and history from all revisions. Target resolution uses `current_memory_id`. Historical `memory_id` can legitimately differ after the move to the default store. In that case `active_history_changed_id` records the difference. Named banks are backed up and integrity-checked and are excluded from target resolution. The diagnostics omit all row contents and never modify records.

| Field | Semantics |
|---|---|
| `current_slots` | Total rows in `shared_key_slots`. |
| `target_default_only` | Slots whose `current_memory_id` exists in `mnemosyne.db` (`working_memory` or `episodic_memory`) and not in `shared/mnemosyne.db`. |
| `target_shared_only` | Slots whose `current_memory_id` exists in `shared/mnemosyne.db` (`working_memory` or `episodic_memory`) and not in `mnemosyne.db`. |
| `target_both` | Slots whose `current_memory_id` exists in both `mnemosyne.db` and `shared/mnemosyne.db` (counted once across tiers). |
| `target_neither` | Slots whose `current_memory_id` exists in neither `mnemosyne.db` nor `shared/mnemosyne.db` (including `NULL`). |
| `active_history_missing` | Slots with no active (`superseded_at IS NULL`) `shared_key_history` row for the slot's `(key, version)`. |
| `active_history_changed_id` | Slots with an active (`superseded_at IS NULL`) `shared_key_history` row for `(key, version)` where none matches `current_memory_id`. |
| `duplicate_active_history_keys` | Count of distinct `key` values having more than one active (`superseded_at IS NULL`) row in `shared_key_history`. |

Each store checks `working_memory` and `episodic_memory` via existence predicates so duplicate IDs across tiers or within a tier never double-count a slot (`target_default_only + target_shared_only + target_both + target_neither == current_slots`).

## Logging and Restore Verification

- **Snapshot logging**: After publishing a snapshot, `host_snapshot` logs the aggregate diagnostic counts and logs a warning when `target_neither > 0` without mutating data or failing the backup.
- **Restore compatibility**: Historic format `1` snapshots without `shared_key_diagnostics` continue to pass full file-checksum, SQLite integrity, and `state` verification. When `shared_key_diagnostics` is present, `restore` validates that it is an object with the exact diagnostic keys, non-negative integer values (rejecting `null`, booleans, strings, floats, negatives, and missing/extra keys), and exact equality with recomputed read-only diagnostics from the staged databases.

## Offline migration of a unified default bank

Use a matching build of this fork and the Go bridge. Keep the legacy service
and its settings available for rollback. Use separate new paths for every
snapshot, conversion and restore. Restrict them to the service account.

1. Rehearse with a verified format 1 snapshot. Stop the bridge, backend and
   other writers before taking the final coordinated snapshot. Preserve this
   snapshot and the old runtime. Use the service's maintenance lock.
2. Run the conversion with the new Python environment.

```sh
umask 077
"$python" -IB -m mnemosyne.host_migrate_keys --snapshot "$v1" --into "$new_data"
```

The tool restores the old databases privately, merges the history and live
slots into the default database, then reconstructs both legacy row streams
and compares the full ordered digests against the old manifest. It rejects
unrepresentable differences and keys still in the separate surface store.
The historical ID and the current reference may differ. Check the reported
`missing_or_changed_targets` before activation. A missing target remains
reserved. The migration check uses the MCP default session and global scope,
looking in working memory first and falling back to episodic memory only when
the working row is invisible or absent. The snapshot diagnostics above still
count physical references for compatibility. An inconsistent legacy projection
reports the affected table names without disclosing notes or keys. Do not derive
a new slot from arbitrary user-provided metadata.

3. Snapshot the converted directory and verify a format 2 restore before
   activation. Keep all non-database configuration, external blobs and
   credentials in their existing locations. Move the previous SQLite files
   and any sidecars together, outside the live data directory. Never mix
   an old WAL with a replacement DB.
4. Start the default-bank backend with `MNEMOSYNE_CORE_SHARED_KEYS=1` and
   the bridge with `--unify-shared-to-default`. Only the bridge should face
   clients. Its two private backend calls publish and read keys in the default
   bank. Confirm the public catalog and previous keyed reads before admitting
   writes. After new writes, reconcile them before reverting to an old copy.

For a format 1 logical daily restore without a native manifest, first take
a native format 1 snapshot of the offline restored directory. For a fresh
deployment with no default or key database, set the intended embedding model
and dimension, then run `"$python" -IB -m mnemosyne.host_migrate_keys --init-empty "$data"`
before startup. This mode is never a recovery path for a missing key DB.
The ordinary MCP JSON export omits the revision table and forgotten content.
Use the coordinated snapshot or the host's complete daily archive for recovery.
