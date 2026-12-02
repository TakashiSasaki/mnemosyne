"""Regression tests for v4.0.0 KG extraction transactions, session_id
forwarding, and single-pass extraction caching.
"""

import logging
import sqlite3
from unittest.mock import patch

import mnemosyne.core.extraction as ext_mod
from mnemosyne.core.beam import BeamMemory, _deferred_commits
from mnemosyne.core.episodic_graph import EpisodicGraph, Fact
from mnemosyne.core.memory import Mnemosyne
from mnemosyne.core.triples import TripleStore


def _isolate_env(monkeypatch, tmp_path):
    monkeypatch.setenv("HOME", str(tmp_path / "home"))
    monkeypatch.setenv("HERMES_HOME", str(tmp_path / "hermes"))
    monkeypatch.setenv("XDG_DATA_HOME", str(tmp_path / "xdg_data"))
    monkeypatch.setenv("XDG_CONFIG_HOME", str(tmp_path / "xdg_config"))
    monkeypatch.setenv("XDG_CACHE_HOME", str(tmp_path / "xdg_cache"))
    monkeypatch.setenv("MNEMOSYNE_DATA_DIR", str(tmp_path / "mnemosyne_data"))
    monkeypatch.setenv(
        "MNEMOSYNE_DB_PATH", str(tmp_path / "mnemosyne_data" / "mnemosyne.db")
    )
    monkeypatch.setenv(
        "SHARED_DB_PATH", str(tmp_path / "mnemosyne_data" / "shared.db")
    )
    monkeypatch.setenv("MNEMOSYNE_DISABLE_EMBEDDINGS", "1")
    monkeypatch.setenv("MNEMOSYNE_EMBEDDING_BACKEND", "none")


def test_mnemosyne_and_beam_remember_store_kg_triples_parity(
    monkeypatch, tmp_path, caplog
):
    """Both BeamMemory.remember and Mnemosyne.remember must persist synthetic
    EN/JA KG triples into the bank DB without SQLITE_BUSY / database is locked.
    """
    _isolate_env(monkeypatch, tmp_path)
    ext_mod._EXTRACT_CACHE._store.clear()

    synthetic_facts = [
        "User works on Project Alpha",
        "ユーザーは東京に在住している",
    ]
    synthetic_triples = [
        ("User", "works_on", "Project Alpha"),
        ("ユーザー", "lives_in", "東京"),
    ]

    beam_db = tmp_path / "beam_direct.db"
    facade_db = tmp_path / "facade.db"

    with caplog.at_level(logging.DEBUG, logger="mnemosyne.core.beam"):
        with patch.object(
            ext_mod,
            "_extract_facts_impl",
            return_value=(synthetic_facts, synthetic_triples),
        ):
            beam = BeamMemory(db_path=beam_db, session_id="sess-parity")
            beam.remember(
                "I work on Project Alpha. 私は東京に住んでいます。",
                extract=True,
            )

            mem = Mnemosyne(db_path=facade_db, session_id="sess-parity")
            mem.remember(
                "I work on Project Alpha. 私は東京に住んでいます。",
                extract=True,
            )

    assert "database is locked" not in caplog.text
    assert "SQLITE_BUSY" not in caplog.text

    beam_triples = TripleStore(db_path=beam_db).query()
    facade_triples = TripleStore(db_path=facade_db).query()

    beam_spo = {(t["subject"], t["predicate"], t["object"]) for t in beam_triples}
    facade_spo = {(t["subject"], t["predicate"], t["object"]) for t in facade_triples}

    assert beam_spo == set(synthetic_triples)
    assert facade_spo == set(synthetic_triples)


def test_kg_triples_rollback_on_outer_transaction_failure(monkeypatch, tmp_path):
    """If an outer _deferred_commits transaction fails after _store_kg_triples,
    no KG triples may remain committed in the bank DB.
    """
    _isolate_env(monkeypatch, tmp_path)
    ext_mod._EXTRACT_CACHE._store.clear()

    db_path = tmp_path / "rollback.db"
    mem = Mnemosyne(db_path=db_path, session_id="sess-rollback")

    synthetic_triples = [("User", "uses", "SQLite")]
    with patch.object(
        ext_mod,
        "_extract_facts_impl",
        return_value=(["User uses SQLite"], synthetic_triples),
    ):
        try:
            with _deferred_commits(mem.conn, immediate=True):
                mem.remember("I use SQLite.", extract=True)
                raise RuntimeError("simulated outer failure")
        except RuntimeError:
            pass

    kg = TripleStore(db_path=db_path)
    assert kg.query() == []


def test_kg_triples_no_duplicate_active_rows_on_reingest(monkeypatch, tmp_path):
    """Re-ingesting the same (subject, predicate, object) must not leave
    duplicate active triples in TripleStore.query().
    """
    _isolate_env(monkeypatch, tmp_path)
    ext_mod._EXTRACT_CACHE._store.clear()

    db_path = tmp_path / "dedup.db"
    mem = Mnemosyne(db_path=db_path, session_id="sess-dedup")

    with patch.object(
        ext_mod,
        "_extract_facts_impl",
        return_value=(["User prefers dark mode"], [("User", "prefers", "dark mode")]),
    ):
        mem.remember("First mention: I prefer dark mode.", extract=True)
        mem.remember("Second mention: I prefer dark mode.", extract=True)

    active = TripleStore(db_path=db_path).query(subject="User", predicate="prefers")
    assert len(active) == 1
    assert active[0]["object"] == "dark mode"


def test_ingest_graph_and_veracity_forwards_session_id(monkeypatch, tmp_path):
    """BeamMemory._ingest_graph_and_veracity must forward self.session_id to
    episodic_graph.store_fact rather than falling back to 'default'.
    """
    _isolate_env(monkeypatch, tmp_path)
    ext_mod._EXTRACT_CACHE._store.clear()

    db_path = tmp_path / "session_fwd.db"
    mem = Mnemosyne(db_path=db_path, session_id="sess-custom-99")
    mem.remember("Alice is an engineer.", extract=False)

    rows = mem.beam.conn.execute(
        "SELECT session_id, subject, predicate, object FROM facts"
    ).fetchall()
    assert rows
    assert all(row[0] == "sess-custom-99" for row in rows)


def test_episodic_graph_store_fact_legacy_default_session(tmp_path):
    """Direct EpisodicGraph.store_fact(fact, memory_id) without session_id
    must preserve its legacy 'default' session_id default.
    """
    conn = sqlite3.connect(str(tmp_path / "legacy_graph.db"))
    graph = EpisodicGraph(conn=conn)
    fact = Fact(
        id="fact_legacy_1",
        subject="Bob",
        predicate="is",
        object="designer",
        timestamp="2026-01-01T00:00:00",
        confidence=0.8,
    )
    graph.store_fact(fact, "mem_legacy_1")
    row = conn.execute(
        "SELECT session_id FROM facts WHERE fact_id = ?", ("fact_legacy_1",)
    ).fetchone()
    conn.close()
    assert row is not None
    assert row[0] == "default"


def test_remember_extract_runs_single_llm_pass_and_keeps_unscoped_fresh(
    monkeypatch, tmp_path
):
    """remember(extract=True) must call _extract_facts_impl only once for both
    facts and KG triples, while direct extract_facts() outside the scope
    remains uncached across independent calls.
    """
    _isolate_env(monkeypatch, tmp_path)
    ext_mod._EXTRACT_CACHE._store.clear()

    calls = 0

    def fake_impl(text):
        nonlocal calls
        calls += 1
        return (
            ["User lives in Tokyo"],
            [("User", "lives_in", "Tokyo")],
        )

    db_path = tmp_path / "single_pass.db"
    mem = Mnemosyne(db_path=db_path, session_id="sess-single")

    with patch.object(ext_mod, "_extract_facts_impl", side_effect=fake_impl):
        mem.remember("I live in Tokyo.", extract=True)
        assert calls == 1

        # Direct extract_facts() outside scoped_extract_cache() must not
        # serve stale cached entries.
        ext_mod.extract_facts("I live in Tokyo.")
        assert calls == 2


def test_remember_extract_handles_impl_exception_gracefully(monkeypatch, tmp_path):
    """If _extract_facts_impl raises, remember(extract=True) must still succeed
    and store the memory without raising.
    """
    _isolate_env(monkeypatch, tmp_path)
    ext_mod._EXTRACT_CACHE._store.clear()

    db_path = tmp_path / "err.db"
    mem = Mnemosyne(db_path=db_path, session_id="sess-err")

    with patch.object(
        ext_mod, "_extract_facts_impl", side_effect=RuntimeError("boom")
    ):
        mem_id = mem.remember("Fallback memory content.", extract=True)

    assert mem_id
    assert TripleStore(db_path=db_path).query() == []
