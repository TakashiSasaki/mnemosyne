import json
import sqlite3
from contextlib import closing

import pytest

from mnemosyne import host_migrate_keys as migration
from mnemosyne import host_shared_mcp as api
from mnemosyne import host_snapshot as snapshots
from mnemosyne import mcp_tools


def legacy(tmp_path, *, changed=False, working=("本文", "mcp_default", "session"), episodic=None):
    data = tmp_path / "data"
    for rel in (snapshots.MEMORY, snapshots.SHARED, "banks/demo/mnemosyne.db"):
        path = data / rel
        path.parent.mkdir(parents=True, exist_ok=True)
        with closing(sqlite3.connect(path)) as db, db:
            for table, row in (("working_memory", working), ("episodic_memory", episodic)):
                db.execute(f"CREATE TABLE {table}(id TEXT PRIMARY KEY,content TEXT,session_id TEXT,scope TEXT)")
                if rel == snapshots.MEMORY and row is not None:
                    db.execute(f"INSERT INTO {table} VALUES('live',?,?,?)", row)
    with closing(sqlite3.connect(data / snapshots.KEYS)) as db, db:
        db.executescript("""
            CREATE TABLE shared_key_slots(
                key TEXT PRIMARY KEY, current_memory_id TEXT, version INTEGER, kind TEXT,
                content TEXT, body TEXT, importance REAL, veracity TEXT, metadata_json TEXT,
                owned_memory_id INTEGER, written_by TEXT, updated_by TEXT, created_at TEXT, updated_at TEXT
            );
            CREATE TABLE shared_key_history(
                key TEXT, version INTEGER, memory_id TEXT, kind TEXT, content TEXT, body TEXT,
                importance REAL, veracity TEXT, metadata_json TEXT, written_by TEXT, created_at TEXT,
                superseded_at TEXT, superseded_by_version INTEGER, superseded_by_memory_id TEXT,
                PRIMARY KEY(key,version)
            );
            INSERT INTO shared_key_slots VALUES
                ('k','live',2,'meta','本文','本文',0.75,'stated','{}',1,'creator','editor','a','b');
            INSERT INTO shared_key_history VALUES
                ('k',1,'sf_old','meta','old','old',0.75,'stated','{}','creator','a','b',2,'sf_new'),
                ('k',2,'sf_new','meta','本文','本文',0.75,'stated','{}','editor','b',NULL,NULL,NULL),
                ('forgot',1,'gone','meta','text','text',0.5,'tool','{}','third','c','d',NULL,NULL);
        """)
        if changed:
            db.execute("UPDATE shared_key_slots SET content='diverged'")
    source = tmp_path / "v1"
    snapshots.snapshot(data, source, tmp_path / "lock", 5)
    return source


def test_migration_preserves_all_fields_and_v2_restores(tmp_path):
    source = legacy(tmp_path)
    manifest = json.loads((source / "manifest.json").read_bytes())
    new = tmp_path / "new"
    stats = migration.migrate(source, new)
    assert stats == {"current": 1, "revisions": 3, "changed_ids": 1, "missing_or_changed_targets": 0}
    assert (source / snapshots.KEYS).is_file() and not (new / snapshots.KEYS).exists()
    assert (new / "banks/demo/mnemosyne.db").is_file()
    with pytest.raises(FileExistsError):
        migration.migrate(source, new)
    snapshots.snapshot(new, tmp_path / "v2", tmp_path / "lock", 5)
    snapshots.restore(tmp_path / "v2", tmp_path / "restored")
    assert migration.verify(tmp_path / "restored", manifest) == stats
    with closing(sqlite3.connect(new / snapshots.MEMORY)) as db, db:
        db.execute("UPDATE shared_revisions SET written_by='other' WHERE key='forgot'")
    with pytest.raises(ValueError, match=r"fields differ \(shared_key_history\)"):
        migration.verify(new, manifest)


@pytest.mark.parametrize(("working", "episodic", "mismatches"), [
    (("changed", "mcp_default", "session"), ("本文", "other", "global"), 1),
    (("本文", "other", "global"), ("changed", "mcp_default", "session"), 0),
    (("本文", "other", "session"), None, 1),
    (None, ("本文", "other", "session"), 1),
    (("changed", "other", "session"), ("本文", "mcp_default", "session"), 0),
    (None, ("本文", "other", "global"), 0),
    (None, None, 1),
])
def test_migration_verifies_visible_working_before_episodic(tmp_path, working, episodic, mismatches):
    source = legacy(tmp_path, working=working, episodic=episodic)
    # Historic format-1 snapshots may predate the diagnostics field.
    manifest_path = source / "manifest.json"
    manifest = json.loads(manifest_path.read_bytes())
    del manifest["shared_key_diagnostics"]
    manifest_path.write_text(json.dumps(manifest), encoding="utf-8")
    stats = migration.migrate(source, tmp_path / "new")
    assert stats["missing_or_changed_targets"] == mismatches


def test_inconsistent_v1_aborts_without_publication(tmp_path):
    source = legacy(tmp_path, changed=True)
    with pytest.raises(ValueError, match=r"losslessly \(shared_key_slots\)$") as exc:
        migration.migrate(source, tmp_path / "new")
    assert "diverged" not in str(exc.value) and "本文" not in str(exc.value)
    assert not (tmp_path / "new").exists()
    snapshots.restore(source, tmp_path / "original")
    with pytest.raises(FileExistsError):
        migration.init_empty(tmp_path / "original")


def test_opt_in_and_all_deletion_routes(tmp_path, monkeypatch):
    data = tmp_path / "new"
    monkeypatch.setenv("MNEMOSYNE_DATA_DIR", str(data))
    monkeypatch.delenv("MNEMOSYNE_CORE_SHARED_KEYS", raising=False)
    get = {"key": "k", "include_history": True, "include_content": True}
    call = mcp_tools.handle_tool_call
    assert not any(t["name"] == api.GET for t in mcp_tools.get_tool_definitions())
    with pytest.raises(ValueError, match="Unknown tool"):
        call(api.GET, get)
    monkeypatch.setenv("MNEMOSYNE_CORE_SHARED_KEYS", "1")
    with pytest.raises(sqlite3.Error):
        mcp_tools.get_tool_definitions()
    migration.init_empty(data)
    with pytest.raises(FileExistsError):
        migration.init_empty(data)
    assert {api.GET, api.REMEMBER} <= {t["name"] for t in mcp_tools.get_tool_definitions()}
    assert call(api.GET, {**get, "bank": "other"})["error_code"] == "INVALID_ARGUMENT"
    args = {
        "key": "k", "body": "A sample for testing a shared note.",
        "content": "Surface meta: A sample for testing a shared note.",
        "kind": "meta", "importance": 0.7, "veracity": "stated",
        "author": "one", "updated_by": "", "metadata": {}, "expected_version": 0,
    }
    for invalid in ({"content": "mismatch"}, {"key": " "}, {"expected_version": True},
                    {"importance": float("nan")}, {"bank": "other"}, {"metadata": []}):
        assert call(api.REMEMBER, {**args, **invalid})["error_code"] == "INVALID_ARGUMENT"
    for version, action in enumerate(("validate", "batch", "forget"), start=1):
        result = call(api.REMEMBER, args)
        assert result["version"] == version
        mid = result["memory_id"]
        hist = call(api.GET, get)["history"]
        assert len(hist) == version
        for row in hist[1:]:
            assert row["forgotten"] and not {"body", "metadata", "content"}.intersection(row)
        if action == "validate":
            response = call("mnemosyne_validate", {"action": "delete", "memory_id": mid})
            assert response["status"] == "validation_delete"
        elif action == "batch":
            op = {"action": "forget", "memory_id": mid}
            assert call("mnemosyne_batch", {"operations": [op]})["status"] == "ok"
        else:
            assert call("mnemosyne_forget", {"memory_id": mid})["status"] == "deleted"
        assert call(api.GET, get)["reason"] == "key_not_registered"
    assert not (data / snapshots.KEYS).exists()


def test_backend_error_is_sanitized():
    def failed(**kwargs):
        raise RuntimeError("should not surface")
    result = api.call(api.GET, {"key": "k", "include_history": True, "include_content": True}, failed)
    assert result["error_code"] == "SHARED_READ_FAILED"
    assert "should not surface" not in repr(result)


def test_invalid_current_constraint_prevents_advertising_keys(tmp_path, monkeypatch):
    data = tmp_path / "legacy-converted"
    migration.migrate(legacy(tmp_path), data)
    monkeypatch.setenv("MNEMOSYNE_DATA_DIR", str(data))
    assert len(api.definitions()) == 2
    with closing(sqlite3.connect(data / snapshots.MEMORY)) as db, db:
        db.execute("DROP INDEX shared_revisions_current")
        db.execute("CREATE UNIQUE INDEX wrong ON shared_revisions(key) WHERE version=1")
    with pytest.raises(sqlite3.OperationalError, match="host_migrate_keys"):
        api.definitions()
