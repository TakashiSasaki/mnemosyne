"""Host-side CanonicalStore operations kept outside core/canonical.py.

Isolates pagination, category enumeration, atomic slot move/rename, and
scope-safe diagnostics in a standalone module so upstream merges touching
``mnemosyne/core/canonical.py`` and ``mnemosyne/diagnose.py`` stay minimal.

No schema changes and no new ``MNEMOSYNE_*`` environment variables are
introduced by this module.
"""

from __future__ import annotations

import os
import sqlite3
from typing import Any, Dict, List, Optional

from mnemosyne.core.canonical import CanonicalStore, _now


class CanonicalError(ValueError):
    """Base error for canonical store operations with a stable error_code."""

    error_code: str = "INVALID_ARGUMENT"

    def __init__(self, message: str, *, error_code: Optional[str] = None):
        super().__init__(message)
        if error_code is not None:
            self.error_code = error_code


class SlotNotFoundError(CanonicalError):
    """Raised when the requested current canonical slot does not exist."""

    error_code = "SLOT_NOT_FOUND"


class SlotConflictError(CanonicalError):
    """Raised when a move target slot already has a live value and overwrite=False."""

    error_code = "SLOT_CONFLICT"


MAX_CANONICAL_QUERY_TOKENS = 64


def escape_like(text: str) -> str:
    """Escape SQLite LIKE metacharacters using backslash as the escape char."""
    return (
        text.replace("\\", "\\\\")
        .replace("%", "\\%")
        .replace("_", "\\_")
    )


def canonical_owner_info() -> Dict[str, str]:
    """Return the resolved MCP canonical owner_id and where it came from."""
    raw = (os.environ.get("MNEMOSYNE_DEFAULT_OWNER") or "").strip()
    if raw:
        return {"owner_id": raw, "owner_source": "env:MNEMOSYNE_DEFAULT_OWNER"}
    return {"owner_id": "default", "owner_source": "default"}


def _validate_paging(
    limit: Optional[int],
    offset: int,
    *,
    default_limit: Optional[int] = None,
) -> tuple[Optional[int], int]:
    """Validate and normalize (limit, offset) paging parameters."""
    try:
        norm_offset = int(offset)
    except (TypeError, ValueError) as exc:
        raise CanonicalError("offset must be a non-negative integer") from exc
    if norm_offset < 0:
        raise CanonicalError("offset must be a non-negative integer")

    if limit is None:
        return default_limit, norm_offset
    try:
        norm_limit = int(limit)
    except (TypeError, ValueError) as exc:
        raise CanonicalError("limit must be a positive integer") from exc
    if norm_limit < 1:
        raise CanonicalError("limit must be a positive integer")
    return norm_limit, norm_offset


def _page_envelope(
    rows: List[Dict[str, Any]],
    total_count: int,
    limit: Optional[int],
    offset: int,
) -> Dict[str, Any]:
    """Build a consistent pagination envelope for list/search/history responses."""
    returned = len(rows)
    has_more = (offset + returned) < total_count
    next_offset = (offset + returned) if has_more else None
    return {
        "results": rows,
        "results_count": returned,
        "total_count": total_count,
        "offset": offset,
        "limit": limit,
        "has_more": has_more,
        "next_offset": next_offset,
    }


def list_canonical_page(
    store: CanonicalStore,
    owner_id: str,
    *,
    category: Optional[str] = None,
    limit: Optional[int] = None,
    offset: int = 0,
) -> Dict[str, Any]:
    """List current canonical rows for ``owner_id`` with exact total and paging."""
    norm_limit, norm_offset = _validate_paging(limit, offset, default_limit=None)
    where = "owner_id = ? AND valid_until IS NULL"
    params: List[Any] = [owner_id]
    if category:
        where += " AND category = ?"
        params.append(category)
        order_by = "name"
    else:
        order_by = "category, name"

    total_count = int(
        store.conn.execute(
            f"SELECT COUNT(*) FROM canonical_facts WHERE {where}",
            tuple(params),
        ).fetchone()[0]
    )

    sql = f"SELECT * FROM canonical_facts WHERE {where} ORDER BY {order_by}"
    query_params = list(params)
    if norm_limit is not None:
        sql += " LIMIT ? OFFSET ?"
        query_params.extend([norm_limit, norm_offset])
    elif norm_offset > 0:
        sql += " LIMIT -1 OFFSET ?"
        query_params.append(norm_offset)

    rows = [dict(r) for r in store.conn.execute(sql, tuple(query_params)).fetchall()]
    return _page_envelope(rows, total_count, norm_limit, norm_offset)


def search_canonical_page(
    store: CanonicalStore,
    owner_id: str,
    query: str,
    *,
    category: Optional[str] = None,
    limit: Optional[int] = 10,
    offset: int = 0,
) -> Dict[str, Any]:
    """Whitespace-separated multi-term AND substring search with LIKE escaping and paging."""
    norm_limit, norm_offset = _validate_paging(limit, offset, default_limit=10)
    stripped = (query or "").strip()
    if not stripped:
        return _page_envelope([], 0, norm_limit, norm_offset)

    tokens = list(dict.fromkeys(stripped.split()))
    if len(tokens) > MAX_CANONICAL_QUERY_TOKENS:
        tokens = [stripped]

    where = "owner_id = ? AND valid_until IS NULL"
    params: List[Any] = [owner_id]
    for token in tokens:
        like = f"%{escape_like(token)}%"
        where += (
            " AND (body LIKE ? ESCAPE '\\' COLLATE NOCASE "
            "      OR name LIKE ? ESCAPE '\\' COLLATE NOCASE "
            "      OR category LIKE ? ESCAPE '\\' COLLATE NOCASE)"
        )
        params.extend([like, like, like])
    if category:
        where += " AND category = ?"
        params.append(category)

    total_count = int(
        store.conn.execute(
            f"SELECT COUNT(*) FROM canonical_facts WHERE {where}",
            tuple(params),
        ).fetchone()[0]
    )

    sql = f"SELECT * FROM canonical_facts WHERE {where} ORDER BY category, name"
    query_params = list(params)
    if norm_limit is not None:
        sql += " LIMIT ? OFFSET ?"
        query_params.extend([norm_limit, norm_offset])
    elif norm_offset > 0:
        sql += " LIMIT -1 OFFSET ?"
        query_params.append(norm_offset)

    rows = [dict(r) for r in store.conn.execute(sql, tuple(query_params)).fetchall()]
    return _page_envelope(rows, total_count, norm_limit, norm_offset)


def history_canonical_page(
    store: CanonicalStore,
    owner_id: str,
    category: str,
    name: str,
    *,
    limit: Optional[int] = None,
    offset: int = 0,
) -> Dict[str, Any]:
    """Return version history (newest first) for a slot with exact total and paging."""
    norm_limit, norm_offset = _validate_paging(limit, offset, default_limit=None)
    where = "owner_id = ? AND category = ? AND name = ?"
    params: List[Any] = [owner_id, category, name]

    total_count = int(
        store.conn.execute(
            f"SELECT COUNT(*) FROM canonical_facts WHERE {where}",
            tuple(params),
        ).fetchone()[0]
    )

    sql = f"SELECT * FROM canonical_facts WHERE {where} ORDER BY version DESC"
    query_params = list(params)
    if norm_limit is not None:
        sql += " LIMIT ? OFFSET ?"
        query_params.extend([norm_limit, norm_offset])
    elif norm_offset > 0:
        sql += " LIMIT -1 OFFSET ?"
        query_params.append(norm_offset)

    rows = [dict(r) for r in store.conn.execute(sql, tuple(query_params)).fetchall()]
    return _page_envelope(rows, total_count, norm_limit, norm_offset)


def list_canonical_categories(
    store: CanonicalStore,
    owner_id: str,
    *,
    include_retired: bool = False,
) -> List[Dict[str, Any]]:
    """Enumerate distinct categories for ``owner_id`` with slot counts.

    Uses the existing ``idx_canonical_owner_category`` index. When
    ``include_retired`` is False (default), only categories with at least one
    current (``valid_until IS NULL``) row are returned, while still reporting
    their ``retired_count`` and ``total_count``.
    """
    having = "" if include_retired else "HAVING current_count > 0 "
    rows = store.conn.execute(
        "SELECT category, "
        "       SUM(CASE WHEN valid_until IS NULL THEN 1 ELSE 0 END) AS current_count, "
        "       SUM(CASE WHEN valid_until IS NOT NULL THEN 1 ELSE 0 END) AS retired_count, "
        "       COUNT(*) AS total_count "
        "FROM canonical_facts "
        "WHERE owner_id = ? "
        "GROUP BY category "
        f"{having}"
        "ORDER BY category",
        (owner_id,),
    ).fetchall()
    return [
        {
            "category": r["category"],
            "current_count": int(r["current_count"]),
            "retired_count": int(r["retired_count"]),
            "total_count": int(r["total_count"]),
        }
        for r in rows
    ]


def move_canonical(
    store: CanonicalStore,
    owner_id: str,
    from_category: str,
    from_name: str,
    to_category: str,
    to_name: str,
    *,
    overwrite: bool = False,
    preserve_history: bool = True,
) -> Dict[str, Any]:
    """Atomically move or rename a canonical slot within one transaction.

    - Raises ``SlotNotFoundError`` if the source slot has no current row.
    - If ``(from_category, from_name) == (to_category, to_name)`` and the slot
      exists, returns ``status="unchanged"`` without modifying the database.
    - Raises ``SlotConflictError`` (and rolls back) if the target slot already
      has a current row and ``overwrite`` is False.
    - When ``overwrite=True`` and the target has a current row, the target's
      current row is retired (``valid_until = now``) rather than deleted.
    - When ``preserve_history=True`` (default), all rows of the source slot
      (current + retired) are moved to ``(to_category, to_name)`` with their
      versions shifted above any pre-existing target history ``MAX(version)``,
      preserving monotonic ``ORDER BY version DESC`` ordering without breaking
      history continuity.
    - When ``preserve_history=False``, the source current row is retired and a
      new current row is inserted at the target slot copying its body and
      provenance fields.
    """
    owner_id = (owner_id or "").strip()
    from_category = (from_category or "").strip()
    from_name = (from_name or "").strip()
    to_category = (to_category or "").strip()
    to_name = (to_name or "").strip()
    if not (owner_id and from_category and from_name and to_category and to_name):
        raise CanonicalError(
            "owner_id, from_category, from_name, to_category, and to_name are required"
        )

    cursor = store.conn.cursor()
    owns_transaction = not store.conn.in_transaction
    savepoint = None
    if owns_transaction:
        cursor.execute("BEGIN IMMEDIATE")
    else:
        savepoint = (
            store.conn._next_savepoint_name("move_canonical")
            if hasattr(store.conn, "_next_savepoint_name")
            else "mnemosyne_move_canonical"
        )
        cursor.execute(f"SAVEPOINT {savepoint}")

    try:
        source_current = cursor.execute(
            "SELECT * FROM canonical_facts "
            "WHERE owner_id = ? AND category = ? AND name = ? "
            "AND valid_until IS NULL",
            (owner_id, from_category, from_name),
        ).fetchone()
        if source_current is None:
            raise SlotNotFoundError(
                f"canonical slot not found: ({from_category}, {from_name})"
            )

        if from_category == to_category and from_name == to_name:
            if owns_transaction:
                store.conn.commit()
            else:
                cursor.execute(f"RELEASE SAVEPOINT {savepoint}")
            return {
                "status": "unchanged",
                "owner_id": owner_id,
                "from_category": from_category,
                "from_name": from_name,
                "to_category": to_category,
                "to_name": to_name,
                "version": int(source_current["version"]),
                "moved_rows": 0,
                "overwritten": False,
                "preserve_history": bool(preserve_history),
                "result": dict(source_current),
                "store": "canonical",
            }

        target_current = cursor.execute(
            "SELECT * FROM canonical_facts "
            "WHERE owner_id = ? AND category = ? AND name = ? "
            "AND valid_until IS NULL",
            (owner_id, to_category, to_name),
        ).fetchone()

        overwritten = False
        now = _now()
        if target_current is not None:
            if not overwrite:
                raise SlotConflictError(
                    f"target canonical slot already exists: ({to_category}, {to_name})"
                )
            cursor.execute(
                "UPDATE canonical_facts SET valid_until = ? WHERE id = ?",
                (now, target_current["id"]),
            )
            overwritten = True

        target_max_ver = cursor.execute(
            "SELECT MAX(version) FROM canonical_facts "
            "WHERE owner_id = ? AND category = ? AND name = ?",
            (owner_id, to_category, to_name),
        ).fetchone()[0]
        base_ver = int(target_max_ver or 0)

        if preserve_history:
            cursor.execute(
                "UPDATE canonical_facts "
                "SET category = ?, name = ?, version = version + ? "
                "WHERE owner_id = ? AND category = ? AND name = ?",
                (to_category, to_name, base_ver, owner_id, from_category, from_name),
            )
            moved_rows = int(cursor.rowcount)
            new_row = cursor.execute(
                "SELECT * FROM canonical_facts WHERE id = ?",
                (source_current["id"],),
            ).fetchone()
        else:
            cursor.execute(
                "UPDATE canonical_facts SET valid_until = ? WHERE id = ?",
                (now, source_current["id"]),
            )
            new_ver = base_ver + 1
            cursor.execute(
                """
                INSERT INTO canonical_facts
                    (owner_id, category, name, body, source, confidence,
                     version, valid_from, valid_until, writer_id, writer_home)
                VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?)
                """,
                (
                    owner_id,
                    to_category,
                    to_name,
                    source_current["body"],
                    source_current["source"],
                    source_current["confidence"],
                    new_ver,
                    now,
                    source_current["writer_id"] if "writer_id" in source_current.keys() else "",
                    source_current["writer_home"] if "writer_home" in source_current.keys() else "",
                ),
            )
            moved_rows = 1
            new_row = cursor.execute(
                "SELECT * FROM canonical_facts WHERE id = ?",
                (cursor.lastrowid,),
            ).fetchone()

        if owns_transaction:
            store.conn.commit()
        else:
            cursor.execute(f"RELEASE SAVEPOINT {savepoint}")
    except Exception:
        if owns_transaction:
            store.conn.rollback()
        else:
            cursor.execute(f"ROLLBACK TO SAVEPOINT {savepoint}")
            cursor.execute(f"RELEASE SAVEPOINT {savepoint}")
        raise

    return {
        "status": "moved",
        "owner_id": owner_id,
        "from_category": from_category,
        "from_name": from_name,
        "to_category": to_category,
        "to_name": to_name,
        "version": int(new_row["version"]),
        "moved_rows": moved_rows,
        "overwritten": overwritten,
        "preserve_history": bool(preserve_history),
        "result": dict(new_row),
        "store": "canonical",
    }


def canonical_scope_summary(
    store: CanonicalStore,
    owner_id: str,
    *,
    owner_source: Optional[str] = None,
) -> Dict[str, Any]:
    """Return PII-safe canonical counts scoped strictly to ``owner_id``."""
    info = canonical_owner_info()
    source = owner_source if owner_source is not None else (
        info["owner_source"] if info["owner_id"] == owner_id else "resolved"
    )
    row = store.conn.execute(
        "SELECT "
        "  SUM(CASE WHEN valid_until IS NULL THEN 1 ELSE 0 END) AS current_slots, "
        "  SUM(CASE WHEN valid_until IS NOT NULL THEN 1 ELSE 0 END) AS retired_rows, "
        "  COUNT(DISTINCT CASE WHEN valid_until IS NULL THEN category END) AS categories_count, "
        "  COUNT(DISTINCT category) AS categories_total_count "
        "FROM canonical_facts WHERE owner_id = ?",
        (owner_id,),
    ).fetchone()
    return {
        "owner_id": owner_id,
        "owner_source": source,
        "current_slots": int(row["current_slots"] or 0),
        "retired_rows": int(row["retired_rows"] or 0),
        "categories_count": int(row["categories_count"] or 0),
        "categories_total_count": int(row["categories_total_count"] or 0),
    }


def handle_recall_canonical_request(
    store: CanonicalStore,
    owner_id: str,
    bank: str,
    arguments: Dict[str, Any],
) -> Dict[str, Any]:
    """Dispatch ``mnemosyne_recall_canonical`` with paging, categories, and bank echo."""
    category = (arguments.get("category") or "").strip()
    name = (arguments.get("name") or "").strip()
    query = (arguments.get("query") or "").strip()
    include_history = bool(arguments.get("include_history", False))
    list_categories = bool(arguments.get("list_categories", False))
    include_retired = bool(arguments.get("include_retired", False))
    raw_limit = arguments.get("limit")
    raw_offset = arguments.get("offset", 0)

    if list_categories:
        categories = list_canonical_categories(
            store, owner_id, include_retired=include_retired
        )
        return {
            "mode": "categories",
            "owner_id": owner_id,
            "bank": bank,
            "include_retired": include_retired,
            "categories_count": len(categories),
            "categories": categories,
            "store": "canonical",
        }

    try:
        if query:
            page = search_canonical_page(
                store,
                owner_id,
                query,
                category=category or None,
                limit=raw_limit,
                offset=raw_offset,
            )
            return {
                "mode": "search",
                "owner_id": owner_id,
                "bank": bank,
                "query": query,
                "category": category or None,
                **page,
                "store": "canonical",
            }
        if category and name:
            if include_history:
                page = history_canonical_page(
                    store,
                    owner_id,
                    category,
                    name,
                    limit=raw_limit,
                    offset=raw_offset,
                )
                return {
                    "mode": "history",
                    "owner_id": owner_id,
                    "bank": bank,
                    "category": category,
                    "name": name,
                    **page,
                    "store": "canonical",
                }
            row = store.recall(owner_id, category, name)
            result: Dict[str, Any] = {
                "mode": "recall",
                "owner_id": owner_id,
                "bank": bank,
                "category": category,
                "name": name,
                "found": row is not None,
                "result": row,
                "store": "canonical",
            }
            if row is None:
                # Preserve existing cross-owner diagnostic hint behavior.
                try:
                    conn = store.conn if hasattr(store, "conn") else None
                    if conn is not None:
                        alt = conn.execute(
                            "SELECT owner_id FROM canonical_facts "
                            "WHERE category=? AND name=? AND valid_until IS NULL LIMIT 1",
                            (category, name),
                        ).fetchone()
                        if alt:
                            result["hint"] = (
                                f"Row exists under owner_id '{alt[0]}' but you queried "
                                f"with '{owner_id}'. Set MNEMOSYNE_DEFAULT_OWNER={alt[0]} "
                                f"or check your profile/provider config."
                            )
                except Exception:
                    pass
            return result

        page = list_canonical_page(
            store,
            owner_id,
            category=category or None,
            limit=raw_limit,
            offset=raw_offset,
        )
        return {
            "mode": "list",
            "owner_id": owner_id,
            "bank": bank,
            "category": category or None,
            **page,
            "store": "canonical",
        }
    except CanonicalError as exc:
        return {
            "error": str(exc),
            "error_code": exc.error_code,
            "owner_id": owner_id,
            "bank": bank,
            "store": "canonical",
        }
