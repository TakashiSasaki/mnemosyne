# Internal `mnemosyne.local/fullGetV1` MCP Extension

This document describes an optional, fork-specific v1 protocol extension between the Go MCP bridge and this Python core fork (`fix/v4.0.0-kg-extraction-transactions`). It is not part of the public MCP tool schema and is never forwarded from external callers.

## Purpose

When the bridge expands up to 10 results ranked by `mnemosyne_recall_full`, 10 separate `mnemosyne_get` HTTP requests repeat `_create_instance` initialization on every call. With `mnemosyne.local/fullGetV1`, a single `mnemosyne_get` request for the first memory ID can look up up to 9 additional IDs on the same `Mnemosyne` instance within that request.

## Request Format

The extension applies only to `mnemosyne_get` and leaves `params.arguments` and `handle_tool_call` schemas unchanged. The bridge passes extra IDs in MCP JSON-RPC `params._meta["mnemosyne.local/fullGetV1"]` rather than `params.arguments`.

- `arguments["memory_id"]` must be a nonempty string of at most 256 characters.
- `params._meta["mnemosyne.local/fullGetV1"]` must be a JSON array of 1 to 9 unique nonempty strings, each at most 256 characters, excluding the primary ID.

If the metadata field is missing, malformed, out of bounds, or attached to any other tool or invalid primary ID, the server ignores the extension and runs ordinary `mnemosyne_get`.

## Response Format

The primary result in `content` is always returned unchanged as `{"status": "ok", "memory": ...}` or `{"status": "not_found", "memory_id": ...}`.

When at least one extra entry is produced, `result._meta["mnemosyne.local/fullGetV1"]` contains an array in the exact request order.

- A found record is serialized as `{"id": "<exact id>", "status": "ok", "content": "<string>"}`, including `"metadata"` with `_serialize` JSON types (such as `null`) when `"metadata"` is present on the record. No other record fields are included.
- A missing record is serialized as `{"id": "<exact id>", "status": "not_found"}`.

If a raw extra record is not a dictionary, lacks an exact matching string `"id"`, has non-string `"content"`, raises an exception during lookup or serialization, or exceeds the byte budget, the server stops at that entry and returns only the valid prefix (or omits `result._meta` if the prefix is empty). Per-entry errors are never exposed, and the primary result is unaffected. Unreturned IDs fall back to ordinary `mnemosyne_get` calls from the bridge.

## Size Limits and Isolation

Extra serialized entries are capped at 2 MiB, checked against both UTF-8 and ASCII-escaped JSON encodings including envelope overhead. If the primary serialized response already exceeds 2 MiB, extra lookups are skipped.

Primary and extra lookups share the single `_create_instance` instance bound to the resolved `bank`, `author_id`, `author_type`, `channel_id`, and `session_id` through `mem.get(id)`. There is no cross-bank access, bulk SQL, shared cache, background thread, write or retry, or logging of IDs or `_meta`. Unpatched cores ignore `params._meta["mnemosyne.local/fullGetV1"]`, and legacy bridges do not send it.
