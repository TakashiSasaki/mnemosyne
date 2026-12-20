# Host Snapshot Manifest Semantics (`mnemosyne.host_snapshot`)

`mnemosyne.host_snapshot` produces and verifies format `1` coordinated SQLite backups across the default store (`mnemosyne.db`), shared store (`shared/mnemosyne.db`), shared-key index (`shared/bridge_shared_keys.db`), and any named banks (`banks/*/mnemosyne.db`).

## Legacy `state.shared_key_links`

Format `1` manifests preserve `state.shared_key_links` unchanged for backward compatibility with historic snapshots:

- `current_without_history`: count of `shared_key_slots` rows lacking an active (`superseded_at IS NULL`) `shared_key_history` row with the same `(key, version, memory_id)`.
- `current_without_memory`: legacy shared-DB-only check counting `shared_key_slots` whose `current_memory_id` is absent from `shared/mnemosyne.db` (`working_memory` and `episodic_memory`). Because unified writes can target the default store (`mnemosyne.db`), this legacy field can be nonzero even when targets resolve in the default store.

## Optional `shared_key_diagnostics` (New Format `1` Snapshots)

New format `1` snapshots add an optional top-level `shared_key_diagnostics` object computed after releasing writer locks, using read-only SQLite aggregate joins against the verified isolated staged databases (`mnemosyne.db`, `shared/mnemosyne.db`, and `shared/bridge_shared_keys.db`). Named banks (`banks/*/mnemosyne.db`) are backed up and integrity-checked, and are excluded from shared-key target resolution. No row contents are exposed, no relative time queries are used, and pre-existing logical inconsistencies are never repaired or failed during snapshot creation.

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
