"""The validation log, corrected text and both working vectors change together."""

import json
import sqlite3

import numpy as np
import pytest

from hermes_memory_provider import MnemosyneMemoryProvider
from mnemosyne import mcp_tools
from mnemosyne.core import beam as bm
from mnemosyne.core.memory import Mnemosyne
from mnemosyne_hermes import MnemosyneMemoryProvider as PackagedProvider


OLD = "Original timetable, departure at Northport."
NEW = "Corrected timetable, departure at Eastport."


def _vector(index):
    vector = np.zeros(bm.EMBEDDING_DIM, dtype=np.float32)
    vector[index] = 1.0
    return vector


@pytest.fixture
def record(tmp_path, monkeypatch):
    monkeypatch.setattr(bm._embeddings, "available", lambda: True)
    monkeypatch.setattr(bm._embeddings, "embed", lambda texts: [_vector(0)])
    mem = Mnemosyne(session_id="writer", db_path=tmp_path / "notes.db", author_id="author")
    mid = mem.remember(OLD, scope="global")
    monkeypatch.setattr(mcp_tools, "_create_instance", lambda **kw: mem)
    try:
        yield mem.beam, mid
    finally:
        mem.conn.close()


def _validate(mid, text=NEW):
    return mcp_tools._handle_validate({
        "memory_id": mid, "action": "update", "new_content": text,
        "validator": "reviewer", "note": "Correction",
    })


def _check(beam, mid, text, index, count):
    conn = beam.conn
    row = conn.execute(
        "SELECT rowid,content,author_id,validator,validation_count FROM working_memory WHERE id=?",
        (mid,),
    ).fetchone()
    assert tuple(row[1:]) == (text, "author", "reviewer" if count else None, count)
    assert conn.execute("SELECT content FROM memories WHERE id=?", (mid,)).fetchone()[0] == text
    assert conn.execute("SELECT content FROM fts_working WHERE id=?", (mid,)).fetchone()[0] == text
    history = conn.execute(
        "SELECT validator,action,new_content,note FROM memory_validations WHERE memory_id=?", (mid,),
    ).fetchall()
    assert [tuple(r) for r in history] == [("reviewer", "update", text, "Correction")] * count
    stored = conn.execute(
        "SELECT embedding_json FROM memory_embeddings WHERE memory_id=?", (mid,),
    ).fetchone()
    if index is None:
        assert stored is None
    else:
        np.testing.assert_allclose(json.loads(stored[0]), _vector(index))
    if bm._wm_vec_available(conn):
        actual = conn.execute("SELECT embedding FROM vec_working WHERE rowid=?", (row[0],)).fetchone()
        if index is None:
            assert actual is None
        else:
            encoding = bm._effective_vec_type(conn, "vec_working")
            value = json.dumps(_vector(index).tolist())
            if encoding == "int8":
                expected = conn.execute("SELECT vec_quantize_int8(?, 'unit')", (value,)).fetchone()[0]
            elif encoding == "bit":
                expected = conn.execute("SELECT vec_quantize_binary(?)", (value,)).fetchone()[0]
            else:
                expected = _vector(index).tobytes()
            assert actual[0] == expected


def test_validate_update_refreshes_text_vectors_and_cache(record, monkeypatch):
    beam, mid = record
    _check(beam, mid, OLD, 0, 0)
    calls = []
    monkeypatch.setattr(bm._embeddings, "embed", lambda texts: calls.append(texts) or [_vector(1)])
    invalidations = []
    monkeypatch.setattr(beam, "_invalidate_query_cache", lambda: invalidations.append(beam.conn.in_transaction))
    result = _validate(mid)
    assert result["status"] == "validation_update"
    assert result["previous_content"] == OLD
    assert calls == [[NEW]]
    assert invalidations == [False]
    _check(beam, mid, NEW, 1, 1)


@pytest.mark.parametrize("failure", ["disabled", "empty", "exception"])
def test_validation_without_fresh_embedding_removes_both_old_vectors(record, monkeypatch, failure):
    beam, mid = record

    def unavailable(texts):
        if failure == "empty":
            return None
        if failure == "disabled":
            pytest.fail("embedding disabled")
        raise RuntimeError("provider offline")

    monkeypatch.setattr(bm._embeddings, "available", lambda: failure != "disabled")
    monkeypatch.setattr(bm._embeddings, "embed", unavailable)
    assert _validate(mid)["status"] == "validation_update"
    _check(beam, mid, NEW, None, 1)


@pytest.mark.parametrize("failure", ["audit", "index"])
def test_validation_storage_failure_preserves_old_state(record, monkeypatch, failure):
    beam, mid = record
    monkeypatch.setattr(bm._embeddings, "embed", lambda texts: [_vector(1)])
    if failure == "audit":
        beam.conn.execute(
            "CREATE TRIGGER fail_audit BEFORE INSERT ON memory_validations "
            "BEGIN SELECT RAISE(ABORT, 'audit unavailable'); END"
        )
    else:
        def fail_index(*args, **kwargs):
            raise sqlite3.OperationalError("index unavailable")

        monkeypatch.setattr(bm, "_wm_vec_upsert", fail_index)
    assert _validate(mid)["error"] == "validation_failed"
    assert not beam.conn.in_transaction
    _check(beam, mid, OLD, 0, 0)


def test_validation_respects_outer_transaction(record, monkeypatch):
    beam, mid = record
    monkeypatch.setattr(bm._embeddings, "embed", lambda texts: [_vector(1)])
    cleared = []
    monkeypatch.setattr(beam, "_invalidate_query_cache", lambda: cleared.append(True))
    beam.conn.execute("BEGIN")
    assert _validate(mid)["status"] == "validation_update"
    _check(beam, mid, NEW, 1, 1)
    beam.conn.rollback()
    _check(beam, mid, OLD, 0, 0)
    beam.conn.execute("BEGIN")
    beam.conn.commit()
    assert not cleared


def test_concurrent_edit_during_embedding_wins(record, monkeypatch):
    beam, mid = record

    def edit_during_embedding(texts):
        assert not beam.conn.in_transaction
        other = sqlite3.connect(beam.db_path, timeout=0)
        try:
            bm._register_cjk_bigram(other)
            other.execute("UPDATE working_memory SET content='Concurrent edit' WHERE id=?", (mid,))
            other.commit()
        finally:
            other.close()
        return [_vector(1)]

    monkeypatch.setattr(bm._embeddings, "embed", edit_during_embedding)
    assert _validate(mid)["error"] == "validation_failed"
    assert beam.get(mid)["content"] == "Concurrent edit"
    assert not beam.conn.execute("SELECT 1 FROM memory_validations").fetchone()


def test_validation_with_only_fallback_index(record, monkeypatch):
    beam, mid = record
    beam.conn.execute("DROP TABLE IF EXISTS vec_working")
    monkeypatch.setattr(bm._embeddings, "embed", lambda texts: [_vector(1)])
    assert _validate(mid)["status"] == "validation_update"
    _check(beam, mid, NEW, 1, 1)


def test_validation_keeps_consistent_state_if_vec_table_cannot_be_opened(record, monkeypatch):
    beam, mid = record
    if not bm._wm_vec_available(beam.conn):
        pytest.skip("sqlite-vec unavailable")
    with monkeypatch.context() as patch:
        patch.setattr(bm, "_wm_vec_available", lambda conn: False)
        assert _validate(mid)["error"] == "validation_failed"
    _check(beam, mid, OLD, 0, 0)


@pytest.mark.parametrize(
    "provider_cls,older_core",
    [(None, False)] + [(cls, old) for cls in (MnemosyneMemoryProvider, PackagedProvider)
                      for old in (False, True)],
)
def test_validation_on_surface_without_legacy_table(tmp_path, monkeypatch, provider_cls, older_core):
    beam = bm.BeamMemory(session_id="surface", db_path=tmp_path / "surface.db")
    if older_core:
        monkeypatch.delattr(bm.BeamMemory, "_apply_validated_update")
    monkeypatch.setattr(bm._embeddings, "available", lambda: True)
    monkeypatch.setattr(bm._embeddings, "embed", lambda texts: [_vector(0)])
    try:
        mid = beam.remember(OLD, scope="global")
        monkeypatch.setattr(bm._embeddings, "embed", lambda texts: [_vector(1)])
        args = {"store": "surface", "memory_id": mid, "action": "update", "new_content": NEW}
        if provider_cls is None:
            monkeypatch.setattr(mcp_tools, "_create_surface_instance", lambda: beam)
            result = mcp_tools._handle_validate(args)
        else:
            provider = provider_cls.__new__(provider_cls)
            provider._agent_identity = "reviewer"
            provider._surface_beam = beam
            provider._require_surface_beam = lambda: None
            provider._audit_event = lambda **kw: None
            result = json.loads(provider._handle_validate(args))
        assert result["status"] == "validation_update"
        saved = beam.conn.execute(
            "SELECT embedding_json FROM memory_embeddings WHERE memory_id=?", (mid,),
        ).fetchone()
        np.testing.assert_allclose(json.loads(saved[0]), _vector(1))
    finally:
        beam.conn.close()
