"""Default-bank shared revisions, with real BEAM transactions and synthetic notes."""

from concurrent.futures import ThreadPoolExecutor
from contextlib import closing
import json
import sqlite3
import threading

import pytest

from mnemosyne import host_shared as shared
from mnemosyne.core import beam
from mnemosyne.core.memory import Mnemosyne


@pytest.fixture
def mem(tmp_path, monkeypatch):
    monkeypatch.setattr(beam._embeddings, "available", lambda: False)
    instance = Mnemosyne(session_id="mcp_default", db_path=tmp_path / "mnemosyne.db")
    shared.ensure_schema(instance.conn)
    return instance


def _put(mem, text="original note", key="test:key", **kwargs):
    args = {
        "key": key, "kind": "meta", "body": text, "content": f"Surface meta: {text}",
        "importance": 0.8, "veracity": "stated", "metadata": {}, "author": "first",
        "updated_by": "", **kwargs,
    }
    return shared.shared_remember(mem, args)


def _get(mem, key="test:key", history=True, content=False):
    return shared.shared_get(mem, {"key": key, "include_history": history, "include_content": content})


def test_schema_is_offline_only_and_transactional(mem):
    conn = mem.conn
    conn.execute("DROP TABLE shared_revisions")
    conn.execute("BEGIN IMMEDIATE")
    shared.ensure_schema(conn)
    shared.ensure_schema(conn)
    conn.rollback()
    for op in (_get, _put):
        with pytest.raises(sqlite3.OperationalError, match="no such table"):
            op(mem)
    assert conn.execute("SELECT COUNT(*) FROM working_memory").fetchone()[0] == 0
    ordinary = mem.remember("ordinary unkeyed text")
    assert mem.remember("ordinary unkeyed text") == ordinary
    assert mem.forget(ordinary)


def test_json_export_discloses_omitted_history(mem, tmp_path):
    _put(mem)
    _put(mem, "revised text")
    output = tmp_path / "portable.json"
    mem.export_to_file(str(output))
    data = json.loads(output.read_text(encoding="utf-8"))
    assert "shared_revisions" not in data
    completeness = data["mnemosyne_export"]["completeness"]
    assert not completeness["complete"]
    entry = next(item for item in completeness["omitted_surfaces"]
                 if item["table"] == "shared_revisions")
    assert entry["row_count"] == 2 and "coordinated snapshot" in entry["rebuild_guidance"]


def test_only_one_live_version_per_key_even_for_direct_sql(mem):
    _put(mem)
    _put(mem, "replacement")
    with pytest.raises(sqlite3.IntegrityError, match="UNIQUE"), mem.conn:
        mem.conn.execute("""
            UPDATE shared_revisions SET superseded_at=NULL, current_memory_id=memory_id
            WHERE key='test:key' AND version=1
        """)
    assert _get(mem)["version"] == 2
    # A partially repaired import might have a current version below the
    # maximum. Publishing version 4 with predecessor 2 would break CAS.
    with mem.conn:
        mem.conn.execute("UPDATE shared_revisions SET version=3 WHERE version=1")
    with pytest.raises(sqlite3.IntegrityError, match="older than its history"):
        _put(mem, "cannot publish")
    assert _get(mem)["version"] == 2


def test_read_key_and_history_use_one_snapshot(mem, monkeypatch):
    if mem.conn.execute("PRAGMA journal_mode").fetchone()[0] != "wal":
        pytest.skip("simultaneous reader and writer need WAL")
    _put(mem)
    original_get = mem.get

    def change_during_read(mid):
        live = original_get(mid)
        with closing(sqlite3.connect(mem.db_path)) as other, other:
            other.execute("UPDATE shared_revisions SET written_by='later'")
        return live

    with monkeypatch.context() as patched:
        patched.setattr(mem, "get", change_during_read)
        assert _get(mem)["history"][0]["written_by"] == "first"
    assert _get(mem)["history"][0]["written_by"] == "later"


def test_create_update_unchanged_pin_and_history(mem, monkeypatch):
    # A pin after remember() would be too late at this limit.
    monkeypatch.setattr(beam, "WORKING_MEMORY_MAX_ITEMS", 0)
    first = _put(mem, metadata={"shared_key": "forged", "shared_version": 17})
    mid = first["memory_id"]
    assert first["revision_status"] == "created" and first["version"] == 1
    assert mem.conn.execute("SELECT pinned FROM working_memory WHERE id=?", (mid,)).fetchone()[0] == 1
    assert _put(mem, author="other", importance=0.5) == dict(first, revision_status="unchanged")
    assert _get(mem)["memory"]["metadata_parsed"] == {
        "shared_key": "test:key", "shared_version": 1, "written_by": "first",
    }
    second = _put(mem, "新しいメモ 🍵", expected_memory_id=mid, expected_version=1,
                  author="other", updated_by="editor")
    assert second["revision_status"] == "updated" and second["version"] == 2
    assert second["previous_version"] == 1 and second["previous_memory_id"] == mid
    assert second["memory_id"] != mid and mem.get(mid) is None
    assert mem.conn.execute("SELECT 1 FROM memories WHERE id=?", (mid,)).fetchone() is None
    response = _get(mem)
    assert response["memory"]["written_by"] == "first"
    assert response["memory"]["updated_by"] == "editor"
    assert [r["version"] for r in response["history"]] == [2, 1]
    assert [r["active"] for r in response["history"]] == [True, False]
    assert response["history"][1]["superseded_by_version"] == 2
    assert response["history"][1]["superseded_by_memory_id"] == second["memory_id"]
    assert response["history"][0]["written_by"] == "editor"
    assert "content" not in response["memory"]
    assert all("content" not in entry for entry in response["history"])
    full = _get(mem, content=True)
    for entry in [full["memory"], *full["history"]]:
        assert entry["prefix"] + entry["body"] == entry["content"]
    assert full["memory"]["content_length"] == len("Surface meta: 新しいメモ 🍵")
    assert "history" not in _get(mem, history=False)


def test_dedup_does_not_mix_keys_or_an_ordinary_copy(mem):
    a = _put(mem)["memory_id"]
    b = _put(mem, key="test:two")["memory_id"]
    text = "Surface meta: original note"
    ordinary = mem.remember(text, metadata={"shared_key": "test:key"})
    assert mem.remember(text) == ordinary
    assert len({a, b, ordinary}) == 3
    _put(mem, "replacement")
    assert mem.get(a) is None
    assert mem.get(b)["content"] == mem.get(ordinary)["content"] == text
    assert _get(mem, "test:two")["memory_id"] == b
    c = _put(mem, key="test:three")["memory_id"]
    assert c not in {a, b, ordinary}


def test_history_keeps_pre_migration_id_and_distinct_current_id(mem):
    mid = _put(mem)["memory_id"]
    mem.conn.execute("UPDATE shared_revisions SET memory_id='old_surface_id'")
    mem.conn.commit()
    response = _get(mem)
    assert response["memory_id"] == response["memory"]["id"] == mid
    assert response["history"][0]["memory_id"] == "old_surface_id"
    _put(mem, "after migration", expected_memory_id=mid)
    assert mem.get(mid) is None
    assert _get(mem)["history"][1]["memory_id"] == "old_surface_id"


@pytest.mark.parametrize("protection", ["metadata", "borrowed", "another_key"])
def test_destructive_retirement_requires_exclusive_verified_ownership(mem, protection):
    mid = _put(mem)["memory_id"]
    if protection == "metadata":
        mem.conn.execute("UPDATE working_memory SET metadata_json='{}'")
    elif protection == "borrowed":
        mem.conn.execute("UPDATE shared_revisions SET owned_memory_id=0")
    else:
        _put(mem, key="test:alias")
        mem.conn.execute("UPDATE shared_revisions SET current_memory_id=? WHERE key='test:alias'", (mid,))
    mem.conn.commit()
    assert _put(mem, "changed note")["revision_status"] == "updated"
    assert mem.get(mid)["content"] == "Surface meta: original note"


def test_reject_stale_writes_before_dedup_and_hide_missing_or_changed_data(mem):
    assert _put(mem, expected_version=1)["current_version"] == 0
    mid = _put(mem, expected_version=0)["memory_id"]
    for field, value in (("expected_version", 0), ("expected_memory_id", "other")):
        conflict = _put(mem, **{field: value})
        assert conflict["error_code"] == "VERSION_CONFLICT"
        assert conflict["field"] == field and conflict[field] == value
        assert conflict["current_body"] == "original note"
    assert mem.update(mid, content="diverged text")
    for missing in (False, True):
        if missing:
            # Simulate out-of-band loss, distinct from an authorized forget.
            mem.conn.execute("DELETE FROM working_memory WHERE id=?", (mid,))
            mem.conn.commit()
        read = _get(mem, content=True)
        write = _put(mem)
        conflict = _put(mem, expected_version=7)
        for result in (read, write, conflict):
            assert "original note" not in json.dumps(result) and "diverged text" not in json.dumps(result)
            assert result["reason"] == ("upstream_not_found" if missing else "content_mismatch")
            assert result["current_memory_id"] == mid and result["current_version"] == 1
            assert "history" not in result
        assert write["error_code"] == "STALE_SLOT_CONFLICT"
        assert conflict["error_code"] == "VERSION_CONFLICT"
        if missing:
            assert read["status"] == "not_found"
        else:
            assert read["error_code"] == "STALE_SLOT_CONFLICT"


def test_forget_and_recreate_hide_forgotten_revision_even_in_full_history(mem):
    mid = _put(mem, metadata={"note": "old metadata"})["memory_id"]
    assert mem.invalidate(mid)
    assert _get(mem)["found"]
    mem.conn.execute("BEGIN IMMEDIATE")
    assert mem.forget(mid)
    assert _get(mem)["reason"] == "key_not_registered"
    mem.conn.rollback()
    assert _get(mem)["found"]
    assert mem.forget(mid)
    assert "history" not in _get(mem)
    replacement = _put(mem, "recreated text", expected_version=0)
    assert replacement["revision_status"] == "created" and replacement["version"] == 2
    response = _get(mem, content=True)
    old = response["history"][1]
    assert old["forgotten"] and not old["active"]
    assert not ({"content", "body", "prefix", "metadata"} & old.keys())
    assert "old metadata" not in json.dumps(response) and "original note" not in json.dumps(response)


def test_forget_retains_binding_when_another_parent_survives(mem):
    mid = _put(mem)["memory_id"]
    mem.conn.execute("""
        INSERT INTO episodic_memory (id, content, session_id)
        SELECT id, content, session_id FROM working_memory WHERE id=?
    """, (mid,))
    mem.conn.commit()
    assert mem.forget(mid)
    assert _get(mem)["memory"]["memory_store"] == "episodic"
    assert mem.forget(mid)
    assert _get(mem)["reason"] == "key_not_registered"


def test_forget_rolls_back_if_retirement_fails(mem):
    mid = _put(mem)["memory_id"]
    mem.conn.execute("""
        CREATE TRIGGER fail_retire BEFORE UPDATE ON shared_revisions
        BEGIN SELECT RAISE(ABORT, 'synthetic failure'); END
    """)
    with pytest.raises(sqlite3.IntegrityError, match="synthetic failure"):
        mem.forget(mid)
    assert _get(mem)["memory_id"] == mid
    assert mem.conn.execute("SELECT 1 FROM memories WHERE id=?", (mid,)).fetchone()


@pytest.mark.parametrize("fail_at", ["insert", "delete", "filter"])
def test_interruption_rolls_back_memory_and_history(mem, monkeypatch, fail_at):
    mid = _put(mem)["memory_id"]
    if fail_at == "filter":
        monkeypatch.setattr(mem, "remember", lambda *args, **kwargs: None)
        assert _put(mem, "filtered")["status"] == "filtered"
    else:
        operation = "INSERT ON shared_revisions" if fail_at == "insert" else "DELETE ON working_memory"
        mem.conn.execute(f"""
            CREATE TRIGGER fail_write BEFORE {operation}
            BEGIN SELECT RAISE(ABORT, 'synthetic failure'); END
        """)
        with pytest.raises(sqlite3.IntegrityError, match="synthetic failure"):
            _put(mem, "unpublished note")
    assert not mem.conn.in_transaction
    assert _get(mem)["memory_id"] == mid
    for table in ("working_memory", "memories", "shared_revisions"):
        assert mem.conn.execute(f"SELECT count(*) FROM {table}").fetchone()[0] == 1


def test_compare_and_swap_serializes_two_writers(mem):
    mid = _put(mem)["memory_id"]
    barrier = threading.Barrier(2, timeout=15)

    def compete(body):
        writer = Mnemosyne(session_id="mcp_default", db_path=mem.db_path)
        try:
            barrier.wait()
            return _put(writer, body, expected_version=1, expected_memory_id=mid)
        finally:
            writer.conn.close()

    with ThreadPoolExecutor(max_workers=2) as pool:
        results = list(pool.map(compete, ["concurrent A", "concurrent B"]))
    assert sorted(r["status"] for r in results) == ["conflict", "stored"]
    assert _get(mem)["version"] == 2
    assert len(_get(mem)["history"]) == 2
    assert mem.conn.execute("SELECT count(*) FROM working_memory").fetchone()[0] == 1


@pytest.mark.parametrize("failures", [0, 1, 2])
def test_embedding_never_retries_under_writer_lock(mem, monkeypatch, failures):
    import numpy as np

    calls = []
    locks = []

    def embed(texts):
        calls.append(texts)
        with closing(sqlite3.connect(mem.db_path, timeout=0)) as other:
            other.execute("BEGIN IMMEDIATE")
            locks.append(mem.conn.in_transaction)
        if len(calls) <= failures:
            raise RuntimeError("simulated failure")
        return np.ones((1, beam._embeddings.EMBEDDING_DIM), dtype=np.float32)

    monkeypatch.setattr(beam._embeddings, "available", lambda: True)
    monkeypatch.setattr(beam._embeddings, "embed", embed)
    mid = _put(mem)["memory_id"]
    assert _put(mem)["revision_status"] == "unchanged"
    assert _put(mem, "late", expected_version=0)["error_code"] == "VERSION_CONFLICT"
    attempts = min(failures + 1, 2)
    assert calls == [["Surface meta: original note"]] * attempts
    assert locks == [False] * attempts
    row = mem.conn.execute("SELECT model FROM memory_embeddings WHERE memory_id=?", (mid,)).fetchone()
    if failures < 2:
        assert row[0] == beam._embeddings._DEFAULT_MODEL
        if beam._wm_vec_available(mem.conn):
            assert beam.vec_working_coverage(mem.conn)["missing_vec_working_rows"] == 0
    else:
        assert row is None
        assert _get(mem)["memory_id"] == mid


def test_recheck_version_after_embedding_race(mem, monkeypatch):
    import numpy as np

    original = _put(mem)["memory_id"]
    winners = []

    def compete():
        writer = Mnemosyne(session_id="mcp_default", db_path=mem.db_path)
        try:
            winners.append(_put(writer, "winner", expected_version=1))
        finally:
            writer.conn.close()

    def embed(texts):
        if texts == ["Surface meta: stale candidate"]:
            with ThreadPoolExecutor(max_workers=1) as pool:
                pool.submit(compete).result(timeout=10)
        return np.ones((1, beam._embeddings.EMBEDDING_DIM), dtype=np.float32)

    monkeypatch.setattr(beam._embeddings, "available", lambda: True)
    monkeypatch.setattr(beam._embeddings, "embed", embed)
    stale = _put(mem, "stale candidate", expected_version=1, expected_memory_id=original)
    assert len(winners) == 1 and winners[0]["version"] == 2
    assert stale["error_code"] == "VERSION_CONFLICT" and stale["current_version"] == 2
    assert _get(mem)["memory"]["body"] == "winner"
    for table in ("working_memory", "memories", "memory_embeddings", "shared_revisions"):
        assert mem.conn.execute(f"SELECT count(*) FROM {table}").fetchone()[0] == (
            2 if table == "shared_revisions" else 1
        )


def test_rejected_and_blob_content_never_sent_or_persisted(mem, monkeypatch, tmp_path):
    from mnemosyne.core import content_sanitizer, filters

    monkeypatch.setenv("MNEMOSYNE_BLOB_DIR", str(tmp_path / "blobs"))
    monkeypatch.setattr(beam._embeddings, "available", lambda: True)
    monkeypatch.setattr(beam._embeddings, "embed", lambda texts: pytest.fail("unexpected embedding"))
    with monkeypatch.context() as patch:
        patch.setattr(filters, "admit_memory_write", lambda *a, **kw: (False, None))
        assert _put(mem)["status"] == "filtered"
    with monkeypatch.context() as patch:
        patch.setattr(filters, "admit_memory_metadata", lambda *a, **kw: False)
        assert _put(mem)["status"] == "filtered"
    monkeypatch.setattr(content_sanitizer, "SIZE_HARD_CAP", 10)
    with pytest.raises(ValueError, match="inline content"):
        _put(mem)
    assert not (tmp_path / "blobs").exists()
    assert not _get(mem)["found"]


def test_prepared_embedding_storage_retry_reuses_result(mem, monkeypatch):
    import numpy as np

    attempts = []
    provider = []
    original = beam._store_working_embedding

    def fail_once(conn, mid, vector, **kwargs):
        attempts.append(mid)
        if len(attempts) == 1:
            raise sqlite3.OperationalError("synthetic retry")
        return original(conn, mid, vector, **kwargs)

    def embed(texts):
        provider.append(texts)
        return np.ones((1, beam._embeddings.EMBEDDING_DIM), dtype=np.float32)

    monkeypatch.setattr(beam, "_store_working_embedding", fail_once)
    monkeypatch.setattr(beam._embeddings, "available", lambda: True)
    monkeypatch.setattr(beam._embeddings, "embed", embed)
    mid = _put(mem)["memory_id"]
    assert attempts == [mid, mid] and len(provider) == 1
    assert mem.conn.execute("SELECT 1 FROM memory_embeddings WHERE memory_id=?", (mid,)).fetchone()
