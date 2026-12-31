#!/usr/bin/env python3
"""Compare a trusted v2 snapshot with a quiescent store, without printing memory contents."""

import argparse
from itertools import zip_longest
import json
from pathlib import Path
import sqlite3
import sys

from mnemosyne import host_snapshot as snapshots


def require(ok, message):
    if not ok:
        raise ValueError(message)


def quote(name):
    return '"' + name.replace('"', '""') + '"'


def tables(db):
    # Include all physical tables, even FTS/vec shadow tables and sqlite_sequence.
    return {
        name: without_rowid
        for _, name, kind, _, without_rowid, _ in db.execute("PRAGMA main.table_list")
        if name != "sqlite_schema" and kind != "virtual"
    }


def columns(db, table):
    return [row[1] for row in db.execute(f"PRAGMA main.table_xinfo({quote(table)})")]


def rows(db, table, fields, without_rowid):
    selected = ", ".join(map(quote, fields))
    if without_rowid:
        order = selected
    else:
        names = {name.lower() for name in fields}
        order = next((n for n in ("rowid", "oid", "_rowid_") if n not in names), None)
        require(order, "No unambiguous row ID")
        selected = f"{order}, {selected}"
    return db.execute(f"SELECT {selected} FROM main.{quote(table)} ORDER BY {order}")


def compare_table(before, after, table, without_rowid):
    fields = columns(before, table)
    current = columns(after, table)
    # A previously unopened bank may still lack this nullable 4.2.5 column.
    if table == "consolidated_facts" and current == fields + ["source_mentions_json"]:
        require(
            not after.execute(
                "SELECT 1 FROM consolidated_facts WHERE source_mentions_json IS NOT NULL LIMIT 1"
            ).fetchone(),
            "Unexpected source mentions",
        )
    else:
        require(fields == current, f"Columns differ in {table}")
    a = rows(before, table, fields, without_rowid)
    b = rows(after, table, fields, without_rowid)
    for previous, actual in zip_longest(a, b):
        require(
            previous == actual
            and tuple(map(type, previous)) == tuple(map(type, actual)),
            f"Row data or storage types differ in {table}",
        )


def compare_snapshot(source, candidate):
    require(sqlite3.sqlite_version_info >= (3, 37), "SQLite 3.37 or later required")
    require(source != candidate, "Use distinct directories")
    manifest = json.loads((source / "manifest.json").read_text(encoding="utf-8"))
    require(manifest["format"] == 2, "Expected a v2 snapshot with embedded keys")
    paths = snapshots._database_paths(source, version=2)
    require(
        set(manifest["files"]) == {str(p) for p in paths}, "Snapshot file list differs"
    )
    require(
        paths == snapshots._database_paths(candidate, version=2), "Bank list differs"
    )
    for root in (source, candidate):
        require(
            {p.relative_to(root) for p in root.rglob("*.db")} == set(paths),
            "Unrecognized database",
        )
    count = 0
    for rel in paths:
        require(
            not (source / rel).samefile(candidate / rel),
            "Snapshot and target share a file",
        )
        require(
            snapshots._file_hash(source / rel) == manifest["files"][str(rel)],
            "Snapshot checksum differs",
        )
        with (
            snapshots._open(source / rel, "ro") as a,
            snapshots._open(candidate / rel, "ro") as b,
        ):
            for db in (a, b):
                db.execute("PRAGMA query_only=ON")
                db.execute("BEGIN")
                snapshots._check_integrity(db, rel)
            physical = tables(a)
            require(
                physical and physical == tables(b), f"Physical tables differ in {rel}"
            )
            for table, without_rowid in physical.items():
                compare_table(a, b, table, without_rowid)
                count += 1
    state = snapshots._state(candidate, paths)
    require(state == manifest["state"], "Memory counts or revision digest differ")
    diagnostics = snapshots._shared_key_diagnostics(candidate)
    require(diagnostics == manifest["shared_key_diagnostics"], "Key diagnostics differ")
    require(
        diagnostics["current_slots"] == diagnostics["target_default_only"],
        "Unresolved key target",
    )
    with snapshots._open(candidate / snapshots.MEMORY, "ro") as db:
        # Match the MCP lookup order. A visible working row wins over an episode.
        mismatch = db.execute("""
            SELECT 1 FROM shared_revisions r
            LEFT JOIN working_memory w ON w.id=r.current_memory_id
                AND (w.session_id='mcp_default' OR w.scope='global')
            LEFT JOIN episodic_memory e ON w.id IS NULL AND e.id=r.current_memory_id
                AND (e.session_id='mcp_default' OR e.scope='global')
            WHERE r.superseded_at IS NULL
              AND (CASE WHEN w.id IS NOT NULL THEN w.content ELSE e.content END) IS NOT r.content
            LIMIT 1
        """).fetchone()
        require(not mismatch, "Current key body or visibility differs")
    return dict(
        databases=len(paths),
        physical_tables=count,
        active_keys=diagnostics["current_slots"],
        revisions=state[str(snapshots.MEMORY)]["shared_revisions"]["count"],
    )


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("snapshot", type=Path)
    parser.add_argument("candidate", type=Path)
    args = parser.parse_args()
    try:
        print(
            json.dumps(
                compare_snapshot(args.snapshot.resolve(), args.candidate.resolve())
            )
        )
    except (KeyError, OSError, ValueError, sqlite3.Error) as exc:
        print(f"Verification failed. {exc}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
