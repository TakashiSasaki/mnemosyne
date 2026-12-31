"""Convert a verified unified v1 snapshot to a new data directory, offline.

Run with --snapshot PATH --into NEW_PATH. The input stays intact. For a fresh
installation only, use --init-empty DATA_DIR before first backend startup.
"""

import argparse
import contextlib
import json
import os
from pathlib import Path
import sqlite3
import tempfile

from mnemosyne import host_snapshot as snapshots
from mnemosyne.host_shared import ensure_schema

_HISTORY = (
    "key", "version", "memory_id", "kind", "content", "body", "importance",
    "veracity", "metadata_json", "written_by", "created_at", "superseded_at",
    "superseded_by_version", "superseded_by_memory_id",
)
_SLOTS = (
    "key", "current_memory_id", "version", "kind", "content", "body", "importance",
    "veracity", "metadata_json", "owned_memory_id", "written_by", "updated_by",
    "created_at", "updated_at",
)
_CURRENT = """
    SELECT key, current_memory_id, version, kind, content, body, importance,
           veracity, metadata_json, owned_memory_id, slot_author AS written_by,
           updated_by, slot_created_at AS created_at, created_at AS updated_at
    FROM main.shared_revisions WHERE superseded_at IS NULL
"""


def _projection_state(conn):
    """Reproduce every v1 field in the original digest order, including both IDs."""
    state = {}
    for table, query in (
        ("shared_key_slots", _CURRENT + " ORDER BY key"),
        ("shared_key_history", f"SELECT {','.join(_HISTORY)} FROM main.shared_revisions ORDER BY key,version"),
    ):
        state[table] = {
            "count": conn.execute(f"SELECT count(*) FROM ({query})").fetchone()[0],
            "rows_sha256": snapshots._rows_digest(conn.execute(query)),
        }
    return state


def _check_projection(conn, expected, message):
    actual = _projection_state(conn)
    if actual != expected:
        # The table names are fixed locally. Keep keys, text and digests out
        # of diagnostics even when the source manifest itself is malformed.
        changed = [table for table in actual if not isinstance(expected, dict) or actual[table] != expected.get(table)]
        raise ValueError(f"{message} ({', '.join(changed) or 'unexpected v1 table'})")


def verify(data, manifest):
    """Compare v1 digests and target resolution with a migrated or restored copy."""
    paths = snapshots._database_paths(data)
    if manifest["format"] != 1 or snapshots.KEYS in paths:
        raise ValueError("expected a v1 manifest and a v2 destination")
    state = snapshots._state(data, paths, integrity=True)
    expected = manifest["state"]
    revisions = state[snapshots.MEMORY.as_posix()].pop("shared_revisions")
    if state != {p: v for p, v in expected.items()
                 if p not in (snapshots.KEYS.as_posix(), "shared_key_links")}:
        raise ValueError("memory database counts changed")
    with snapshots._open(data / snapshots.MEMORY, "ro") as conn:
        _check_projection(conn, expected[snapshots.KEYS.as_posix()], "original slot or history fields differ")
        # Mirror BeamMemory.get for the default MCP session. A visible working
        # row shadows the episodic copy even when its text has diverged.
        mismatches = conn.execute("""
            SELECT count(*) FROM shared_revisions r
            LEFT JOIN working_memory w ON w.id=r.current_memory_id
                AND (w.session_id='mcp_default' OR w.scope='global')
            LEFT JOIN episodic_memory e ON w.id IS NULL AND e.id=r.current_memory_id
                AND (e.session_id='mcp_default' OR e.scope='global')
            WHERE r.superseded_at IS NULL
              AND (CASE WHEN w.id IS NOT NULL THEN w.content ELSE e.content END) IS NOT r.content
        """).fetchone()[0]
    diagnostics = snapshots._shared_key_diagnostics(data)
    if "shared_key_diagnostics" in manifest:
        snapshots._validate_shared_key_diagnostics(manifest["shared_key_diagnostics"], diagnostics)
    if diagnostics["target_shared_only"]:
        raise ValueError("snapshot still has keys in the separate surface store")
    return {"revisions": revisions["count"], "current": diagnostics["current_slots"],
            "changed_ids": diagnostics["active_history_changed_id"],
            "missing_or_changed_targets": mismatches}


def _convert(db, keys, expected):
    # The two tables agree on key + version. Historical IDs can predate the
    # move from the surface store, while live IDs must still resolve in default.
    with snapshots._open(db, "rw") as conn:
        conn.execute("PRAGMA temp_store=MEMORY")
        conn.execute("ATTACH DATABASE ? AS old", (keys.resolve().as_uri() + "?mode=ro",))
        for table, columns in (("shared_key_history", _HISTORY), ("shared_key_slots", _SLOTS)):
            if tuple(r[1] for r in conn.execute(f"PRAGMA old.table_xinfo({table})")) != columns:
                raise ValueError(f"unrecognized {table} schema")
        with conn:
            conn.execute("BEGIN IMMEDIATE")
            ensure_schema(conn)
            conn.execute(f"""
                INSERT INTO main.shared_revisions (
                    {','.join(_HISTORY)}, current_memory_id, owned_memory_id,
                    slot_author, updated_by, slot_created_at
                )
                SELECT {','.join('h.' + c for c in _HISTORY)},
                       s.current_memory_id, s.owned_memory_id, s.written_by,
                       s.updated_by, s.created_at
                FROM old.shared_key_history h LEFT JOIN old.shared_key_slots s
                    ON s.key=h.key AND s.version=h.version AND h.superseded_at IS NULL
            """)
            _check_projection(conn, expected, "legacy tables cannot be reproduced losslessly")


def migrate(source, destination):
    if destination.resolve().is_relative_to(source.resolve()):
        raise ValueError("destination must be outside the snapshot")
    manifest = json.loads((source / "manifest.json").read_text(encoding="utf-8"))
    if manifest["format"] != 1:
        raise ValueError("migration requires a v1 snapshot")
    with snapshots._publish(destination) as stage:
        with tempfile.TemporaryDirectory(dir=stage) as tmp:
            restored = Path(tmp) / "verified"
            snapshots.restore(source, restored)
            for rel in snapshots._database_paths(restored):
                if rel != snapshots.KEYS:
                    (stage / rel).parent.mkdir(mode=0o700, parents=True, exist_ok=True)
                    (restored / rel).rename(stage / rel)
            _convert(stage / snapshots.MEMORY, restored / snapshots.KEYS,
                     manifest["state"][snapshots.KEYS.as_posix()])
        return verify(stage, manifest)


def init_empty(root):
    """Initialize only a brand new default DB. Never infer an empty legacy index."""
    root.mkdir(mode=0o700, parents=True, exist_ok=True)
    target = root / snapshots.MEMORY
    for db in (target, root / snapshots.KEYS):
        if any(os.path.lexists(str(db) + suffix) for suffix in ("", "-wal", "-shm", "-journal")):
            raise FileExistsError("existing database or sidecar, use snapshot migration")
    from mnemosyne.core import beam

    # The separate surface is still used by non-keyed maintenance tools
    # and must be covered by snapshots even on a new installation.
    surface = root / snapshots.SHARED
    if not surface.exists():
        surface.parent.mkdir(mode=0o700, exist_ok=True)
        beam.init_beam(surface)
        beam.close_thread_connection(surface, allow_main_thread=True)
    with tempfile.TemporaryDirectory(dir=root) as tmp:
        db = Path(tmp) / "new.db"
        beam.init_beam(db)
        beam.close_thread_connection(db, allow_main_thread=True)
        with contextlib.closing(sqlite3.connect(db)) as conn, conn:
            conn.execute("BEGIN IMMEDIATE")
            ensure_schema(conn)
        db.chmod(0o600)
        os.link(db, target)
        snapshots._sync(root)


def main():
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--snapshot", type=Path)
    mode.add_argument("--init-empty", type=Path)
    parser.add_argument("--into", type=Path)
    args = parser.parse_args()
    if bool(args.snapshot) != bool(args.into):
        parser.error("--into must be used with --snapshot")
    if args.init_empty:
        init_empty(args.init_empty.resolve())
    else:
        print(json.dumps(migrate(args.snapshot.resolve(), args.into.absolute())))


if __name__ == "__main__":
    main()
