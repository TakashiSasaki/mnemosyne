"""Coordinated SQLite snapshots for a local Mnemosyne MCP deployment.

Manifest format ``1`` keeps ``state.shared_key_links.current_without_memory``
unchanged as a legacy shared-DB-only (``shared/mnemosyne.db``) check for backward
compatibility with historic snapshots. New format ``1`` snapshots additionally
record an optional top-level ``shared_key_diagnostics`` object computed read-only
from verified staged copies after writer locks are released. Format 2 requires
these diagnostics and keeps all revisions in the default memory database.
"""

import argparse
import contextlib
import datetime
import fcntl
import hashlib
import json
import logging
import os
from pathlib import Path
import shutil
import sqlite3
import tempfile
import time


logger = logging.getLogger(__name__)
MEMORY = Path("mnemosyne.db")
SHARED = Path("shared/mnemosyne.db")
KEYS = Path("shared/bridge_shared_keys.db")
MEMORY_TABLES = ("working_memory", "episodic_memory", "memory_embeddings", "facts", "kg_triples")
KEY_ORDERS = {"shared_key_slots": "key", "shared_key_history": "key, version"}
DIAGNOSTIC_KEYS = (
    "current_slots",
    "target_default_only",
    "target_shared_only",
    "target_both",
    "target_neither",
    "active_history_missing",
    "active_history_changed_id",
    "duplicate_active_history_keys",
)


@contextlib.contextmanager
def exclusive_lock(path, deadline):
    with os.fdopen(os.open(path, os.O_CREAT | os.O_RDWR, 0o600), "r+b") as lock:
        while True:
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                break
            except BlockingIOError:
                if time.monotonic() >= deadline:
                    raise TimeoutError("database maintenance lock deadline expired") from None
                time.sleep(0.05)
        yield


def _open(path, mode, timeout=5):
    return contextlib.closing(sqlite3.connect(path.as_uri() + "?mode=" + mode, uri=True, timeout=timeout))


def _database_paths(root, *, version=None):
    """Select the layout positively, never by assuming missing keys mean no keys."""
    if version is None:
        with _open(root / MEMORY, "ro") as conn:
            embedded = conn.execute(
                "SELECT 1 FROM sqlite_master WHERE type='table' AND name='shared_revisions'"
            ).fetchone()
        version = 2 if embedded else 1
    if type(version) is not int or version not in (1, 2):
        raise ValueError("unknown snapshot format")
    paths = {MEMORY, SHARED, *(p.relative_to(root) for p in root.glob("banks/*/mnemosyne.db"))}
    if version == 1:
        if not (root / KEYS).is_file():
            raise ValueError("missing legacy shared-key database")
        paths.add(KEYS)
    elif any(os.path.lexists(str(root / KEYS) + ext) for ext in ("", "-wal", "-shm", "-journal")):
        raise ValueError("unexpected legacy shared-key database or sidecar alongside embedded revisions")
    return sorted(paths)


def _rows_digest(rows):
    digest = hashlib.sha256()
    for row in rows:
        digest.update(json.dumps(row, ensure_ascii=False, separators=(",", ":")).encode() + b"\n")
    return digest.hexdigest()


def _revision_state(conn):
    # Reject an incomplete migration or an ambiguous active revision. A missing
    # memory target remains a reserved key and is reported in diagnostics.
    columns = {r[1]: r[5] for r in conn.execute("PRAGMA table_info(shared_revisions)")}
    required = {
        "key", "version", "memory_id", "kind", "content", "body", "importance", "veracity",
        "metadata_json", "written_by", "created_at", "superseded_at", "superseded_by_version",
        "superseded_by_memory_id", "current_memory_id", "owned_memory_id", "slot_author",
        "updated_by", "slot_created_at",
    }
    if not required <= columns.keys():
        raise ValueError("missing shared revision columns")
    primary = {name: pos for name, pos in columns.items() if pos}
    unique_current = conn.execute("""
        SELECT 1 FROM pragma_index_list('shared_revisions') AS idx
        WHERE idx."unique"=1 AND idx.partial=1
          AND (SELECT count(*) FROM pragma_index_info(idx.name))=1
          AND (SELECT name FROM pragma_index_info(idx.name))='key'
    """).fetchone()
    if primary != {"key": 1, "version": 2} or not unique_current:
        raise ValueError("missing shared revision key constraints")
    if conn.execute("""
        SELECT 1 FROM shared_revisions GROUP BY key
        HAVING key IS NULL OR key='' OR min(version)<1 OR sum(typeof(version)<>'integer')>0
            OR sum(superseded_at IS NULL)>1
            OR max(CASE WHEN superseded_at IS NULL THEN version END)<>max(version)
            OR sum(superseded_at IS NULL AND
                   (coalesce(current_memory_id, '')='' OR coalesce(owned_memory_id,-1) NOT IN (0,1)))>0
        LIMIT 1
    """).fetchone():
        raise ValueError("invalid shared revision sequence")
    return {
        "count": conn.execute("SELECT count(*) FROM shared_revisions").fetchone()[0],
        "rows_sha256": _rows_digest(conn.execute("SELECT * FROM shared_revisions ORDER BY key, version")),
    }


def _state(root, paths, *, integrity=False):
    state = {}
    for rel in paths:
        with _open(root / rel, "ro") as conn:
            if integrity:
                _check_integrity(conn, rel)
            tables = {r[0] for r in conn.execute("SELECT name FROM sqlite_master WHERE type='table'")}
            if rel == KEYS:
                state[rel.as_posix()] = {
                    table: {
                        "count": conn.execute(f"SELECT count(*) FROM {table}").fetchone()[0],
                        "rows_sha256": _rows_digest(conn.execute(f"SELECT * FROM {table} ORDER BY {order}")),
                    }
                    for table, order in KEY_ORDERS.items()
                }
            else:
                if not {"working_memory", "episodic_memory"} <= tables:
                    raise ValueError(f"{rel}: missing required memory tables")
                state[rel.as_posix()] = {
                    table: conn.execute(f"SELECT count(*) FROM {table}").fetchone()[0]
                    for table in MEMORY_TABLES if table in tables
                }
                if rel == MEMORY:
                    if ("shared_revisions" in tables) != (KEYS not in paths):
                        raise ValueError("shared revision layout differs from snapshot paths")
                    if KEYS not in paths:
                        state[rel.as_posix()]["shared_revisions"] = _revision_state(conn)
    if KEYS not in paths:
        return state
    with _open(root / KEYS, "ro") as conn:
        conn.execute("ATTACH DATABASE ? AS memo", ((root / SHARED).as_uri() + "?mode=ro",))
        # Legacy shared-only link check retained unchanged in state for v1 compatibility.
        state["shared_key_links"] = {
            "current_without_history": conn.execute("""
                SELECT count(*) FROM shared_key_slots s
                LEFT JOIN shared_key_history h ON h.key=s.key AND h.version=s.version
                    AND h.memory_id=s.current_memory_id AND h.superseded_at IS NULL
                WHERE h.key IS NULL
            """).fetchone()[0],
            "current_without_memory": conn.execute("""
                SELECT count(*) FROM shared_key_slots s
                LEFT JOIN memo.working_memory w ON w.id=s.current_memory_id
                LEFT JOIN memo.episodic_memory e ON e.id=s.current_memory_id
                WHERE w.id IS NULL AND e.id IS NULL
            """).fetchone()[0],
        }
    return state


def _shared_key_diagnostics(stage):
    """Compute read-only aggregate shared-key diagnostics from verified staged DBs.

    Checks target resolution across both default (``mnemosyne.db``) and legacy
    shared (``shared/mnemosyne.db``) working + episodic tiers without double
    counting, ignoring named banks. Never exposes row contents or mutates data.
    """
    legacy = (stage / KEYS).is_file()
    with _open(stage / (KEYS if legacy else MEMORY), "ro") as conn:
        if legacy:
            conn.execute("ATTACH DATABASE ? AS default_db", ((stage / MEMORY).as_uri() + "?mode=ro",))
        else:
            # Expose the two legacy projections for the same aggregate checks.
            # Migration may have retargeted a key without changing its historical ID.
            conn.execute("""CREATE TEMP VIEW shared_key_slots AS
                SELECT key, version, current_memory_id FROM main.shared_revisions
                WHERE superseded_at IS NULL""")
            conn.execute("""CREATE TEMP VIEW shared_key_history AS
                SELECT key, version, memory_id, superseded_at FROM main.shared_revisions""")
        default_db = "default_db" if legacy else "main"
        conn.execute("ATTACH DATABASE ? AS shared_db", ((stage / SHARED).as_uri() + "?mode=ro",))
        slot_counts = conn.execute(f"""
            SELECT
                count(*),
                coalesce(sum(CASE WHEN in_default = 1 AND in_shared = 0 THEN 1 ELSE 0 END), 0),
                coalesce(sum(CASE WHEN in_default = 0 AND in_shared = 1 THEN 1 ELSE 0 END), 0),
                coalesce(sum(CASE WHEN in_default = 1 AND in_shared = 1 THEN 1 ELSE 0 END), 0),
                coalesce(sum(CASE WHEN in_default = 0 AND in_shared = 0 THEN 1 ELSE 0 END), 0),
                coalesce(sum(CASE WHEN has_active_key_version = 0 THEN 1 ELSE 0 END), 0),
                coalesce(sum(CASE WHEN has_active_key_version = 1 AND has_active_exact = 0 THEN 1 ELSE 0 END), 0)
            FROM (
                SELECT
                    (
                        EXISTS (SELECT 1 FROM {default_db}.working_memory w WHERE w.id = s.current_memory_id)
                        OR EXISTS (SELECT 1 FROM {default_db}.episodic_memory e WHERE e.id = s.current_memory_id)
                    ) AS in_default,
                    (
                        EXISTS (SELECT 1 FROM shared_db.working_memory w WHERE w.id = s.current_memory_id)
                        OR EXISTS (SELECT 1 FROM shared_db.episodic_memory e WHERE e.id = s.current_memory_id)
                    ) AS in_shared,
                    EXISTS (
                        SELECT 1 FROM shared_key_history h
                        WHERE h.key = s.key AND h.version = s.version AND h.superseded_at IS NULL
                    ) AS has_active_key_version,
                    EXISTS (
                        SELECT 1 FROM shared_key_history h
                        WHERE h.key = s.key AND h.version = s.version
                            AND h.memory_id = s.current_memory_id AND h.superseded_at IS NULL
                    ) AS has_active_exact
                FROM shared_key_slots s
            )
        """).fetchone()
        dup_active_keys = conn.execute("""
            SELECT count(*) FROM (
                SELECT key FROM shared_key_history
                WHERE superseded_at IS NULL
                GROUP BY key
                HAVING count(*) > 1
            )
        """).fetchone()[0]
    values = (*slot_counts, dup_active_keys)
    return {name: int(value) for name, value in zip(DIAGNOSTIC_KEYS, values, strict=True)}


def _validate_shared_key_diagnostics(raw, expected):
    if not isinstance(raw, dict):
        raise ValueError("manifest shared_key_diagnostics must be an object")
    if set(raw.keys()) != set(DIAGNOSTIC_KEYS):
        raise ValueError("manifest shared_key_diagnostics keys differ from expected schema")
    for key in DIAGNOSTIC_KEYS:
        value = raw[key]
        if type(value) is not int or value < 0:
            raise ValueError(f"manifest shared_key_diagnostics.{key} must be a non-negative integer")
    if raw != expected:
        raise ValueError("restored shared-key diagnostics differ from the manifest")


def _check_integrity(conn, rel):
    if conn.execute("SELECT 1 FROM sqlite_master WHERE sql LIKE 'CREATE VIRTUAL TABLE%USING vec0%'").fetchone():
        import sqlite_vec

        conn.enable_load_extension(True)
        try:
            sqlite_vec.load(conn)
        finally:
            conn.enable_load_extension(False)
    result = conn.execute("PRAGMA integrity_check").fetchall()
    if result != [("ok",)]:
        raise ValueError(f"{rel}: SQLite integrity check failed")


def _file_hash(path):
    digest = hashlib.sha256()
    with path.open("rb") as handle:
        for chunk in iter(lambda: handle.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def _sync(path):
    fd = os.open(path, os.O_RDONLY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


@contextlib.contextmanager
def _publish(destination):
    if destination.exists():
        raise FileExistsError(destination)
    destination.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    stage = Path(tempfile.mkdtemp(prefix=".mnemosyne-", dir=destination.parent))
    try:
        yield stage
        for folder, _, files in os.walk(stage, topdown=False):
            for name in files:
                _sync(Path(folder) / name)
            _sync(folder)
        stage.rename(destination)
        _sync(destination.parent)
    finally:
        if stage.exists():
            shutil.rmtree(stage)


def snapshot(root, destination, lock_path, timeout):
    with _publish(destination) as stage:
        deadline = time.monotonic() + timeout
        with exclusive_lock(lock_path, deadline), contextlib.ExitStack() as locks:
            paths = _database_paths(root)
            # Freeze writers to each file. Separate read connections can run
            # SQLite's online backup while these reserved locks are held.
            for rel in paths:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise TimeoutError("SQLite writer lock deadline expired")
                writer = locks.enter_context(_open(root / rel, "rw", remaining))
                writer.execute("BEGIN IMMEDIATE")
            captured = _state(root, paths)
            for rel in paths:
                copy = stage / rel
                copy.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
                with _open(root / rel, "ro") as src, contextlib.closing(sqlite3.connect(copy)) as dst:
                    src.backup(dst)
                    dst.execute("PRAGMA journal_mode=DELETE")
        if _state(stage, paths, integrity=True) != captured:
            raise ValueError("snapshot contents differ from the frozen source")
        diagnostics = _shared_key_diagnostics(stage)
        manifest = {
            "format": 1 if KEYS in paths else 2,
            "created_at": datetime.datetime.now(datetime.timezone.utc).isoformat(),
            "files": {p.as_posix(): _file_hash(stage / p) for p in paths},
            "state": captured,
            "shared_key_diagnostics": diagnostics,
        }
        (stage / "manifest.json").write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")
    logger.info("snapshot complete path=%s databases=%d", destination, len(paths))
    logger.info(
        "shared_key_diagnostics current_slots=%d target_default_only=%d target_shared_only=%d "
        "target_both=%d target_neither=%d active_history_missing=%d active_history_changed_id=%d "
        "duplicate_active_history_keys=%d",
        *(diagnostics[key] for key in DIAGNOSTIC_KEYS),
    )
    if diagnostics["target_neither"] > 0:
        logger.warning(
            "shared_key_diagnostics flagged unresolved_targets=%d (existing data not modified)",
            diagnostics["target_neither"],
        )


def restore(snapshot_dir, destination):
    manifest = json.loads((snapshot_dir / "manifest.json").read_text(encoding="utf-8"))
    paths = {Path(p) for p in manifest["files"]}
    version = manifest["format"]
    if type(version) is not int or set(_database_paths(snapshot_dir, version=version)) != paths:
        raise ValueError("snapshot manifest does not describe the expected database paths")
    with _publish(destination) as stage:
        for rel in sorted(paths):
            copy = stage / rel
            copy.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
            shutil.copyfile(snapshot_dir / rel, copy)
            if _file_hash(copy) != manifest["files"][rel.as_posix()]:
                raise ValueError(f"{rel}: backup checksum mismatch")
        if _state(stage, sorted(paths), integrity=True) != manifest["state"]:
            raise ValueError("restored memory counts or shared-key history differ from the manifest")
        if manifest["format"] == 2 and "shared_key_diagnostics" not in manifest:
            raise ValueError("missing shared_key_diagnostics")
        if "shared_key_diagnostics" in manifest:
            _validate_shared_key_diagnostics(
                manifest["shared_key_diagnostics"],
                _shared_key_diagnostics(stage),
            )
        shutil.copyfile(snapshot_dir / "manifest.json", stage / "manifest.json")
    logger.info("restore verified path=%s databases=%d", destination, len(paths))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    take = commands.add_parser("snapshot")
    take.add_argument("--data", type=Path, required=True)
    take.add_argument("--backup-root", type=Path, required=True)
    take.add_argument("--lock", type=Path, required=True)
    take.add_argument("--lock-timeout", type=float, default=100)
    copy = commands.add_parser("restore")
    copy.add_argument("--snapshot", type=Path, required=True)
    copy.add_argument("--into", type=Path, required=True)
    args = parser.parse_args()
    logging.basicConfig(level=logging.INFO, format="%(levelname)s %(message)s")
    os.umask(0o077)
    try:
        if args.command == "snapshot":
            name = datetime.datetime.now(datetime.timezone.utc).strftime("%Y%m%dT%H%M%S.%fZ")
            snapshot(args.data.resolve(), args.backup_root.resolve() / name, args.lock, args.lock_timeout)
        else:
            restore(args.snapshot.resolve(), args.into.resolve())
    except (OSError, ValueError, sqlite3.Error, KeyError) as exc:
        logger.error("%s failed: %s", args.command, exc)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
