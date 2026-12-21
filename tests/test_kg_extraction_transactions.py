"""Regression tests for host KG extraction transactions, session_id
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
            return_value=(synthetic_facts, synthetic_triples, True),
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
        return_value=(["User uses SQLite"], synthetic_triples, True),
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
        return_value=(["User prefers dark mode"], [("User", "prefers", "dark mode")], True),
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
            True,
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


def test_scoped_extraction_isolates_results_and_retries_unsuccessful_tier_chains():
    text = "Scoped extraction must not poison later writes"
    triples = [("Arden", "inspects", "greenhouse")]
    with patch.object(
        ext_mod, "_extract_facts_impl",
        side_effect=[([], [], False), (["Fact"], triples, True)],
    ) as impl:
        with ext_mod.scoped_extract_cache():
            assert ext_mod.extract_facts_safe(text) == []
            assert ext_mod.extract_triples_for_beam(text) == []
            assert impl.call_count == 1
        with ext_mod.scoped_extract_cache():
            for _ in range(3):
                facts, relations = ext_mod.extract_facts_with_triples(text)
                assert facts == ["Fact"]
                assert relations == [("Arden", "inspects", "greenhouse")]
                facts.clear()
                relations.clear()
            assert impl.call_count == 2
    assert ext_mod._EXTRACT_CACHE.get(text) is None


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
    ) as mock_impl:
        mem_id = mem.remember("Fallback memory content.", extract=True)

    assert mem_id
    assert mock_impl.call_count == 1
    assert TripleStore(db_path=db_path).query() == []


def test_store_kg_triples_rollback_on_partial_failure_mnemosyne_and_beam(
    monkeypatch, tmp_path, caplog
):
    """If a later triple in _store_kg_triples fails INSERT (e.g. object=None),
    prior UPDATE (valid_until) and prior INSERTs in that batch must roll back
    for both Mnemosyne.remember and bare BeamMemory.remember.
    """
    _isolate_env(monkeypatch, tmp_path)
    ext_mod._EXTRACT_CACHE._store.clear()

    for label, cls, db_name in [
        ("mnemosyne", Mnemosyne, "facade_partial_fail.db"),
        ("beam", BeamMemory, "beam_partial_fail.db"),
    ]:
        db_path = tmp_path / db_name
        TripleStore(db_path=db_path).add(
            "User", "lives_in", "London", valid_from="2026-01-01", source="seed"
        )

        failing_triples = [
            ("User", "works_on", "Project Alpha"),
            ("User", "lives_in", None),
        ]
        with caplog.at_level(logging.DEBUG, logger="mnemosyne.core.beam"):
            with patch.object(
                ext_mod,
                "_extract_facts_impl",
                return_value=(["User lives in London"], failing_triples, True),
            ):
                store = cls(db_path=db_path, session_id=f"sess-{label}")
                mem_id = store.remember(
                    "I work on Project Alpha and live somewhere.",
                    extract=True,
                )

        assert mem_id
        conn = store.conn
        assert not conn.in_transaction
        assert not conn._defer_commit

        active = TripleStore(db_path=db_path).query()
        active_spo = {(t["subject"], t["predicate"], t["object"]) for t in active}
        assert active_spo == {("User", "lives_in", "London")}
        assert active[0]["valid_until"] is None

    assert "database is locked" not in caplog.text
    assert "SQLITE_BUSY" not in caplog.text


def test_store_kg_triples_multi_triple_supersede_success(monkeypatch, tmp_path):
    """Successful multi-triple batch supersedes prior (subject, predicate) and
    commits all new triples for both BeamMemory.remember and Mnemosyne.remember.
    """
    _isolate_env(monkeypatch, tmp_path)
    ext_mod._EXTRACT_CACHE._store.clear()

    for label, cls, db_name in [
        ("mnemosyne", Mnemosyne, "facade_multi_ok.db"),
        ("beam", BeamMemory, "beam_multi_ok.db"),
    ]:
        db_path = tmp_path / db_name
        TripleStore(db_path=db_path).add(
            "User", "lives_in", "London", valid_from="2026-01-01", source="seed"
        )

        new_triples = [
            ("User", "lives_in", "Tokyo"),
            ("User", "works_on", "Project Alpha"),
        ]
        with patch.object(
            ext_mod,
            "_extract_facts_impl",
            return_value=(["User moved to Tokyo"], new_triples, True),
        ):
            store = cls(db_path=db_path, session_id=f"sess-ok-{label}")
            store.remember("I moved to Tokyo and work on Project Alpha.", extract=True)

        active = TripleStore(db_path=db_path).query()
        active_spo = {(t["subject"], t["predicate"], t["object"]) for t in active}
        assert active_spo == set(new_triples)

        hist = TripleStore(db_path=db_path).query(
            subject="User", predicate="lives_in", as_of="2026-01-02"
        )
        assert len(hist) == 1
        assert hist[0]["object"] == "London"
        assert hist[0]["valid_until"] is not None


def test_store_kg_triples_preserves_caller_transaction_state_on_failure(
    monkeypatch, tmp_path
):
    """When called inside an active caller transaction, a failing
    _store_kg_triples batch must roll back only its savepoint and preserve
    the caller's open transaction and prior writes.
    """
    from mnemosyne.core.beam import _store_kg_triples

    _isolate_env(monkeypatch, tmp_path)
    db_path = tmp_path / "caller_txn.db"
    TripleStore(db_path=db_path).add(
        "User", "lives_in", "London", valid_from="2026-01-01", source="seed"
    )
    mem = Mnemosyne(db_path=db_path, session_id="sess-caller")

    with _deferred_commits(mem.conn, immediate=True):
        mem.remember("Caller prior memory", extract=False)
        assert mem.conn.in_transaction is True
        assert mem.conn._defer_commit is True

        written = _store_kg_triples(
            mem.beam,
            [("User", "works_on", "Project Alpha"), ("User", "lives_in", None)],
            source="llm_extraction",
        )
        assert written == 0
        assert mem.conn.in_transaction is True
        assert mem.conn._defer_commit is True

    assert mem.conn.in_transaction is False
    assert mem.conn._defer_commit is False
    active = TripleStore(db_path=db_path).query()
    assert {(t["subject"], t["predicate"], t["object"]) for t in active} == {
        ("User", "lives_in", "London")
    }
    rows = mem.beam.conn.execute(
        "SELECT content FROM working_memory WHERE session_id = ?",
        ("sess-caller",),
    ).fetchall()
    assert [r[0] for r in rows] == ["Caller prior memory"]


def test_scoped_extract_cache_caches_error_within_call_and_retries_next_remember(
    monkeypatch, tmp_path
):
    """On _extract_facts_impl failure inside remember(extract=True),
    extract_facts_safe catches it and extract_triples_for_beam must not
    re-invoke _extract_facts_impl (call_count == 1). The next independent
    remember() must retry.
    """
    _isolate_env(monkeypatch, tmp_path)
    ext_mod._EXTRACT_CACHE._store.clear()

    calls = 0

    def flaky_impl(text):
        nonlocal calls
        calls += 1
        if calls == 1:
            raise RuntimeError("transient llm outage")
        return (["User likes Rust"], [("User", "likes", "Rust")], True)

    db_path = tmp_path / "retry_after_err.db"
    mem = Mnemosyne(db_path=db_path, session_id="sess-retry")

    with patch.object(ext_mod, "_extract_facts_impl", side_effect=flaky_impl):
        mem.remember("I like Rust.", extract=True)
        assert calls == 1
        assert TripleStore(db_path=db_path).query() == []

        mem.remember("I like Rust.", extract=True)
        assert calls == 2
        active = TripleStore(db_path=db_path).query()
        assert {(t["subject"], t["predicate"], t["object"]) for t in active} == {
            ("User", "likes", "Rust")
        }


def test_scoped_extract_cache_nested_and_thread_local_isolation():
    """Nested scoped_extract_cache shares the same-call error sentinel, while
    another thread's scoped_extract_cache remains isolated.
    """
    import threading

    ext_mod._EXTRACT_CACHE._store.clear()
    calls_by_thread = {}
    barrier = threading.Barrier(2)
    thread_b_result = []

    def impl(text):
        tid = threading.get_ident()
        calls_by_thread[tid] = calls_by_thread.get(tid, 0) + 1
        if tid == main_tid:
            raise RuntimeError("main thread boom")
        return (["Fact B"], [("B", "has", "fact")], True)

    main_tid = threading.get_ident()

    def worker():
        barrier.wait(timeout=5)
        with ext_mod.scoped_extract_cache():
            thread_b_result.append(ext_mod.extract_triples_for_beam("shared text"))

    t = threading.Thread(target=worker)
    t.start()

    with patch.object(ext_mod, "_extract_facts_impl", side_effect=impl):
        with ext_mod.scoped_extract_cache():
            assert ext_mod.extract_facts_safe("shared text") == []
            with ext_mod.scoped_extract_cache():
                assert ext_mod.extract_triples_for_beam("shared text") == []
            barrier.wait(timeout=5)
            t.join(timeout=5)

    assert calls_by_thread[main_tid] == 1
    assert len(calls_by_thread) == 2
    assert thread_b_result == [[("B", "has", "fact")]]


def test_store_kg_triples_counts_only_admitted_writes(monkeypatch, tmp_path):
    """_store_kg_triples must not increment written when TripleStore.add()
    returns None due to write-policy filtering.
    """
    _isolate_env(monkeypatch, tmp_path)
    from mnemosyne.core.beam import _store_kg_triples

    db_path = tmp_path / "policy_count.db"
    beam = BeamMemory(db_path=db_path, session_id="sess-policy-count")

    triples = [
        ("User", "likes", "Python"),
        ("User", "has_secret", "DENIED_BY_POLICY"),
        ("User", "uses", "SQLite"),
    ]

    def selective_admit(subject, predicate, obj, *, policy=None):
        return obj != "DENIED_BY_POLICY"

    with patch("mnemosyne.core.triples._admit_triple_fields", side_effect=selective_admit):
        written = _store_kg_triples(beam, triples, "llm_extraction")

    assert written == 2
    active = TripleStore(db_path=db_path).query()
    assert {(t["subject"], t["predicate"], t["object"]) for t in active} == {
        ("User", "likes", "Python"),
        ("User", "uses", "SQLite"),
    }


def test_deferred_commits_retries_transient_sqlite_busy_for_kg_triples(
    monkeypatch, tmp_path
):
    """_deferred_commits(immediate=True) must retry BEGIN IMMEDIATE on
    transient SQLITE_BUSY and persist KG triples once the lock clears.
    """
    import threading
    import time
    from mnemosyne.core.beam import _store_kg_triples

    _isolate_env(monkeypatch, tmp_path)
    db_path = tmp_path / "busy_retry.db"
    beam = BeamMemory(db_path=db_path, session_id="sess-busy-retry")
    # Shorten busy_timeout so the first BEGIN IMMEDIATE attempt hits SQLITE_BUSY
    # while a concurrent writer holds the lock briefly (~80ms).
    beam.conn.execute("PRAGMA busy_timeout = 10")

    lock_acquired = threading.Event()
    release_lock = threading.Event()

    def hold_writer_lock():
        blocker = sqlite3.connect(str(db_path), timeout=0.01)
        try:
            blocker.execute("BEGIN IMMEDIATE")
            lock_acquired.set()
            time.sleep(0.08)
            blocker.rollback()
        finally:
            blocker.close()
            release_lock.set()

    t = threading.Thread(target=hold_writer_lock)
    t.start()
    assert lock_acquired.wait(timeout=5)

    try:
        written = _store_kg_triples(
            beam, [("User", "uses", "WAL")], "llm_extraction"
        )
    finally:
        release_lock.wait(timeout=5)
        t.join(timeout=5)

    assert written == 1
    active = TripleStore(db_path=db_path).query()
    assert {(t["subject"], t["predicate"], t["object"]) for t in active} == {
        ("User", "uses", "WAL")
    }


def test_store_kg_triples_warns_when_sqlite_busy_exhausted_without_double_llm(
    monkeypatch, tmp_path, caplog
):
    """When SQLITE_BUSY persists past bounded retries, solo BeamMemory.remember
    remains best-effort, logs a warning, and does not re-call _extract_facts_impl.
    """
    _isolate_env(monkeypatch, tmp_path)
    ext_mod._EXTRACT_CACHE._store.clear()

    db_path = tmp_path / "busy_exhausted.db"
    beam = BeamMemory(db_path=db_path, session_id="sess-busy-exhausted")
    TripleStore(db_path=db_path, conn=beam.conn)  # ensure triples table exists

    blocker = sqlite3.connect(str(db_path), timeout=0.01)
    llm_calls = 0

    def extract_once(text):
        nonlocal llm_calls
        llm_calls += 1
        return (["User likes Go"], [("User", "likes", "Go")], True)

    # Acquire the writer lock AFTER working_memory insert (so remember() reaches
    # _store_kg_triples) by hooking _store_kg_triples's busy_timeout + lock.
    from mnemosyne.core import beam as beam_mod
    real_store_kg = beam_mod._store_kg_triples

    def locked_store_kg(b, triples, source=""):
        b.conn.execute("PRAGMA busy_timeout = 5")
        blocker.execute("BEGIN IMMEDIATE")
        try:
            return real_store_kg(b, triples, source)
        finally:
            blocker.rollback()

    with caplog.at_level(logging.WARNING, logger="mnemosyne.core.beam"):
        with patch.object(ext_mod, "_extract_facts_impl", side_effect=extract_once), \
             patch.object(beam_mod, "_store_kg_triples", side_effect=locked_store_kg):
            mem_id = beam.remember("I like Go.", extract=True)

    blocker.close()
    assert mem_id is not None
    assert llm_calls == 1
    assert TripleStore(db_path=db_path).query() == []
    assert "_store_kg_triples: non-fatal failure" in caplog.text


def test_scoped_extract_cache_direct_call_reraises_and_wrapper_logs_once():
    """Direct extract_facts / extract_facts_with_triples after an exception in
    the same scoped_extract_cache must re-raise without re-invoking
    _extract_facts_impl, while safe wrappers record diagnostics at most once.
    """
    import pytest
    from mnemosyne.extraction.diagnostics import get_diagnostics

    ext_mod._EXTRACT_CACHE._store.clear()
    calls = 0

    def boom(text):
        nonlocal calls
        calls += 1
        raise RuntimeError("direct call failure")

    diag = get_diagnostics()
    wrapper_failures_before = diag.snapshot()["by_tier"]["wrapper"]["failures"]

    with patch.object(ext_mod, "_extract_facts_impl", side_effect=boom):
        with ext_mod.scoped_extract_cache():
            with pytest.raises(RuntimeError, match="direct call failure"):
                ext_mod.extract_facts("same input")
            with pytest.raises(RuntimeError, match="direct call failure"):
                ext_mod.extract_facts("same input")
            with pytest.raises(RuntimeError, match="direct call failure"):
                ext_mod.extract_facts_with_triples("same input")
            assert calls == 1

            # Safe wrappers share the same scoped error and record wrapper
            # diagnostics only once across extract_facts_safe + extract_triples_for_beam.
            assert ext_mod.extract_facts_safe("same input") == []
            assert ext_mod.extract_triples_for_beam("same input") == []
            assert calls == 1

    wrapper_failures_after = diag.snapshot()["by_tier"]["wrapper"]["failures"]
    assert wrapper_failures_after - wrapper_failures_before == 1


def test_safe_wrappers_handle_unhashable_inputs_without_raising(monkeypatch):
    """extract_facts_safe and extract_triples_for_beam must return [] without
    raising TypeError for unhashable list/dict inputs in both scoped and
    unscoped contexts, without cache leakage, while direct extract_facts
    preserves its existing failure semantics.
    """
    import pytest
    from mnemosyne.extraction.diagnostics import get_diagnostics

    ext_mod._EXTRACT_CACHE._store.clear()
    diag = get_diagnostics()
    calls = 0

    def fail_on_non_str(text):
        nonlocal calls
        calls += 1
        if not isinstance(text, str):
            raise AttributeError("non-str input")
        raise RuntimeError("str failure")

    with patch.object(ext_mod, "_extract_facts_impl", side_effect=fail_on_non_str):
        for bad_input in (["unhashable", "list"], {"unhashable": "dict"}):
            # Unscoped safe wrappers must never raise and must not pollute cache.
            assert ext_mod.extract_facts_safe(bad_input) == []
            assert ext_mod.extract_triples_for_beam(bad_input) == []
            assert len(ext_mod._EXTRACT_CACHE._store) == 0

            # Direct extract_facts preserves existing failure outside scope.
            with pytest.raises(AttributeError, match="non-str input"):
                ext_mod.extract_facts(bad_input)

            # Scoped safe wrappers must never raise TypeError from scope.get(text).
            with ext_mod.scoped_extract_cache():
                assert ext_mod.extract_facts_safe(bad_input) == []
                assert ext_mod.extract_triples_for_beam(bad_input) == []
                assert ext_mod._SCOPED_EXTRACT_CACHE.store == {}
                # Direct extract_facts inside scope still raises TypeError on unhashable.
                with pytest.raises(TypeError):
                    ext_mod.extract_facts(bad_input)
            assert getattr(ext_mod._SCOPED_EXTRACT_CACHE, "store", None) is None

        # Normal str in scoped cache: single _extract_facts_impl call, single
        # wrapper diagnostic, and a different exception is not suppressed.
        calls_before = calls
        failures_before = diag.snapshot()["by_tier"]["wrapper"]["failures"]
        with ext_mod.scoped_extract_cache():
            assert ext_mod.extract_facts_safe("normal str") == []
            assert ext_mod.extract_triples_for_beam("normal str") == []
            assert calls - calls_before == 1
            ext_mod._record_wrapper_failure_once(
                "normal str",
                ValueError("distinct exception"),
                "test_caller",
                "test_label",
            )
        failures_after = diag.snapshot()["by_tier"]["wrapper"]["failures"]
        assert failures_after - failures_before == 2


def test_deferred_commits_validates_max_attempts_preserving_state(
    monkeypatch, tmp_path
):
    """_deferred_commits must reject max_attempts < 1 with ValueError before
    mutating conn._defer_commit or caller-owned transaction state, while
    valid max_attempts >= 1 continues to work.
    """
    import pytest

    _isolate_env(monkeypatch, tmp_path)
    db_path = tmp_path / "max_attempts.db"
    beam = BeamMemory(db_path=db_path, session_id="sess-max-attempts")
    conn = beam.conn

    # 1. Fresh connection (no active transaction): 0 and -1 raise ValueError
    #    and preserve _defer_commit=False, in_transaction=False.
    for bad_max in (0, -1):
        assert conn.in_transaction is False
        assert conn._defer_commit is False
        with pytest.raises(ValueError, match="max_attempts must be >= 1"):
            with _deferred_commits(conn, immediate=True, max_attempts=bad_max):
                pass  # pragma: no cover
        assert conn.in_transaction is False
        assert conn._defer_commit is False

    # 2. Caller-owned transaction: 0 and -1 raise ValueError and preserve
    #    in_transaction=True, _defer_commit, and caller's uncommitted writes.
    conn.execute("CREATE TABLE IF NOT EXISTS caller_markers (id INTEGER PRIMARY KEY)")
    conn._real_commit()
    conn.execute("BEGIN")
    conn.execute("INSERT INTO caller_markers (id) VALUES (42)")
    assert conn.in_transaction is True
    for bad_max in (0, -1):
        with pytest.raises(ValueError, match="max_attempts must be >= 1"):
            with _deferred_commits(conn, immediate=True, max_attempts=bad_max):
                pass  # pragma: no cover
        assert conn.in_transaction is True
        assert conn._defer_commit is False
    conn._real_commit()
    rows = conn.execute("SELECT id FROM caller_markers").fetchall()
    assert [r[0] for r in rows] == [42]

    # 3. Valid minimum max_attempts=1 opens and commits normally.
    with _deferred_commits(conn, immediate=True, max_attempts=1):
        assert conn.in_transaction is True
        assert conn._defer_commit is True
        conn.execute("INSERT INTO caller_markers (id) VALUES (99)")
    assert conn.in_transaction is False
    assert conn._defer_commit is False
    rows = conn.execute("SELECT id FROM caller_markers ORDER BY id").fetchall()
    assert [r[0] for r in rows] == [42, 99]
