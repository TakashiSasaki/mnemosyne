import json
import logging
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

    def fake_api(inputs, base_url=None):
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


@pytest.mark.parametrize("fail_second", [False, True])
def test_chunked_document_pins_endpoint_and_limits_across_requests(monkeypatch, fail_second):
    monkeypatch.setenv("MNEMOSYNE_EMBEDDING_CHUNK_DOCUMENTS", "true")
    monkeypatch.setenv("MNEMOSYNE_EMBEDDING_MAX_BYTES", "6")
    monkeypatch.setenv("MNEMOSYNE_EMBEDDING_MAX_CHARS", "2")
    monkeypatch.setattr(embeddings, "_get_prefix", lambda _: "")
    monkeypatch.setattr(embeddings, "_is_api_model", lambda _: True)
    monkeypatch.setattr(embeddings, "_is_disabled", lambda: False)
    endpoints = []

    def fake_api(inputs, base_url=None):
        endpoints.append(base_url)
        monkeypatch.setenv("MNEMOSYNE_EMBEDDING_MAX_BYTES", "3")
        monkeypatch.setenv("MNEMOSYNE_EMBEDDING_MAX_CHARS", "1")
        assert embeddings._cap_for_api(inputs) == inputs == ["本文"] * len(inputs)
        if fail_second and len(endpoints) == 2:
            return None
        return np.ones((len(inputs), 2), dtype=np.float32)

    monkeypatch.setattr(embeddings, "_embed_api", fake_api)
    monkeypatch.setattr(
        embeddings, "_effective_base_url",
        lambda: "https://second.invalid" if endpoints else "https://first.invalid",
    )
    if fail_second:
        with pytest.raises(RuntimeError, match="returned no vectors"):
            embeddings.embed(["本文" * 17])
    else:
        assert embeddings.embed(["本文" * 17]).shape == (1, 2)
    assert endpoints == ["https://first.invalid"] * 2
    assert embeddings._embedding_caps() == (1, 3)


@pytest.mark.parametrize("transient_failure", [False, True])
def test_dual_write_embeds_each_document_once_and_recovers_missing_vectors(
    tmp_path, monkeypatch, transient_failure
):
    from mnemosyne.core.memory import Mnemosyne

    memory = Mnemosyne(session_id="dual-write", db_path=tmp_path / "memory.db")
    note = "Document with 日本語 and Unicode 🍵."
    calls = []

    def embed(inputs):
        assert inputs == [note]
        calls.append(embeddings._DEFAULT_MODEL)
        if transient_failure and len(calls) == 1:
            raise RuntimeError("transient failure")
        return np.ones((1, embeddings.EMBEDDING_DIM), dtype=np.float32)

    monkeypatch.setattr(embeddings, "available", lambda: True)
    monkeypatch.setattr(embeddings, "embed", embed)
    mid = memory.remember(note, source="test")
    assert mid and len(calls) == 1 + int(transient_failure)
    assert memory.conn.execute("SELECT content FROM memories WHERE id=?", (mid,)).fetchone()[0] == note
    if beam._wm_vec_available(memory.conn):
        assert beam.vec_working_coverage(memory.conn)["missing_vec_working_rows"] == 0

    # A deduplicated write can still need the fallback after a model change.
    monkeypatch.setattr(embeddings, "_DEFAULT_MODEL", "another-model")
    assert memory.remember(note, source="test") == mid
    assert calls.count("another-model") == 1
    assert memory.conn.execute(
        "SELECT model FROM memory_embeddings WHERE memory_id=?", (mid,)
    ).fetchone()[0] == "another-model"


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


def _init_snapshot_store(root, *, unique_ids=True):
    id_col = "id TEXT PRIMARY KEY" if unique_ids else "id TEXT"
    bank = root / "banks/work/mnemosyne.db"
    for path in (root / host_snapshot.MEMORY, root / host_snapshot.SHARED, bank):
        path.parent.mkdir(parents=True, exist_ok=True)
        with closing(sqlite3.connect(path)) as db, db:
            db.execute(f"CREATE TABLE working_memory({id_col}, content TEXT)")
            db.execute(f"CREATE TABLE episodic_memory({id_col}, content TEXT)")
    with closing(sqlite3.connect(root / host_snapshot.KEYS)) as db, db:
        db.executescript("""
            CREATE TABLE shared_key_slots(key TEXT, version INT, current_memory_id TEXT);
            CREATE TABLE shared_key_history(key TEXT, version INT, memory_id TEXT, superseded_at TEXT);
        """)
    return root / host_snapshot.MEMORY, root / host_snapshot.SHARED, bank, root / host_snapshot.KEYS


def test_snapshot_diagnostics_empty_and_roundtrip(tmp_path):
    root = tmp_path / "data"
    _init_snapshot_store(root)
    snapshot = tmp_path / "snapshot"
    host_snapshot.snapshot(root, snapshot, tmp_path / "lock", timeout=2)

    manifest = json.loads((snapshot / "manifest.json").read_text(encoding="utf-8"))
    assert manifest["format"] == 1
    assert manifest["shared_key_diagnostics"] == {key: 0 for key in host_snapshot.DIAGNOSTIC_KEYS}

    restored = tmp_path / "restored"
    host_snapshot.restore(snapshot, restored)
    restored_manifest = json.loads((restored / "manifest.json").read_text(encoding="utf-8"))
    assert restored_manifest["shared_key_diagnostics"] == manifest["shared_key_diagnostics"]


def test_snapshot_diagnostics_mixed_duplicates_banks_and_logging(tmp_path, caplog):
    root = tmp_path / "data"
    default_db, shared_db, bank_db, keys_db = _init_snapshot_store(root, unique_ids=False)

    with closing(sqlite3.connect(default_db)) as db, db:
        db.executemany(
            "INSERT INTO working_memory VALUES (?, ?)",
            [
                ("id-def-work-dup", "secret-content-1"),
                ("id-def-work-dup", "secret-content-1-dup"),
                ("id-def-both-tiers", "secret-content-2"),
                ("id-shared-and-default", "secret-content-3"),
                ("id-changed-target", "secret-content-4"),
            ],
        )
        db.executemany(
            "INSERT INTO episodic_memory VALUES (?, ?)",
            [
                ("id-def-both-tiers", "secret-content-2-ep"),
                ("id-shared-and-default", "secret-content-3-ep"),
            ],
        )
    with closing(sqlite3.connect(shared_db)) as db, db:
        db.executemany(
            "INSERT INTO working_memory VALUES (?, ?)",
            [("id-shared-and-default", "secret-shared-3")],
        )
        db.executemany(
            "INSERT INTO episodic_memory VALUES (?, ?)",
            [
                ("id-shared-only-ep", "secret-shared-5"),
                ("id-shared-and-default", "secret-shared-3-ep"),
            ],
        )
    with closing(sqlite3.connect(bank_db)) as db, db:
        db.execute("INSERT INTO working_memory VALUES ('id-bank-only', 'secret-bank-6')")
    with closing(sqlite3.connect(keys_db)) as db, db:
        db.executemany(
            "INSERT INTO shared_key_slots VALUES (?, ?, ?)",
            [
                ("k-def-work", 1, "id-def-work-dup"),
                ("k-def-tiers", 2, "id-def-both-tiers"),
                ("k-shared-ep", 1, "id-shared-only-ep"),
                ("k-both", 1, "id-shared-and-default"),
                ("k-bank-only", 2, "id-bank-only"),
                ("k-changed-id", 2, "id-changed-target"),
                ("k-null-slot", 1, None),
            ],
        )
        db.executemany(
            "INSERT INTO shared_key_history VALUES (?, ?, ?, ?)",
            [
                ("k-def-work", 1, "id-def-work-dup", None),
                ("k-def-tiers", 1, "id-old", "2026-01-01"),
                ("k-def-tiers", 2, "id-def-both-tiers", None),
                ("k-shared-ep", 1, "id-shared-only-ep", None),
                ("k-both", 1, "id-shared-and-default", None),
                ("k-both", 2, "id-dup-active", None),  # duplicate active key for k-both
                ("k-bank-only", 1, "id-bank-only", None),  # wrong version active -> missing (k-bank-only, 2)
                ("k-changed-id", 1, "id-prior", "2026-01-01"),
                ("k-changed-id", 1, "id-prior-2", "2026-01-02"),  # multiple superseded rows are not duplicate active
                ("k-changed-id", 2, "id-stale", None),  # same key+version active, changed memory_id
            ],
        )

    snapshot = tmp_path / "snapshot"
    with caplog.at_level(logging.INFO, logger=host_snapshot.logger.name):
        host_snapshot.snapshot(root, snapshot, tmp_path / "lock", timeout=2)

    manifest = json.loads((snapshot / "manifest.json").read_text(encoding="utf-8"))
    diag = manifest["shared_key_diagnostics"]
    assert set(diag.keys()) == set(host_snapshot.DIAGNOSTIC_KEYS)
    assert all(type(v) is int for v in diag.values())
    assert diag == {
        "current_slots": 7,
        "target_default_only": 3,
        "target_shared_only": 1,
        "target_both": 1,
        "target_neither": 2,
        "active_history_missing": 2,
        "active_history_changed_id": 1,
        "duplicate_active_history_keys": 1,
    }
    # Legacy state.shared_key_links.current_without_memory stays shared-DB-only:
    # 7 slots minus 2 slots present in shared DB (k-shared-ep, k-both) = 5.
    assert manifest["state"]["shared_key_links"] == {
        "current_without_history": 3,
        "current_without_memory": 5,
    }

    # Verify aggregate-only output in diagnostics and logs.
    serialized = json.dumps(diag) + "\n" + caplog.text
    for sensitive in ("secret-", "k-def-work", "k-bank-only", "id-def-work-dup", "id-bank-only", "id-stale"):
        assert sensitive not in serialized
    assert any(
        r.levelno == logging.INFO and "shared_key_diagnostics current_slots=7" in r.message
        for r in caplog.records
    )
    assert any(
        r.levelno == logging.WARNING and "unresolved_targets=2" in r.message
        for r in caplog.records
    )

    # Roundtrip restore succeeds without mutating pre-existing inconsistent rows.
    restored = tmp_path / "restored"
    host_snapshot.restore(snapshot, restored)
    with closing(sqlite3.connect(restored / host_snapshot.KEYS)) as db:
        assert db.execute("SELECT count(*) FROM shared_key_slots").fetchone()[0] == 7
        assert db.execute("SELECT count(*) FROM shared_key_history").fetchone()[0] == 10
    with closing(sqlite3.connect(restored / "banks/work/mnemosyne.db")) as db:
        assert db.execute("SELECT id FROM working_memory").fetchall() == [("id-bank-only",)]


def test_snapshot_diagnostics_runs_on_stage_after_lock_release(tmp_path, monkeypatch):
    root = tmp_path / "data"
    default_db, _, _, keys_db = _init_snapshot_store(root)
    with closing(sqlite3.connect(default_db)) as db, db:
        db.execute("INSERT INTO working_memory VALUES ('m1', 'sample')")
    with closing(sqlite3.connect(keys_db)) as db, db:
        db.execute("INSERT INTO shared_key_slots VALUES ('k1', 1, 'm1')")
        db.execute("INSERT INTO shared_key_history VALUES ('k1', 1, 'm1', NULL)")

    lock_path = tmp_path / "lock"
    snapshot = tmp_path / "snapshot"
    real_diag = host_snapshot._shared_key_diagnostics
    observed = {}

    def spy_diag(stage):
        observed["stage"] = stage
        # Exclusive and SQLite writer locks on root must already be released.
        with host_snapshot.exclusive_lock(lock_path, deadline=0):
            observed["lock_released"] = True
        with closing(sqlite3.connect(root / host_snapshot.KEYS)) as db, db:
            db.execute("BEGIN IMMEDIATE")
            observed["writer_released"] = True
        return real_diag(stage)

    monkeypatch.setattr(host_snapshot, "_shared_key_diagnostics", spy_diag)
    host_snapshot.snapshot(root, snapshot, lock_path, timeout=2)
    assert observed["lock_released"] is True
    assert observed["writer_released"] is True
    assert observed["stage"] != root
    assert observed["stage"].parent == snapshot.parent


def test_snapshot_restore_old_v1_compat_and_tamper_detection(tmp_path):
    root = tmp_path / "data"
    default_db, _, bank_db, keys_db = _init_snapshot_store(root)
    with closing(sqlite3.connect(default_db)) as db, db:
        db.execute("INSERT INTO working_memory VALUES ('m1', 'sample')")
    with closing(sqlite3.connect(bank_db)) as db, db:
        db.execute("INSERT INTO episodic_memory VALUES ('b1', 'bank')")
    with closing(sqlite3.connect(keys_db)) as db, db:
        db.execute("INSERT INTO shared_key_slots VALUES ('k1', 1, 'm1')")
        db.execute("INSERT INTO shared_key_history VALUES ('k1', 1, 'm1', NULL)")

    snapshot = tmp_path / "snapshot"
    host_snapshot.snapshot(root, snapshot, tmp_path / "lock", timeout=2)
    manifest_path = snapshot / "manifest.json"
    original_manifest = json.loads(manifest_path.read_text(encoding="utf-8"))

    # Old v1 manifest without shared_key_diagnostics restores and verifies cleanly.
    old_manifest = dict(original_manifest)
    old_manifest.pop("shared_key_diagnostics")
    manifest_path.write_text(json.dumps(old_manifest, indent=2) + "\n", encoding="utf-8")
    host_snapshot.restore(snapshot, tmp_path / "restored-old-v1")

    # Tampered state on old v1 manifest is rejected.
    bad_old_state = json.loads(json.dumps(old_manifest))
    bad_old_state["state"]["shared_key_links"]["current_without_memory"] += 1
    manifest_path.write_text(json.dumps(bad_old_state, indent=2) + "\n", encoding="utf-8")
    with pytest.raises(ValueError, match="differ from the manifest"):
        host_snapshot.restore(snapshot, tmp_path / "reject-old-state")
    assert not (tmp_path / "reject-old-state").exists()

    # Tampered or malformed shared_key_diagnostics on new v1 manifest is rejected.
    valid_diag = original_manifest["shared_key_diagnostics"]
    bad_diags = [
        None,
        [],
        "invalid",
        {k: v for k, v in valid_diag.items() if k != "current_slots"},
        {**valid_diag, "extra": 0},
        {**valid_diag, "current_slots": True},
        {**valid_diag, "current_slots": None},
        {**valid_diag, "current_slots": "1"},
        {**valid_diag, "current_slots": 1.0},
        {**valid_diag, "current_slots": -1},
        {**valid_diag, "current_slots": valid_diag["current_slots"] + 1},
    ]
    for idx, bad_diag in enumerate(bad_diags):
        tampered = json.loads(json.dumps(original_manifest))
        tampered["shared_key_diagnostics"] = bad_diag
        manifest_path.write_text(json.dumps(tampered, indent=2) + "\n", encoding="utf-8")
        reject_dir = tmp_path / f"reject-diag-{idx}"
        with pytest.raises(ValueError, match="shared[-_]key[_ ]diagnostics"):
            host_snapshot.restore(snapshot, reject_dir)
        assert not reject_dir.exists()

    # Restore valid new manifest and verify bank checksum tampering is still caught.
    manifest_path.write_text(json.dumps(original_manifest, indent=2) + "\n", encoding="utf-8")
    with (snapshot / "banks/work/mnemosyne.db").open("ab") as handle:
        handle.write(b"tampered")
    with pytest.raises(ValueError, match="backup checksum mismatch"):
        host_snapshot.restore(snapshot, tmp_path / "reject-bank-checksum")
    assert not (tmp_path / "reject-bank-checksum").exists()


def test_snapshot_cli_roundtrip_with_unresolved_target(tmp_path, monkeypatch):
    root = tmp_path / "data"
    _init_snapshot_store(root)
    with closing(sqlite3.connect(root / host_snapshot.KEYS)) as db, db:
        db.execute("INSERT INTO shared_key_slots VALUES ('k-missing', 1, 'missing-id')")
    backup_root = tmp_path / "backups"
    lock_path = tmp_path / "lock"

    monkeypatch.setattr(
        "sys.argv",
        ["host_snapshot", "snapshot", "--data", str(root), "--backup-root", str(backup_root), "--lock", str(lock_path)],
    )
    assert host_snapshot.main() == 0
    snapshots = list(backup_root.iterdir())
    assert len(snapshots) == 1

    restored = tmp_path / "cli-restored"
    monkeypatch.setattr(
        "sys.argv",
        ["host_snapshot", "restore", "--snapshot", str(snapshots[0]), "--into", str(restored)],
    )
    assert host_snapshot.main() == 0
    manifest = json.loads((restored / "manifest.json").read_text(encoding="utf-8"))
    assert manifest["shared_key_diagnostics"]["target_neither"] == 1


def _embedded_snapshot_store(root):
    default_db, shared_db, _, keys_db = _init_snapshot_store(root)
    keys_db.unlink()
    with closing(sqlite3.connect(default_db)) as db, db:
        db.executescript("""
            CREATE TABLE shared_revisions(
                key TEXT, version INTEGER, memory_id TEXT, kind TEXT, content TEXT, body TEXT,
                importance REAL, veracity TEXT, metadata_json TEXT, written_by TEXT,
                created_at TEXT, superseded_at TEXT, superseded_by_version INTEGER,
                superseded_by_memory_id TEXT, current_memory_id TEXT, owned_memory_id INTEGER DEFAULT 1,
                slot_author TEXT, updated_by TEXT, slot_created_at TEXT, PRIMARY KEY (key,version)
            );
            CREATE UNIQUE INDEX live_key ON shared_revisions(key) WHERE superseded_at IS NULL;
            INSERT INTO shared_revisions
                (key,version,memory_id,current_memory_id,content,superseded_at) VALUES
                ('test-key',1,'old',NULL,'secret-old','2026-01-01'),
                ('test-key',2,'old-shared','new','secret-current',NULL),
                ('forgotten-key',1,'gone',NULL,'secret-forgotten','2026-01-02'),
                ('reserved-key',1,'missing','missing','secret-missing',NULL);
            INSERT INTO working_memory VALUES ('new','secret-current');
        """)
    with closing(sqlite3.connect(shared_db)) as db, db:
        db.execute("INSERT INTO episodic_memory VALUES ('old-shared','secret-current')")
    return default_db, keys_db


def test_snapshot_embedded_revisions_roundtrip_and_verification(tmp_path, caplog):
    root = tmp_path / "data"
    default_db, keys_db = _embedded_snapshot_store(root)
    snapshot = tmp_path / "snapshot"
    with caplog.at_level(logging.INFO, logger=host_snapshot.logger.name):
        host_snapshot.snapshot(root, snapshot, tmp_path / "lock", timeout=2)
    manifest_path = snapshot / "manifest.json"
    raw = manifest_path.read_text(encoding="utf-8")
    assert "secret-" not in raw + caplog.text and "test-key" not in raw + caplog.text
    manifest = json.loads(raw)
    assert manifest["format"] == 2
    assert set(manifest["files"]) == {"mnemosyne.db", "shared/mnemosyne.db", "banks/work/mnemosyne.db"}
    assert manifest["state"]["mnemosyne.db"]["shared_revisions"]["count"] == 4
    assert "shared_key_links" not in manifest["state"]
    assert manifest["shared_key_diagnostics"] == {
        "current_slots": 2, "target_default_only": 1, "target_shared_only": 0,
        "target_both": 0, "target_neither": 1, "active_history_missing": 0,
        "active_history_changed_id": 1, "duplicate_active_history_keys": 0,
    }
    restored = tmp_path / "restored"
    host_snapshot.restore(snapshot, restored)
    assert not keys_db.exists() and not (restored / host_snapshot.KEYS).exists()
    query = "SELECT * FROM shared_revisions ORDER BY key, version"
    with closing(sqlite3.connect(default_db)) as orig, closing(sqlite3.connect(restored / host_snapshot.MEMORY)) as db:
        assert db.execute(query).fetchall() == orig.execute(query).fetchall()
        with pytest.raises(sqlite3.IntegrityError):
            db.execute("INSERT INTO shared_revisions (key,version) VALUES ('test-key',3)")

    for field in ("format", "digest", "diagnostics", "missing-diagnostics"):
        bad = json.loads(raw)
        if field == "format":
            bad["format"] = None
        elif field == "digest":
            bad["state"]["mnemosyne.db"]["shared_revisions"]["rows_sha256"] = "0" * 64
        elif field == "diagnostics":
            bad["shared_key_diagnostics"]["current_slots"] = 0
        else:
            del bad["shared_key_diagnostics"]
        manifest_path.write_text(json.dumps(bad), encoding="utf-8")
        with pytest.raises(ValueError):
            host_snapshot.restore(snapshot, tmp_path / field)
        assert not (tmp_path / field).exists()

    # Re-hashing a modified database file alone cannot cover a history edit.
    with closing(sqlite3.connect(snapshot / host_snapshot.MEMORY)) as db, db:
        db.execute("UPDATE shared_revisions SET content='modified' WHERE key='forgotten-key'")
    manifest["files"]["mnemosyne.db"] = host_snapshot._file_hash(snapshot / host_snapshot.MEMORY)
    manifest_path.write_text(json.dumps(manifest), encoding="utf-8")
    with pytest.raises(ValueError, match="history differ"):
        host_snapshot.restore(snapshot, tmp_path / "corrupt")
    assert not (tmp_path / "corrupt").exists()


def test_snapshot_accepts_equivalent_live_index_among_candidates(tmp_path):
    root = tmp_path / "data"
    original, _ = _embedded_snapshot_store(root)
    with closing(sqlite3.connect(original)) as db, db:
        db.executescript("""
            DROP INDEX live_key;
            CREATE UNIQUE INDEX renamed ON shared_revisions(key)
                where ("superseded_at" is
                       null);
            CREATE UNIQUE INDEX unrelated ON shared_revisions(key) WHERE version=2;
        """)
    host_snapshot.snapshot(root, tmp_path / "archive", tmp_path / "lock", timeout=2)
    host_snapshot.restore(tmp_path / "archive", tmp_path / "restored")


@pytest.mark.parametrize("predicate", [
    "superseded_at IS NOT NULL",
    "superseded_at IS NULL AND version > 1",
    "superseded_at IS NULL OR version > 2",
    "version = 1 /* WHERE superseded_at IS NULL */",
])
def test_snapshot_and_restore_reject_wrong_live_index(tmp_path, predicate):
    root = tmp_path / "data"
    original, _ = _embedded_snapshot_store(root)
    archive = tmp_path / "archive"
    host_snapshot.snapshot(root, archive, tmp_path / "lock", timeout=2)
    for db_path in (original, archive / host_snapshot.MEMORY):
        with closing(sqlite3.connect(db_path)) as db, db:
            db.execute("DROP INDEX live_key")
            db.execute(f"CREATE UNIQUE INDEX live_key ON shared_revisions(key) WHERE {predicate}")
    with pytest.raises(ValueError, match="revision key constraints"):
        host_snapshot.snapshot(root, tmp_path / "bad", tmp_path / "lock", timeout=2)
    assert not (tmp_path / "bad").exists()

    # A changed file checksum must not mask the missing constraint on restore.
    manifest_path = archive / "manifest.json"
    manifest = json.loads(manifest_path.read_bytes())
    manifest["files"]["mnemosyne.db"] = host_snapshot._file_hash(archive / host_snapshot.MEMORY)
    manifest_path.write_text(json.dumps(manifest), encoding="utf-8")
    with pytest.raises(ValueError, match="revision key constraints"):
        host_snapshot.restore(archive, tmp_path / "restored")
    assert not (tmp_path / "restored").exists()


@pytest.mark.parametrize("error", ["missing", "both", "wal", "incomplete", "duplicate", "stale", "target", "owner"])
def test_snapshot_rejects_ambiguous_or_broken_revision_layouts(tmp_path, error):
    root = tmp_path / "data"
    default_db, keys_db = _embedded_snapshot_store(root)
    if error == "both":
        keys_db.touch()
    elif error == "wal":
        keys_db.with_name(keys_db.name + "-wal").touch()
    else:
        sql = {
            "missing": "DROP TABLE shared_revisions",
            "incomplete": "DROP TABLE shared_revisions; CREATE TABLE shared_revisions(key TEXT)",
            "duplicate": """DROP INDEX live_key; UPDATE shared_revisions SET superseded_at=NULL,
                            current_memory_id='old' WHERE key='test-key' AND version=1""",
            "stale": """INSERT INTO shared_revisions(key,version,superseded_at)
                        VALUES('test-key',3,'2026-01-03')""",
            "target": "UPDATE shared_revisions SET current_memory_id=NULL WHERE key='test-key'",
            "owner": "UPDATE shared_revisions SET owned_memory_id=NULL WHERE key='test-key'",
        }[error]
        with closing(sqlite3.connect(default_db)) as db, db:
            db.executescript(sql)
    with pytest.raises(ValueError):
        host_snapshot.snapshot(root, tmp_path / "reject", tmp_path / "lock", timeout=2)
    assert not (tmp_path / "reject").exists()
