"""Generate a missing working-memory embedding for one existing ID."""

import argparse
import logging
from pathlib import Path

from .core import beam
from .core import embeddings


logger = logging.getLogger(__name__)


def _current_row(conn, memory_id):
    return conn.execute("""
        SELECT w.rowid, w.content, e.memory_id AS indexed
        FROM working_memory w LEFT JOIN memory_embeddings e ON e.memory_id = w.id
        WHERE w.id = ? AND w.superseded_by IS NULL
            AND (w.valid_until IS NULL OR julianday(w.valid_until) > julianday('now'))
    """, (memory_id,)).fetchone()


def _already_indexed(conn, row):
    vec_exists = conn.execute("SELECT 1 FROM vec_working WHERE rowid = ?", (row["rowid"],)).fetchone() is not None
    if row["indexed"] is not None and not vec_exists:
        raise ValueError("fallback vector exists without its vec_working mirror; use the native vec_working repair")
    return row["indexed"] is not None and vec_exists


def backfill(path, memory_id, *, apply=False):
    if not path.is_file():
        raise FileNotFoundError(path)
    conn = beam._get_connection(path)
    if not beam._wm_vec_available(conn):
        raise ValueError("the working-memory vector index is unavailable")
    row = _current_row(conn, memory_id)
    if row is None:
        raise ValueError("active working-memory ID not found")
    if _already_indexed(conn, row):
        return "already_indexed"
    if not apply:
        return "missing"

    try:
        vectors = embeddings.embed([row["content"]])
        if vectors is None or vectors.shape != (1, embeddings.EMBEDDING_DIM):
            raise ValueError("expected one embedding of the configured dimension")
    except Exception as exc:
        raise RuntimeError(f"embedding generation failed ({type(exc).__name__})") from exc

    try:
        with beam._guarded_transaction(conn):
            conn.execute("BEGIN IMMEDIATE")
            current = _current_row(conn, memory_id)
            if current is None or (current["rowid"], current["content"]) != (row["rowid"], row["content"]):
                raise ValueError("record changed during embedding generation")
            if _already_indexed(conn, current):
                return "already_indexed"
            beam._store_working_embedding(conn, memory_id, vectors[0], commit_vec=False, strict_vec=True)
            if not _already_indexed(conn, _current_row(conn, memory_id)):
                raise ValueError("embedding was not recorded in both indexes")
    except Exception as exc:
        raise RuntimeError(f"embedding index write failed ({type(exc).__name__})") from exc
    beam._invalidate_query_cache_for_conn(conn, "host_backfill")
    return "indexed"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--db", type=Path, required=True)
    parser.add_argument("--memory-id", required=True)
    parser.add_argument("--apply", action="store_true", help="write the embedding (default: inspect only)")
    args = parser.parse_args()
    logging.basicConfig(level=logging.INFO, format="%(levelname)s %(message)s")
    try:
        status = backfill(args.db, args.memory_id, apply=args.apply)
    except Exception as exc:
        logger.error("embedding backfill memory_id=%s failed: %s", args.memory_id, exc)
        return 1
    logger.info("embedding backfill memory_id=%s status=%s", args.memory_id, status)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
