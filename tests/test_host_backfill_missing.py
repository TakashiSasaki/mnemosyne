"""Bounded, resumable repair of missing working embeddings."""

import fcntl
import json
import logging
import sqlite3
import sys
from contextlib import closing

import numpy as np
import pytest

from mnemosyne import host_backfill as job
from mnemosyne.core import beam, embeddings


@pytest.fixture
def store(tmp_path, monkeypatch):
    path = tmp_path / "notes.db"
    beam.init_beam(path)
    conn = beam._get_connection(path)
    if not beam._wm_vec_available(conn):
        pytest.skip("sqlite-vec unavailable")
    calls = []
    vector = np.eye(1, embeddings.EMBEDDING_DIM, dtype=np.float32)

    def embed(texts):
        assert not conn.in_transaction
        calls.extend(texts)
        return vector

    monkeypatch.setattr(embeddings, "_is_disabled", lambda: False)
    monkeypatch.setattr(embeddings, "embed", embed)

    def add(mid, *, until=None, superseded_by=None):
        conn.execute(
            "INSERT INTO working_memory(id, content, valid_until, superseded_by) VALUES (?,?,?,?)",
            (mid, "private text " + mid, until, superseded_by),
        )
        conn.commit()

    opts = dict(apply=True, state_dir=tmp_path / "state", lock_path=tmp_path / "maintenance")
    try:
        yield path, conn, calls, add, opts
    finally:
        conn.close()


def _indexed(conn):
    ids = {r[0] for r in conn.execute("SELECT memory_id FROM memory_embeddings")}
    assert ids == {r[0] for r in conn.execute(
        "SELECT w.id FROM working_memory w JOIN vec_working v ON v.rowid=w.rowid"
    )}
    return ids


def test_missing_is_active_only_bounded_and_repeatable(store):
    path, conn, calls, add, opts = store
    add("retired", superseded_by="new")
    add("expired", until="2000-01-01")
    add("new")
    add("later", until="2999-01-01")
    add("last")
    before = list(map(tuple, conn.execute("SELECT * FROM working_memory")))
    assert job.backfill_missing(path, limit=2)["selected"] == 2
    assert not calls and not _indexed(conn) and not opts["state_dir"].exists()
    assert job.backfill_missing(path, **opts, limit=2)["indexed"] == 2
    assert _indexed(conn) == {"new", "later"}
    assert job.backfill_missing(path, **opts, limit=2)["indexed"] == 1
    assert job.backfill_missing(path, **opts)["selected"] == 0
    assert calls == ["private text new", "private text later", "private text last"]
    assert _indexed(conn) == {"new", "later", "last"}
    assert before == list(map(tuple, conn.execute("SELECT * FROM working_memory")))
    assert conn.execute("SELECT count(*) FROM memory_validations").fetchone()[0] == 0


def test_generation_failure_stops_and_next_pass_advances_then_wraps(store, monkeypatch):
    path, conn, calls, add, opts = store
    for name in ("first", "second", "third"):
        add(name)

    def outage(texts):
        calls.extend(texts)
        raise RuntimeError("sensitive response")

    with monkeypatch.context() as patch:
        patch.setattr(embeddings, "embed", outage)
        assert job.backfill_missing(path, **opts)["status"] == "failed"
    assert calls == ["private text first"] and not _indexed(conn)
    assert job.backfill_missing(path, limit=2, **opts)["indexed"] == 2
    assert _indexed(conn) == {"second", "third"}
    assert job.backfill_missing(path, **opts)["indexed"] == 1
    assert calls[-1] == "private text first"
    assert _indexed(conn) == {"first", "second", "third"}


def test_lock_contention_and_no_maintenance_lock_during_inference(store, monkeypatch):
    path, conn, calls, add, opts = store
    add("one")
    embed = embeddings.embed
    with opts["lock_path"].open("w") as snapshot:
        fcntl.flock(snapshot, fcntl.LOCK_EX | fcntl.LOCK_NB)
        assert job.backfill_missing(path, **opts)["status"] == "busy"
        assert not calls
        fcntl.flock(snapshot, fcntl.LOCK_UN)

        def snapshot_during_embedding(texts):
            assert job.backfill_missing(path, **opts)["status"] == "busy"
            fcntl.flock(snapshot, fcntl.LOCK_EX | fcntl.LOCK_NB)
            return embed(texts)

        with monkeypatch.context() as patch:
            patch.setattr(embeddings, "embed", snapshot_during_embedding)
            assert job.backfill_missing(path, **opts)["status"] == "busy"
        assert not _indexed(conn) and not conn.in_transaction
    assert job.backfill_missing(path, **opts)["indexed"] == 1
    assert _indexed(conn) == {"one"}


@pytest.mark.parametrize("action", ["edit", "delete", "expire", "supersede", "indexed"])
def test_changed_while_generating_never_gets_stale_vector(store, monkeypatch, action):
    path, conn, calls, add, opts = store
    add("original")
    embed = embeddings.embed

    def mutate(texts):
        with closing(sqlite3.connect(path, timeout=0)) as other:
            beam._register_cjk_bigram(other)
            if action == "indexed":
                import sqlite_vec
                other.enable_load_extension(True)
                sqlite_vec.load(other)
                other.row_factory = sqlite3.Row
                v = np.eye(1, embeddings.EMBEDDING_DIM, k=1, dtype=np.float32)[0]
                beam._store_working_embedding(other, "original", v, strict_vec=True)
            else:
                other.execute({
                    "edit": "UPDATE working_memory SET content='edited'",
                    "delete": "DELETE FROM working_memory",
                    "expire": "UPDATE working_memory SET valid_until='2000-01-01'",
                    "supersede": "UPDATE working_memory SET superseded_by='future'",
                }[action])
            other.commit()
        return embed(texts)

    monkeypatch.setattr(embeddings, "embed", mutate)
    result = job.backfill_missing(path, **opts)
    assert result["skipped"] == 1 and not result["indexed"]
    assert result["status"] == "complete" and not conn.in_transaction
    if action == "indexed":
        assert _indexed(conn) == {"original"}
        assert json.loads(conn.execute("SELECT embedding_json FROM memory_embeddings").fetchone()[0])[1] == 1
    else:
        assert not _indexed(conn)


def test_cli_dry_run_failure_redaction_and_disabled_provider(store, monkeypatch, caplog):
    path, conn, calls, add, opts = store
    add("secret-id")
    caplog.set_level(logging.INFO)
    args = ["backfill", "--db", str(path), "--missing"]
    monkeypatch.setattr(sys, "argv", args)
    assert job.main() == 0 and not calls
    args.extend(["--state-dir", str(opts["state_dir"]), "--lock", str(opts["lock_path"]), "--apply"])
    with monkeypatch.context() as patch:
        patch.setattr(embeddings, "_is_disabled", lambda: True)
        assert job.main() == 0 and not calls
    with monkeypatch.context() as patch:
        def fail(texts):
            raise RuntimeError("sensitive response " + texts[0])
        patch.setattr(embeddings, "embed", fail)
        assert job.main() == 1
        assert not _indexed(conn)
    assert job.main() == 0 and _indexed(conn) == {"secret-id"}
    assert "secret-id" not in caplog.text and "sensitive response" not in caplog.text
    assert "private text" not in caplog.text


def test_no_api_when_only_quantized_copy_is_missing(store):
    path, conn, calls, add, opts = store
    add("present")
    assert job.backfill(path, "present", apply=True) == "indexed"
    conn.execute("DELETE FROM vec_working")
    conn.commit()
    calls.clear()
    assert job.backfill_missing(path, **opts)["selected"] == 0
    assert not calls
    assert beam.repair_vec_working(conn)["inserted"] == 1
    assert _indexed(conn) == {"present"}


@pytest.mark.parametrize("problem", ["empty", "zero", "nan", "dimension", "index"])
def test_failed_row_rolls_back_without_losing_prior_success(store, monkeypatch, problem):
    path, conn, calls, add, opts = store
    for name in ("success", "failure", "next"):
        add(name)
    embed = embeddings.embed
    insert = beam._wm_vec_upsert

    def response(texts):
        v = embed(texts).copy()
        if len(calls) == 2:
            if problem == "empty":
                return None
            if problem == "zero":
                v[:] = 0
            if problem == "nan":
                v[0, 0] = np.nan
            if problem == "dimension":
                return v[:, :-1]
        return v

    def upsert(db, mid, *args, **kwargs):
        if problem == "index" and mid == "failure":
            raise sqlite3.OperationalError("index unavailable")
        return insert(db, mid, *args, **kwargs)

    with monkeypatch.context() as patch:
        patch.setattr(embeddings, "embed", response)
        patch.setattr(beam, "_wm_vec_upsert", upsert)
        result = job.backfill_missing(path, **opts)
    assert result["status"] == "failed" and result["indexed"] == 1
    assert result["error"] == ("index" if problem == "index" else "generation")
    assert not conn.in_transaction and _indexed(conn) == {"success"}
    assert len(calls) == 2
    assert job.backfill_missing(path, **opts)["indexed"] == 2
    assert calls[-2:] == ["private text next", "private text failure"]
    assert _indexed(conn) == {"success", "failure", "next"}


def test_missing_database_and_invalid_options_never_create_store(tmp_path, monkeypatch):
    path = tmp_path / "absent.db"
    base = ["backfill", "--db", str(path), "--missing"]
    for extra in (["--memory-id", "a"], ["--limit", "0"], ["--apply"], ["--apply", "--lock", "a"]):
        monkeypatch.setattr(sys, "argv", base + extra)
        with pytest.raises(SystemExit) as exc:
            job.main()
        assert exc.value.code == 2
    monkeypatch.setattr(sys, "argv", base)
    assert job.main() == 1
    assert not path.exists()


def test_pass_needs_compatible_model_and_index_before_sending(store, monkeypatch):
    path, conn, calls, add, opts = store
    add("old")
    assert job.backfill(path, "old", apply=True) == "indexed"
    add("candidate")
    calls.clear()
    with monkeypatch.context() as patch:
        patch.setattr(embeddings, "_DEFAULT_MODEL", "a-different-model")
        assert job.backfill_missing(path, **opts)["error"] == "model_mismatch"
    with monkeypatch.context() as patch:
        patch.setattr(embeddings, "EMBEDDING_DIM", embeddings.EMBEDDING_DIM + 1)
        assert job.backfill_missing(path, **opts)["error"] == "index"
    assert _indexed(conn) == {"old"}
    assert not calls


def test_corrupt_cursor_and_shared_bridge_lock_do_not_block_repair(store):
    path, conn, calls, add, opts = store
    add("one")
    opts["state_dir"].mkdir()
    cursor = opts["state_dir"] / "cursor"
    cursor.write_text("incomplete")
    with opts["lock_path"].open("w") as bridge:
        fcntl.flock(bridge, fcntl.LOCK_SH | fcntl.LOCK_NB)
        assert job.backfill_missing(path, **opts)["indexed"] == 1
    assert cursor.read_text().isdigit()
    assert _indexed(conn) == {"one"}


def test_no_generation_on_idle_pass_and_revisit_a_prior_row(store):
    path, conn, calls, add, opts = store
    assert job.backfill_missing(path, **opts)["selected"] == 0
    add("early")
    add("late")
    assert job.backfill_missing(path, **opts)["indexed"] == 2
    beam._invalidate_working_embedding(conn, "early")
    conn.commit()
    assert job.backfill_missing(path, **opts)["indexed"] == 1
    assert len(calls) == 3 and calls[2] == calls[0]
    assert _indexed(conn) == {"early", "late"}
