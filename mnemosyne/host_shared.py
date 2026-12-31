"""Versioned shared notes in the default bank's SQLite transaction.

Only the offline migration creates this schema. A missing table must not be
mistaken for an empty set of keys. The first fourteen columns retain the Go
bridge's immutable history, including the original IDs before bank migration.
Only current_memory_id identifies the live row in the default bank.
"""

from datetime import datetime, timezone
import json
import re
import sqlite3


def ensure_schema(conn: sqlite3.Connection) -> None:
    """Run DDL in the migration's transaction without importing the backend."""
    conn.execute("""
        CREATE TABLE IF NOT EXISTS shared_revisions (
            key TEXT NOT NULL,
            version INTEGER NOT NULL CHECK(version > 0),
            memory_id TEXT NOT NULL,
            kind TEXT NOT NULL,
            content TEXT NOT NULL,
            body TEXT NOT NULL,
            importance REAL NOT NULL,
            veracity TEXT NOT NULL,
            metadata_json TEXT NOT NULL,
            written_by TEXT NOT NULL DEFAULT '',
            created_at TEXT NOT NULL,
            superseded_at TEXT,
            superseded_by_version INTEGER,
            superseded_by_memory_id TEXT,
            current_memory_id TEXT,
            owned_memory_id INTEGER CHECK(owned_memory_id IN (0, 1)),
            slot_author TEXT,
            updated_by TEXT,
            slot_created_at TEXT,
            PRIMARY KEY (key, version),
            CHECK(superseded_at IS NOT NULL OR
                  (current_memory_id IS NOT NULL AND current_memory_id <> ''
                   AND owned_memory_id IS NOT NULL))
        )
    """)
    conn.execute("""
        CREATE UNIQUE INDEX IF NOT EXISTS shared_revisions_current
        ON shared_revisions(key) WHERE superseded_at IS NULL
    """)
    conn.execute("""
        CREATE INDEX IF NOT EXISTS shared_revisions_live_id
        ON shared_revisions(current_memory_id) WHERE superseded_at IS NULL
    """)


def _now() -> str:
    return datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def _installed(conn: sqlite3.Connection) -> bool:
    return conn.execute(
        "SELECT 1 FROM main.sqlite_master WHERE type='table' AND name='shared_revisions'"
    ).fetchone() is not None


def is_current_memory(conn: sqlite3.Connection, memory_id: str) -> bool:
    """Ordinary writes also run on banks without the optional shared schema."""
    return _installed(conn) and conn.execute(
        "SELECT 1 FROM shared_revisions WHERE current_memory_id=? AND superseded_at IS NULL",
        (memory_id,),
    ).fetchone() is not None


def retire_deleted(conn: sqlite3.Connection, memory_id: str) -> None:
    """Close every matching key within an explicit deletion's transaction."""
    if not _installed(conn):
        return
    conn.execute("""
        UPDATE shared_revisions SET superseded_at=?, current_memory_id=NULL
        WHERE current_memory_id=? AND superseded_at IS NULL
          AND NOT EXISTS (SELECT 1 FROM working_memory WHERE id=?)
          AND NOT EXISTS (SELECT 1 FROM episodic_memory WHERE id=?)
    """, (_now(), memory_id, memory_id, memory_id))


def _transaction(mem, *, write=False):
    from mnemosyne.core.beam import _BeamConnection, _deferred_commits

    # Raw connections cannot defer the commits made by remember and forget.
    if (mem.bank != "default" or mem.conn is not mem.beam.conn
            or not isinstance(mem.conn, _BeamConnection)):
        raise ValueError("shared revisions require the default BEAM connection")
    return _deferred_commits(mem.conn, immediate=write)


def _resolve(mem, key):
    slot = mem.conn.execute(
        "SELECT * FROM shared_revisions WHERE key=? AND superseded_at IS NULL", (key,)
    ).fetchone()
    if slot is None:
        return None, None, "key_not_registered"
    # Respect BEAM's visibility rules and working-before-episodic lookup.
    live = mem.get(slot["current_memory_id"])
    if live is None:
        return slot, None, "upstream_not_found"
    if live["id"] != slot["current_memory_id"]:
        return slot, None, "id_mismatch"
    if live["content"] != slot["content"]:
        return slot, None, "content_mismatch"
    return slot, live, None


def _metadata(live):
    raw = live.get("metadata")
    if isinstance(raw, str):
        try:
            raw = json.loads(raw)
        except (ValueError, RecursionError):
            return None
    return raw if isinstance(raw, dict) else None


_PREFIX = re.compile(r"^\s*(?:surface (meta|preference|correction|identity|fact):\s*)?", re.I)


def _split(content):
    match = _PREFIX.match(content)
    return (match[1] or "meta").lower(), match[0], content[match.end():]


_DEFAULT = {"store": "default", "bank": "default", "unified_to_default": True}


def _format_memory(slot, live, include_content):
    memory = dict(live)
    kind, prefix, body = _split(live["content"])
    metadata = _metadata(live)
    if metadata is not None:
        memory["metadata_parsed"] = metadata
        if not isinstance(memory["metadata"], str):
            memory["metadata"] = json.dumps(metadata)
    elif not isinstance(memory.get("metadata"), str) or not memory["metadata"].strip():
        memory["metadata"] = "{}"
    metadata = metadata or {}
    override = metadata.get("surface_kind")
    if isinstance(override, str) and override.strip():
        kind = override.strip()
    veracity = memory.get("veracity")
    override = metadata.get("surface_veracity")
    if veracity in ("", None, "unknown") and isinstance(override, str) and override:
        veracity = override
    if memory.get("importance") is None:
        memory["importance"] = slot["importance"]
    memory.update(
        **_DEFAULT,
        key=slot["key"], version=slot["version"], kind=kind,
        prefix=prefix, body=body, active=True, truncated=False,
        content_length=len(live["content"]),
        veracity=veracity or slot["veracity"] or "unknown",
        source=memory.get("source") or "surface_manual",
        created_at=memory.get("created_at") or slot["slot_created_at"],
        timestamp=memory.get("timestamp") or slot["created_at"],
        scope=memory.get("scope") or "global",
        memory_store=memory.get("memory_store") or "working",
    )
    for field, column in (("written_by", "slot_author"), ("updated_by", "updated_by")):
        value = slot[column] or metadata.get(field)
        if isinstance(value, str) and value:
            memory[field] = value
    if not include_content:
        del memory["content"]
    return memory


def _history(conn, key, include_content):
    rows = conn.execute(
        "SELECT * FROM shared_revisions WHERE key=? ORDER BY version DESC", (key,)
    )
    for row in rows:
        entry = {name: row[name] for name in (
            "key", "version", "memory_id", "kind", "importance", "veracity", "written_by",
            "created_at", "superseded_at", "superseded_by_version", "superseded_by_memory_id",
        ) if row[name] is not None}
        entry["active"] = row["superseded_at"] is None
        if (not entry["active"] and row["superseded_by_version"] is None
                and row["superseded_by_memory_id"] is None):
            # A forget is distinct from a replacement. Never expose this
            # snapshot's body or metadata, even after key re-creation.
            entry["forgotten"] = True
        else:
            _, entry["prefix"], entry["body"] = _split(row["content"])
            entry["metadata"] = row["metadata_json"]
            if include_content:
                entry["content"] = row["content"]
        yield entry


def _conflict(key, slot, reason, *, write, field=None, expected=None):
    response = {
        "key": key, "status": "conflict", "ok": False,
        "current_memory_id": slot["current_memory_id"] if slot else None,
        "current_version": slot["version"] if slot else 0,
        "tool": "mnemosyne_shared_remember" if write else "mnemosyne_shared_get",
    }
    if write:
        response["stored"] = False
    else:
        response.update(_DEFAULT)
    if field:
        response.update(error_code="VERSION_CONFLICT", field=field,
                        error=f"{field} does not match the current shared revision")
        response[field] = expected
        if slot and not reason:
            response.update(current_content=slot["content"], current_body=slot["body"],
                            current_kind=slot["kind"])
            if slot["updated_by"]:
                response["current_updated_by"] = slot["updated_by"]
    else:
        response.update(error_code="STALE_SLOT_CONFLICT", found=False,
                        error="shared revision does not match the default bank")
    if slot and reason:
        response["reason"] = reason
    return response


def shared_get(mem, args: dict) -> dict:
    """Read key, live memory and requested history from one SQLite snapshot."""
    key = args["key"]
    with _transaction(mem):
        slot, live, reason = _resolve(mem, key)
        result = {**_DEFAULT, "key": key, "ok": True}
        if live is None:
            if reason not in ("key_not_registered", "upstream_not_found"):
                return _conflict(key, slot, reason, write=False)
            result.update(status="not_found", found=False, reason=reason)
            if slot:
                result.update(current_version=slot["version"],
                              current_memory_id=slot["current_memory_id"])
            return result
        include_content = args["include_content"]
        result.update(status="ok", found=True, version=slot["version"],
                      memory_id=slot["current_memory_id"],
                      memory=_format_memory(slot, live, include_content))
        if args["include_history"]:
            result["history"] = list(_history(mem.conn, key, include_content))
        return result


def shared_remember(mem, args: dict) -> dict:
    """Publish a revision and retire the previous owned row as one write."""
    key = args["key"]
    conn = mem.conn
    with _transaction(mem, write=True):
        slot, live, reason = _resolve(mem, key)
        version = slot["version"] if slot else 0
        previous = slot["current_memory_id"] if slot else ""
        for field, actual in (("expected_version", version), ("expected_memory_id", previous)):
            if field in args and args[field] != actual:
                return _conflict(key, slot, reason, write=True, field=field, expected=args[field])
        if slot and not live:
            return _conflict(key, slot, reason, write=True)
        response = {"status": "stored", "bank": "default", "key": key}
        if slot and (slot["content"], slot["kind"]) == (args["content"], args["kind"]):
            return dict(response, revision_status="unchanged", memory_id=previous, version=version)

        # MAX also counts forgotten revisions. expected_version=0 means that
        # there is no current entry, even when the next version exceeds 1.
        latest = conn.execute(
            "SELECT COALESCE(MAX(version),0) FROM shared_revisions WHERE key=?", (key,)
        ).fetchone()[0]
        if slot and version != latest:
            raise sqlite3.IntegrityError("current revision is older than its history")
        next_version = latest + 1
        author = (slot and slot["slot_author"]) or args["author"]
        editor = args["updated_by"] or args["author"]
        metadata = dict(args["metadata"], shared_key=key, shared_version=next_version)
        if author:
            metadata["written_by"] = author
        if slot and editor:
            metadata["updated_by"] = editor
        encoded = json.dumps(metadata, allow_nan=False, ensure_ascii=False,
                             sort_keys=True, separators=(",", ":"))
        mid = mem.remember(
            args["content"], source="surface_manual", scope="global",
            importance=args["importance"], veracity=args["veracity"], metadata=metadata,
            dedupe=False, _pin_on_insert=True,
        )
        if mid is None:
            return {"status": "filtered", "bank": "default"}
        # Never publish an unsanitized snapshot or a dangling ID.
        saved = mem.get(mid)
        if not saved or saved["content"] != args["content"]:
            raise ValueError("shared memory content was not stored verbatim")

        now = _now()
        if slot:
            retired = conn.execute("""
                UPDATE shared_revisions
                SET superseded_at=?, superseded_by_version=?, superseded_by_memory_id=?,
                    current_memory_id=NULL
                WHERE key=? AND version=? AND superseded_at IS NULL
            """, (now, next_version, mid, key, version))
            if retired.rowcount != 1:
                raise sqlite3.IntegrityError("failed to close previous shared revision")
            response.update(previous_version=version, previous_memory_id=previous)
        added = conn.execute("""
            INSERT INTO shared_revisions (
                key, version, memory_id, kind, content, body, importance, veracity,
                metadata_json, written_by, created_at, current_memory_id,
                owned_memory_id, slot_author, updated_by, slot_created_at
            ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)
        """, (key, next_version, mid, args["kind"], args["content"], args["body"],
              args["importance"], args["veracity"], encoded,
              editor or author, now, mid, author, editor, slot["slot_created_at"] if slot else now))
        if added.rowcount != 1:
            raise sqlite3.IntegrityError("failed to insert shared revision")

        if (slot and slot["owned_memory_id"] and previous != mid
                and (_metadata(live) or {}).get("shared_key") == key
                and not is_current_memory(conn, previous)):
            if not mem.forget(previous):
                raise sqlite3.IntegrityError("failed to retire previous shared memory")
        return dict(response, revision_status="updated" if slot else "created",
                    memory_id=mid, version=next_version)
