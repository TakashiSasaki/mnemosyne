import sqlite3
from contextlib import closing

import numpy as np
import pytest

from mnemosyne import host_backfill, host_snapshot
from mnemosyne.core import beam, embeddings


def test_embedding_chunking_preserves_unicode_boundaries_and_query_behavior(monkeypatch):
    monkeypatch.setenv("MNEMOSYNE_EMBEDDING_CHUNK_DOCUMENTS", "true")
    monkeypatch.setenv("MNEMOSYNE_EMBEDDING_MAX_BYTES", "12")
    monkeypatch.setenv("MNEMOSYNE_EMBEDDING_MAX_CHARS", "9")
    monkeypatch.setenv("MNEMOSYNE_EMBEDDING_DOC_PREFIX", "p: ")
    monkeypatch.setenv("MNEMOSYNE_EMBEDDING_QUERY_PREFIX", "q: ")
    monkeypatch.setattr(embeddings, "_is_api_model", lambda _: True)
    monkeypatch.setattr(embeddings, "_is_disabled", lambda: False)
    batches = []

    def fake_api(inputs):
        batches.append(list(inputs))
        capped = embeddings._cap_for_api(inputs)
        return np.array([[0, 1] if "尾" in text else [1, 0] for text in capped], dtype=np.float32)

    monkeypatch.setattr(embeddings, "_embed_api", fake_api)
    text = "本文😀" * 15 + "尾"
    docs = embeddings.embed([text, "短"])
    sent = [item for batch in batches for item in batch]
    assert "".join(item.removeprefix("p: ") for item in sent[:-1]) == text
    assert sent[-1] == "p: 短"
    assert all(len(item) <= 9 and len(item.encode()) <= 12 for item in sent)
    assert all(len(batch) <= 16 for batch in batches)
    assert docs[0, 1] > 0
    assert np.linalg.norm(docs[0]) == pytest.approx(1.0)
    assert docs[1].tolist() == [1.0, 0.0]

    embeddings._embed_query_cached.cache_clear()
    try:
        assert embeddings.embed_query(text).tolist() == [1.0, 0.0]
        assert batches[-1] == ["q: " + text]
    finally:
        embeddings._embed_query_cached.cache_clear()


def test_snapshot_round_trip_and_corruption_detection(tmp_path):
    root = tmp_path / "data"
    bank = root / "banks/work/mnemosyne.db"
    shared = root / host_snapshot.SHARED
    for path in (root / host_snapshot.MEMORY, bank, shared):
        path.parent.mkdir(parents=True, exist_ok=True)
        with closing(sqlite3.connect(path)) as db, db:
            db.execute("CREATE TABLE working_memory(id TEXT PRIMARY KEY, content TEXT)")
            db.execute("CREATE TABLE episodic_memory(id TEXT PRIMARY KEY, content TEXT)")
            db.execute("INSERT INTO working_memory VALUES ('one', 'sample')")
    with closing(sqlite3.connect(root / host_snapshot.KEYS)) as db, db:
        db.executescript("""
            CREATE TABLE shared_key_slots(key TEXT, version INT, current_memory_id TEXT);
            CREATE TABLE shared_key_history(key TEXT, version INT, memory_id TEXT, superseded_at TEXT);
            INSERT INTO shared_key_slots VALUES ('key', 2, 'one');
            INSERT INTO shared_key_history VALUES ('key', 1, 'previous', '2026-01-01'), ('key', 2, 'one', NULL);
        """)
    snapshot = tmp_path / "snapshot"
    host_snapshot.snapshot(root, snapshot, tmp_path / "lock", timeout=2)
    with closing(sqlite3.connect(shared)) as db, db:
        db.execute("INSERT INTO working_memory VALUES ('newer', 'live only')")
    restored = tmp_path / "restored"
    host_snapshot.restore(snapshot, restored)
    with closing(sqlite3.connect(restored / host_snapshot.SHARED)) as db:
        assert db.execute("SELECT id FROM working_memory").fetchall() == [("one",)]
    with closing(sqlite3.connect(restored / host_snapshot.KEYS)) as db:
        assert db.execute("SELECT version FROM shared_key_history ORDER BY version").fetchall() == [(1,), (2,)]

    with (snapshot / host_snapshot.KEYS).open("ab") as handle:
        handle.write(b"tampered")
    with pytest.raises(ValueError, match="backup checksum mismatch"):
        host_snapshot.restore(snapshot, tmp_path / "reject")
    assert not (tmp_path / "reject").exists()


def test_backfill_reports_generation_and_index_failure_and_rolls_back(tmp_path, monkeypatch):
    path = tmp_path / "memory.db"
    beam.init_beam(path)
    conn = beam._get_connection(path)
    if not beam._wm_vec_available(conn):
        pytest.skip("sqlite-vec unavailable")
    conn.execute("INSERT INTO working_memory (id,content) VALUES ('candidate', 'original')")
    conn.commit()
    mock_vector = np.ones((1, embeddings.EMBEDDING_DIM), dtype=np.float32)
    monkeypatch.setattr(embeddings, "embed", lambda texts: None)
    with pytest.raises(RuntimeError, match="embedding generation failed"):
        host_backfill.backfill(path, "candidate", apply=True)

    monkeypatch.setattr(embeddings, "embed", lambda texts: mock_vector)
    with monkeypatch.context() as failed:
        def fail_vec(*args, **kwargs):
            raise sqlite3.OperationalError("synthetic index write failure")

        failed.setattr(beam, "_wm_vec_upsert", fail_vec)
        with pytest.raises(RuntimeError, match="embedding index write failed"):
            host_backfill.backfill(path, "candidate", apply=True)
    assert conn.execute("SELECT count(*) FROM memory_embeddings").fetchone()[0] == 0
    assert conn.execute("SELECT count(*) FROM vec_working").fetchone()[0] == 0

    assert host_backfill.backfill(path, "candidate", apply=True) == "indexed"
    monkeypatch.setattr(embeddings, "embed", lambda texts: pytest.fail("unexpected API call"))
    assert host_backfill.backfill(path, "candidate", apply=True) == "already_indexed"
    assert conn.execute("SELECT content FROM working_memory WHERE id='candidate'").fetchone()[0] == "original"
    assert conn.execute("SELECT count(*) FROM memory_embeddings").fetchone()[0] == 1
    assert conn.execute("SELECT count(*) FROM vec_working").fetchone()[0] == 1
