"""Private, opt-in MCP contract between the host backend and its Go bridge."""

import logging
import math
import os
import sqlite3
import unicodedata
from contextlib import closing

from mnemosyne.paths import default_data_dir

logger = logging.getLogger(__name__)
GET = "mnemosyne_host_shared_get"
REMEMBER = "mnemosyne_host_shared_remember"
_KINDS = ("meta", "preference", "correction", "identity")
_VERACITY = ("stated", "inferred", "tool", "imported", "unknown")
_KEY = {"type": "string", "minLength": 1, "maxLength": 200}
_STRING = {"type": "string"}
_BOOLEAN = {"type": "boolean"}
_GET_FIELDS = {"key": _KEY, "include_history": _BOOLEAN, "include_content": _BOOLEAN}
_WRITE_FIELDS = {
    "key": _KEY, "content": _STRING, "body": _STRING,
    "kind": {"type": "string", "enum": list(_KINDS)},
    "importance": {"type": "number", "minimum": 0, "maximum": 1},
    "veracity": {"type": "string", "enum": list(_VERACITY)},
    "metadata": {"type": "object"}, "author": _STRING, "updated_by": _STRING,
}
_OPTIONAL = {"expected_version": {"type": "integer", "minimum": 0}, "expected_memory_id": _STRING}


def enabled():
    return os.environ.get("MNEMOSYNE_CORE_SHARED_KEYS") == "1"


def definitions():
    """Do not advertise key support if the offline initialization was skipped."""
    from mnemosyne.host_shared import verify_revision_schema

    db = (default_data_dir() / "mnemosyne.db").resolve()
    try:
        with closing(sqlite3.connect(db.as_uri() + "?mode=ro", uri=True)) as conn:
            verify_revision_schema(conn)
    except (sqlite3.Error, ValueError) as exc:
        raise sqlite3.OperationalError(
            "Invalid shared revision database. Check the data path and verify the "
            "offline migration with mnemosyne.host_migrate_keys before enabling shared keys."
        ) from exc
    return [
        {"name": name, "description": description,
         "input_schema": {"type": "object", "additionalProperties": False,
                          "properties": dict(fields, **optional), "required": list(fields)}}
        for name, description, fields, optional in (
            (GET, "Read a verified default-bank shared revision.", _GET_FIELDS, {}),
            (REMEMBER, "Atomically publish a default-bank shared revision.", _WRITE_FIELDS, _OPTIONAL),
        )
    ]


def _valid(args, write):
    # The low-level server may dispatch calls without SDK schema validation.
    fields = _WRITE_FIELDS if write else _GET_FIELDS
    if not isinstance(args, dict) or not fields.keys() <= args.keys():
        return False
    if args.keys() - fields.keys() - (_OPTIONAL.keys() if write else set()):
        return False
    key = args["key"]
    if (not isinstance(key, str) or not 1 <= len(key) <= 200 or key.strip() != key
            or any(unicodedata.category(c) == "Cc" for c in key)):
        return False
    if not write:
        return type(args["include_history"]) is bool and type(args["include_content"]) is bool
    if any(not isinstance(args[f], str) for f in ("content", "body", "author", "updated_by")):
        return False
    kind = args["kind"]
    body = args["body"]
    importance = args["importance"]
    expected = args.get("expected_version", 0)
    if (kind not in _KINDS or args["veracity"] not in _VERACITY or not body.strip()
            or not isinstance(args["metadata"], dict)
            or type(importance) not in (float, int) or not 0 <= importance <= 1
            or not math.isfinite(importance) or type(expected) is not int or expected < 0
            or not isinstance(args.get("expected_memory_id", ""), str)):
        return False
    prefixed = any(body.lower().startswith(f"surface {k}:") for k in (*_KINDS, "fact"))
    return args["content"] == (body if prefixed else f"Surface {kind}: {body}")


def call(name, args, create):
    from mnemosyne.host_shared import shared_get, shared_remember

    write = name == REMEMBER
    if not _valid(args, write):
        return {"status": "error", "ok": False, "error_code": "INVALID_ARGUMENT",
                "error": "Invalid shared revision arguments"}
    try:
        mem = create(bank="default")
        return (shared_remember if write else shared_get)(mem, args)
    except Exception as exc:
        logger.error("Shared revision operation failed (%s)", type(exc).__name__)
        return {"status": "error", "ok": False, "error": "Shared revision operation failed",
                "error_code": "SHARED_STORE_ERROR" if write else "SHARED_READ_FAILED"}
