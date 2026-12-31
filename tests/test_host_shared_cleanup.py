"""Explicit hygiene deletion and automatic eviction of shared memories."""

import pytest

from mnemosyne import host_shared
from mnemosyne.core import beam
from mnemosyne.core.hygiene import NoiseCandidate, clean_noise
from mnemosyne.core.memory import Mnemosyne


@pytest.fixture
def mem(tmp_path, monkeypatch):
    monkeypatch.setattr(beam._embeddings, "available", lambda: False)
    instance = Mnemosyne(session_id="mcp_default", db_path=tmp_path / "mnemosyne.db")
    host_shared.ensure_schema(instance.conn)
    return instance


def _put(mem, key):
    body = f"Synthetic keyed memory {key}"
    return host_shared.shared_remember(mem, {
        "key": key, "content": f"Surface meta: {body}", "body": body, "kind": "meta",
        "importance": 0.8, "veracity": "stated", "metadata": {}, "author": "", "updated_by": "",
    })["memory_id"]


def _get(mem, key):
    return host_shared.shared_get(mem, {"key": key, "include_history": True, "include_content": True})


def _clean(mem, mid, table="working_memory", *, action="delete", dry_run=False):
    candidate = NoiseCandidate(mid, table, "", 1.0, suggested_action="delete")
    return clean_noise(mem.db_path, [candidate], action=action, confirm=True, dry_run=dry_run)


def test_hygiene_retires_only_confirmed_deletes_and_redacts_history(mem):
    mid = _put(mem, "note")
    assert _clean(mem, mid, dry_run=True).deleted == 1
    assert _clean(mem, mid, action="archive").archived == 1
    assert _clean(mem, mid, action="flag").flagged == 1
    assert _clean(mem, mid, "memories").deleted == 1
    assert _get(mem, "note")["memory_id"] == mid
    assert _clean(mem, mid).deleted == 1
    assert _get(mem, "note")["reason"] == "key_not_registered"
    _put(mem, "note")
    response = _get(mem, "note")
    assert response["version"] == 2
    prior = response["history"][1]
    assert prior["forgotten"] and not {"content", "body", "metadata"}.intersection(prior)


@pytest.mark.parametrize("first, last", [
    ("working_memory", "episodic_memory"),
    ("episodic_memory", "working_memory"),
])
def test_hygiene_keeps_key_and_children_until_last_parent(mem, first, last):
    mid = _put(mem, "dual")
    with mem.conn:
        mem.conn.execute("""
            INSERT INTO episodic_memory (id, content, session_id)
            SELECT id, content, session_id FROM working_memory WHERE id=?
        """, (mid,))
        mem.conn.execute("INSERT INTO memory_embeddings(memory_id, embedding_json) VALUES (?, '[]')", (mid,))
        mem.conn.execute("""
            INSERT INTO memory_validations(memory_id, validator, action, new_content)
            VALUES (?, 'reviewer', 'update', 'prior content')
        """, (mid,))
    assert _clean(mem, mid, first).deleted == 1
    assert _get(mem, "dual")["memory_id"] == mid
    assert mem.conn.execute("SELECT 1 FROM memory_embeddings WHERE memory_id=?", (mid,)).fetchone()
    assert mem.conn.execute("SELECT 1 FROM memory_validations WHERE memory_id=?", (mid,)).fetchone()
    assert _clean(mem, mid, last).deleted == 1
    assert _get(mem, "dual")["reason"] == "key_not_registered"
    assert not mem.conn.execute("SELECT 1 FROM memory_embeddings WHERE memory_id=?", (mid,)).fetchone()
    assert not mem.conn.execute("SELECT 1 FROM memory_validations WHERE memory_id=?", (mid,)).fetchone()


@pytest.mark.parametrize("failure", ["UPDATE ON shared_revisions", "INSERT ON hygiene_audit_log"])
def test_hygiene_rolls_back_memory_key_and_log_together(mem, failure):
    mid = _put(mem, "rollback")
    clean_noise(mem.db_path, [], confirm=True, dry_run=False)
    mem.conn.execute(f"""
        CREATE TRIGGER reject_candidate BEFORE {failure}
        BEGIN SELECT RAISE(ABORT, 'synthetic failure'); END
    """)
    result = _clean(mem, mid)
    assert result.deleted == result.log_entries == 0
    assert result.errors == [f"hygiene_candidate_failed: working_memory:{mid}"]
    assert _get(mem, "rollback")["memory_id"] == mid
    assert mem.conn.execute("SELECT 1 FROM memories WHERE id=?", (mid,)).fetchone()
    assert not mem.conn.execute("SELECT 1 FROM hygiene_audit_log").fetchone()


@pytest.mark.parametrize("hard_expiry", [False, True])
def test_trim_hard_expiry_preserves_unpinned_current_key(mem, monkeypatch, hard_expiry):
    monkeypatch.setenv("MNEMOSYNE_WM_HARD_EXPIRY", "1" if hard_expiry else "0")
    monkeypatch.setattr(beam, "WORKING_MEMORY_TTL_HOURS", 24)
    monkeypatch.setattr(beam, "WORKING_MEMORY_MAX_ITEMS", 100)
    mid = _put(mem, "old")
    with mem.conn:
        mem.conn.execute("""
            UPDATE working_memory SET pinned=0, timestamp=datetime('now', '-48 hours') WHERE id=?
        """, (mid,))
        mem.conn.executemany("""
            INSERT INTO working_memory (id, content, timestamp, session_id)
            VALUES (?, 'ordinary', datetime('now', ?), 'mcp_default')
        """, [("expired", "-48 hours"), ("fresh", "-1 hour")])
    mem.beam._trim_working_memory()
    expected = {mid: 0, "fresh": 0}
    if not hard_expiry:
        expected["expired"] = 0
    assert dict(mem.conn.execute("SELECT id, pinned FROM working_memory")) == expected
    assert _get(mem, "old")["memory_id"] == mid


def test_trim_excludes_unpinned_current_ids_from_newest_budget(mem, monkeypatch):
    monkeypatch.setenv("MNEMOSYNE_WM_HARD_EXPIRY", "0")
    old = _put(mem, "expired")
    recent = _put(mem, "recent")
    monkeypatch.setattr(beam, "WORKING_MEMORY_MAX_ITEMS", 1)
    with mem.conn:
        # Legacy slots may target unpinned rows with different historical IDs.
        mem.conn.execute("UPDATE working_memory SET pinned=0, timestamp=datetime('now', '-48 hours') WHERE id=?", (old,))
        mem.conn.execute("UPDATE working_memory SET pinned=NULL, timestamp=datetime('now') WHERE id=?", (recent,))
        mem.conn.execute("UPDATE shared_revisions SET memory_id='overflow' WHERE key='expired'")
        mem.conn.executemany("""
            INSERT INTO working_memory (id, content, timestamp, session_id, metadata_json)
            VALUES (?, 'ordinary', datetime('now', ?), 'mcp_default', '{"shared_key":"expired"}')
        """, [("keep", "-1 hour"), ("overflow", "-2 hours"), ("expired", "-48 hours")])
    mem.beam._trim_working_memory()
    rows = dict(mem.conn.execute("SELECT id, pinned FROM working_memory"))
    assert rows == {old: 0, recent: None, "keep": 0}
    assert _get(mem, "expired")["memory_id"] == old
    assert _get(mem, "recent")["memory_id"] == recent
