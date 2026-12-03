"""Coordinated SQLite snapshots for a local Mnemosyne MCP deployment."""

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


def _database_paths(root):
    return sorted({MEMORY, SHARED, KEYS, *(p.relative_to(root) for p in root.glob("banks/*/mnemosyne.db"))})


def _rows_digest(rows):
    digest = hashlib.sha256()
    for row in rows:
        digest.update(json.dumps(row, ensure_ascii=False, separators=(",", ":")).encode() + b"\n")
    return digest.hexdigest()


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
    with _open(root / KEYS, "ro") as conn:
        conn.execute("ATTACH DATABASE ? AS memo", ((root / SHARED).as_uri() + "?mode=ro",))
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
        manifest = {
            "format": 1,
            "created_at": datetime.datetime.now(datetime.timezone.utc).isoformat(),
            "files": {p.as_posix(): _file_hash(stage / p) for p in paths},
            "state": captured,
        }
        (stage / "manifest.json").write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")
    logger.info("snapshot complete path=%s databases=%d", destination, len(paths))


def restore(snapshot_dir, destination):
    manifest = json.loads((snapshot_dir / "manifest.json").read_text(encoding="utf-8"))
    paths = {Path(p) for p in manifest["files"]}
    if manifest["format"] != 1 or set(_database_paths(snapshot_dir)) != paths:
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
