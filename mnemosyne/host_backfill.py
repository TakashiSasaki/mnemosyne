"""Generate missing working-memory embeddings for one ID or a bounded pass."""

import argparse
from contextlib import closing, contextmanager
import json
import logging
import os
from pathlib import Path
import sqlite3

import numpy as np

from .core import beam, embeddings


logger = logging.getLogger(__name__)
DEFAULT_LIMIT = 5
_ACTIVE = """w.superseded_by IS NULL
    AND (w.valid_until IS NULL OR julianday(w.valid_until) > julianday('now'))"""


class _Busy(Exception):
    """A snapshot or another pass is already in progress."""


class _Changed(ValueError):
    """The selected memory disappeared, expired or changed."""


class _GenerationError(RuntimeError):
    pass


class _ModelMismatch(ValueError):
    pass


@contextmanager
def _lock(path, *, shared):
    if path is None:
        yield
        return
    import fcntl

    with os.fdopen(os.open(path, os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW, 0o600), "r+") as f:
        try:
            mode = fcntl.LOCK_SH if shared else fcntl.LOCK_EX
            fcntl.flock(f, mode | fcntl.LOCK_NB)
        except BlockingIOError:
            raise _Busy("maintenance lock busy") from None
        yield f


def _current_row(conn, memory_id):
    return conn.execute(f"""
        SELECT w.rowid, w.content, e.memory_id AS indexed
        FROM working_memory w LEFT JOIN memory_embeddings e ON e.memory_id = w.id
        WHERE w.id = ? AND {_ACTIVE}
    """, (memory_id,)).fetchone()


def _already_indexed(conn, row):
    vec_exists = conn.execute("SELECT 1 FROM vec_working WHERE rowid = ?", (row["rowid"],)).fetchone() is not None
    if row["indexed"] is not None and not vec_exists:
        raise ValueError("fallback vector exists without its vec_working mirror; use the native vec_working repair")
    return row["indexed"] is not None and vec_exists


def backfill(path, memory_id, *, apply=False, lock_path=None):
    # Share the bridge's lock during local work only. A slow API must not
    # hold up the snapshot service or keep a SQLite writer transaction open.
    with _lock(lock_path, shared=True):
        if not path.is_file():
            raise FileNotFoundError(path)
        original = path.stat()
        conn = beam._get_connection(path)
        if not beam._wm_vec_available(conn):
            raise ValueError("the working-memory vector index is unavailable")
        row = _current_row(conn, memory_id)
        if row is None:
            raise _Changed("active working-memory ID not found")
        if _already_indexed(conn, row):
            return "already_indexed"
        if not apply:
            return "missing"
        if beam._vec_table_dim_strict(conn, "vec_working") != embeddings.EMBEDDING_DIM:
            raise ValueError("working-memory embedding dimension mismatch")

    try:
        vectors = embeddings.embed([row["content"]])
        if vectors is None or vectors.shape != (1, embeddings.EMBEDDING_DIM):
            raise ValueError("expected one embedding of the configured dimension")
        norm = np.linalg.norm(vectors[0])
        if not np.isfinite(norm) or norm == 0:
            raise ValueError("invalid embedding norm")
    except Exception as exc:
        raise _GenerationError(f"embedding generation failed ({type(exc).__name__})") from exc

    with _lock(lock_path, shared=True):
        if not os.path.samestat(original, path.stat()):
            raise RuntimeError("database replaced during embedding generation")
        try:
            with beam._guarded_transaction(conn):
                conn.execute("BEGIN IMMEDIATE")
                current = _current_row(conn, memory_id)
                if current is None or (current["rowid"], current["content"]) != (row["rowid"], row["content"]):
                    raise _Changed("record changed during embedding generation")
                if _already_indexed(conn, current):
                    return "already_indexed"
                beam._store_working_embedding(conn, memory_id, vectors[0], commit_vec=False, strict_vec=True)
                if not _already_indexed(conn, _current_row(conn, memory_id)):
                    raise ValueError("embedding was not recorded in both indexes")
        except _Changed:
            raise
        except Exception as exc:
            raise RuntimeError(f"embedding index write failed ({type(exc).__name__})") from exc
        beam._invalidate_query_cache_for_conn(conn, "host_backfill")
    return "indexed"


def _candidates(path, after, limit, *, check_model=False):
    # No table creation, schema upgrade or embedding call during discovery.
    # A missing vec_working mirror alone is handled by Core's native repair.
    with closing(sqlite3.connect(path.resolve().as_uri() + "?mode=ro", uri=True)) as conn:
        rows = conn.execute(f"""
            SELECT w.rowid, w.id FROM working_memory w
            WHERE {_ACTIVE} AND w.id IS NOT NULL
              AND NOT EXISTS (SELECT 1 FROM memory_embeddings e WHERE e.memory_id = w.id)
              AND typeof(w.content) = 'text' AND w.content <> ''
            ORDER BY (w.rowid <= ?), w.rowid LIMIT ?
        """, (after, limit)).fetchall()
        if rows and check_model and conn.execute(f"""
            SELECT 1 FROM working_memory w JOIN memory_embeddings e ON e.memory_id = w.id
            WHERE {_ACTIVE} AND e.model IS NOT NULL AND e.model <> ? LIMIT 1
        """, (embeddings._DEFAULT_MODEL,)).fetchone():
            raise _ModelMismatch("working-memory embedding model mismatch")
        return rows


def _resume_after(cursor):
    # A truncated hint must never prevent future repairs.
    try:
        rowid = int(cursor.read(21) or 0)
    except ValueError:
        return 0
    return rowid if -(2**63) <= rowid < 2**63 else 0


def backfill_missing(path, *, limit=DEFAULT_LIMIT, apply=False, state_dir=None, lock_path=None):
    """Process at most one page, rotating past failures on the next invocation.

    The database is the work list. A cursor is only a fairness hint, never a
    record of successful work. A scan wraps around if older rows need repair.
    """
    if limit <= 0:
        raise ValueError("limit must be positive")
    result = dict(status="dry_run", selected=0, indexed=0, skipped=0)
    if not apply:
        result["selected"] = len(_candidates(path, 0, limit))
        return result
    if state_dir is None or lock_path is None:
        raise ValueError("a state directory and maintenance lock are required")
    if embeddings._is_disabled():
        return dict(result, status="disabled")
    state_dir.mkdir(mode=0o700, parents=True, exist_ok=True)
    try:
        with _lock(state_dir / "cursor", shared=False) as cursor:
            with _lock(lock_path, shared=True):
                rows = _candidates(path, _resume_after(cursor), limit, check_model=True)
            result["selected"] = len(rows)
            for rowid, mid in rows:
                # Advance before the RPC so a provider timeout or a single
                # rejected document cannot monopolize every future pass.
                cursor.seek(0)
                cursor.write(str(rowid))
                cursor.truncate()
                cursor.flush()
                try:
                    status = backfill(path, mid, apply=True, lock_path=lock_path)
                except _Changed:
                    result["skipped"] += 1
                    continue
                except _GenerationError:
                    return dict(result, status="failed", error="generation")
                except (RuntimeError, ValueError, sqlite3.Error):
                    return dict(result, status="failed", error="index")
                result["indexed" if status == "indexed" else "skipped"] += 1
    except _Busy:
        return dict(result, status="busy")
    except _ModelMismatch:
        return dict(result, status="failed", error="model_mismatch")
    return dict(result, status="complete")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--db", type=Path, required=True)
    target = parser.add_mutually_exclusive_group(required=True)
    target.add_argument("--memory-id")
    target.add_argument("--missing", action="store_true", help="scan active rows without a stored embedding")
    parser.add_argument("--limit", type=int, help="maximum attempts per pass (default: 5)")
    parser.add_argument("--state-dir", type=Path, help="private per-store cursor directory")
    parser.add_argument("--lock", type=Path, help="bridge and snapshot maintenance lock")
    parser.add_argument("--apply", action="store_true", help="write embeddings (default: inspect only)")
    args = parser.parse_args()
    logging.basicConfig(level=logging.INFO, format="%(levelname)s %(message)s")
    if args.missing:
        if args.apply and (args.state_dir is None or args.lock is None):
            parser.error("--missing --apply requires --state-dir and --lock")
        if args.limit is not None and args.limit <= 0:
            parser.error("--limit must be positive")
        try:
            result = backfill_missing(
                args.db, apply=args.apply, limit=args.limit or DEFAULT_LIMIT,
                state_dir=args.state_dir, lock_path=args.lock,
            )
        except Exception as exc:
            logger.error("embedding backfill failed (%s)", type(exc).__name__)
            return 1
        failed = result["status"] == "failed"
        logger.log(logging.ERROR if failed else logging.INFO, "embedding backfill %s", json.dumps(result))
        return int(failed)
    if args.limit is not None or args.state_dir is not None:
        parser.error("--limit and --state-dir require --missing")
    try:
        status = backfill(args.db, args.memory_id, apply=args.apply, lock_path=args.lock)
    except Exception as exc:
        logger.error("embedding backfill memory_id=%s failed: %s", args.memory_id, exc)
        return 1
    logger.info("embedding backfill memory_id=%s status=%s", args.memory_id, status)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
