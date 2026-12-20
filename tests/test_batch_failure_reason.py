"""Bounded, privacy-safe ``reason=`` in the mnemosyne_batch failure log."""

import contextlib
import json
import logging
import sqlite3

import pytest

import mnemosyne.batch_tool as batch_tool
from mnemosyne.batch_tool import (
    BatchOperationError,
    _batch_failure_reason,
    apply_beam_batch,
    validate_batch_operations,
)
from mnemosyne.core.beam import BeamMemory
from mnemosyne.core.filters import WritePolicySnapshot

ALLOWED_REASONS = frozenset({
    "memory_not_found", "write_policy_rejected",
    "sqlite_integrity", "sqlite_operational", "sqlite_database", "internal_error",
})
CANARY = "/private/secret/canary-7f3a\nmultiline"


def _failure_records(caplog):
    return [r for r in caplog.records if r.getMessage().startswith("mnemosyne_batch failed")]


def _single_failure(caplog):
    records = _failure_records(caplog)
    assert len(records) == 1
    r = records[0]
    assert r.levelno == logging.ERROR
    assert r.exc_info is None and r.exc_text is None and r.stack_info is None
    return r


@pytest.mark.parametrize(
    ("exc", "expected"),
    [
        (BatchOperationError("memory_not_found"), "memory_not_found"),
        (BatchOperationError("write_policy_rejected"), "write_policy_rejected"),
        (sqlite3.IntegrityError(CANARY), "sqlite_integrity"),
        (sqlite3.OperationalError(CANARY), "sqlite_operational"),
        (sqlite3.DatabaseError(CANARY), "sqlite_database"),
        (RuntimeError(CANARY), "internal_error"),
        (sqlite3.ProgrammingError(CANARY), "internal_error"),
        (sqlite3.Error(CANARY), "internal_error"),
        (BatchOperationError(), "internal_error"),
        (BatchOperationError(CANARY), "internal_error"),
        (BatchOperationError("memory_not_found", CANARY), "internal_error"),
        (BatchOperationError(["memory_not_found"]), "internal_error"),
        (BatchOperationError(b"memory_not_found"), "internal_error"),
        (BatchOperationError("memory_not_found "), "internal_error"),
        (type("_SubOp", (BatchOperationError,), {})("memory_not_found"), "internal_error"),
        (type("_SubInt", (sqlite3.IntegrityError,), {})(CANARY), "internal_error"),
        (type("_SubOps", (sqlite3.OperationalError,), {})(CANARY), "internal_error"),
        (type("_SubDb", (sqlite3.DatabaseError,), {})(CANARY), "internal_error"),
    ],
)
def test_classifier_maps_exact_trusted_shapes(exc, expected):
    reason = _batch_failure_reason(exc)
    assert reason == expected and reason in ALLOWED_REASONS


def test_classifier_ignores_hostile_exception_and_arg_overrides():
    calls = []

    class SpoofClass(RuntimeError):
        __class__ = property(lambda self: (calls.append("class"), sqlite3.IntegrityError)[1])  # type: ignore[assignment]

    class SpoofArgs(BatchOperationError):
        args = property(lambda self: (calls.append("args"), ("memory_not_found",))[1])  # type: ignore[assignment]

    class ExplodingStr(str):
        def __hash__(self): raise RuntimeError("hash must not run")
        def __eq__(self, other): raise RuntimeError("eq must not run")

    class Meta(type):
        def __hash__(cls): calls.append("hash"); return hash(sqlite3.IntegrityError)
        def __eq__(cls, other): calls.append("eq"); return True

    class Hostile(Exception, metaclass=Meta):
        def __str__(self): calls.append("str"); return CANARY
        def __repr__(self): calls.append("repr"); return CANARY

    class Weird(Exception):
        def __getattribute__(self, name): raise RuntimeError("attribute access must not run")

    for exc in (SpoofClass(CANARY), SpoofArgs(), BatchOperationError(ExplodingStr("memory_not_found")), Hostile(CANARY), Weird()):
        assert _batch_failure_reason(exc) == "internal_error"
    assert calls == []


@pytest.mark.parametrize(
    ("raised", "normalized", "idx", "act", "reason"),
    [
        (BatchOperationError("memory_not_found"), [{"index": 0, "action": "forget", "payload": {"memory_id": CANARY}}], 0, "forget", "memory_not_found"),
        (BatchOperationError("write_policy_rejected"), [{"index": 0, "action": "remember", "payload": {"content": CANARY}}], 0, "remember", "write_policy_rejected"),
        (sqlite3.IntegrityError(CANARY), [{"index": 0, "action": "forget", "payload": {}}], 0, "forget", "sqlite_integrity"),
        (sqlite3.OperationalError(CANARY), [{"index": 0, "action": "forget", "payload": {}}], 0, "forget", "sqlite_operational"),
        (sqlite3.DatabaseError(CANARY), [{"index": 0, "action": "forget", "payload": {}}], 0, "forget", "sqlite_database"),
        (RuntimeError(CANARY), [{"index": 0, "action": "forget", "payload": {}}], 0, "forget", "internal_error"),
        (BatchOperationError(CANARY), [{"index": 0, "action": "forget", "payload": {}}], 0, "forget", "internal_error"),
        (sqlite3.IntegrityError(CANARY), [{"index": CANARY, "action": CANARY, "payload": {}}], None, None, "sqlite_integrity"),
    ],
)
def test_log_redacts_untrusted_text_and_keeps_response_contract(monkeypatch, caplog, raised, normalized, idx, act, reason):
    monkeypatch.setattr(batch_tool, "_deferred_commits", lambda *_a, **_k: contextlib.nullcontext())
    monkeypatch.setattr(batch_tool, "_apply_one", lambda *_a, **_k: (_ for _ in ()).throw(raised))
    with caplog.at_level(logging.ERROR, logger="mnemosyne.batch_tool"):
        result = apply_beam_batch(type("_Stub", (), {"conn": None})(), normalized)

    assert result == {"status": "error", "error": "batch_failed", "failed_index": idx, "action": act}
    record = _single_failure(caplog)
    assert record.getMessage() == f"mnemosyne_batch failed at index={idx} action={act} reason={reason}"
    assert record.args == (idx, act, reason)
    for forbidden in (CANARY, "canary", "Error", "Traceback", "sqlite3", "BatchOperation"):
        assert forbidden not in caplog.text and forbidden not in json.dumps(result)


@pytest.mark.parametrize(
    ("case", "extra_ops", "expected", "forbidden"),
    [
        ("forget_missing", lambda t: [{"action": "forget", "memory_id": t}, {"action": "forget", "memory_id": "missing-id"}], (2, "forget", "memory_not_found"), ["missing-id"]),
        ("update_missing", lambda _t: [{"action": "update", "memory_id": "missing-id", "content": "x"}], (1, "update", "memory_not_found"), ["missing-id"]),
        ("write_policy", lambda t: [{"action": "update", "memory_id": t, "content": "ISSUE821 rejected"}], (1, "update", "write_policy_rejected"), ["ISSUE821"]),
        ("sqlite_integrity", lambda t: [{"action": "forget", "memory_id": t}], (1, "forget", "sqlite_integrity"), ["forced private failure"]),
        ("sqlite_operational", lambda t: [{"action": "forget", "memory_id": t}], (1, "forget", "sqlite_operational"), ["annotations"]),
        ("unexpected", lambda t: [{"action": "forget", "memory_id": t}], (1, "forget", "internal_error"), ["canary", "RuntimeError"]),
    ],
)
def test_real_batch_failure_logs_reason_and_rolls_back(tmp_path, caplog, monkeypatch, case, extra_ops, expected, forbidden):
    beam = BeamMemory(session_id="owner", db_path=tmp_path / "batch-reason.db")
    target_id = beam.remember("seed target")
    before = {r[0] for r in beam.conn.execute("SELECT id FROM working_memory")}
    kwargs = {}
    if case == "write_policy":
        kwargs["write_policy"] = WritePolicySnapshot((r"^ISSUE821",), "strict")
    elif case == "sqlite_integrity":
        beam.conn.execute("CREATE TRIGGER block_del BEFORE DELETE ON working_memory BEGIN SELECT RAISE(ABORT, 'forced private failure'); END")
        beam.conn.commit()
    elif case == "sqlite_operational":
        beam.conn.execute("DROP TABLE annotations")
        beam.conn.commit()
    elif case == "unexpected":
        monkeypatch.setattr(beam, "forget_working", lambda _mid: (_ for _ in ()).throw(RuntimeError(CANARY)))

    ops = [{"action": "remember", "content": "rollback"}, *extra_ops(target_id)]
    with caplog.at_level(logging.ERROR, logger="mnemosyne.batch_tool"):
        result = apply_beam_batch(beam, validate_batch_operations(ops), **kwargs)

    idx, action, reason = expected
    assert result == {"status": "error", "error": "batch_failed", "failed_index": idx, "action": action}
    assert _single_failure(caplog).getMessage() == f"mnemosyne_batch failed at index={idx} action={action} reason={reason}"
    for text in [target_id, *forbidden]:
        assert text not in caplog.text
    assert {r[0] for r in beam.conn.execute("SELECT id FROM working_memory")} == before
    assert beam.get(target_id)["content"] == "seed target"
    assert beam.conn.in_transaction is False


def test_real_batch_success_logs_no_failure(tmp_path, caplog):
    beam = BeamMemory(session_id="owner", db_path=tmp_path / "batch-reason.db")
    with caplog.at_level(logging.DEBUG, logger="mnemosyne.batch_tool"):
        result = apply_beam_batch(beam, validate_batch_operations([{"action": "remember", "content": "ok batch"}]))
    assert result["status"] == "ok"
    assert _failure_records(caplog) == []
