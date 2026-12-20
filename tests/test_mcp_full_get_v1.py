"""Tests for the fork-specific internal mnemosyne.local/fullGetV1 MCP extension."""
from __future__ import annotations

import asyncio
import datetime as dt
import json
import logging
from types import SimpleNamespace
from unittest.mock import patch

import pytest

import mnemosyne.mcp_tools as mcp_tools
from mnemosyne.mcp_server import _build_mcp_server, _build_streamable_http_app
from mnemosyne.mcp_tools import _create_instance, get_tool_definitions, handle_tool_call


_META_KEY = "mnemosyne.local/fullGetV1"
_MAX_EXTRA_BYTES = 2 * 1024 * 1024


def _mcp_sdk_available() -> bool:
    try:
        import mcp  # noqa: F401
        return True
    except ImportError:
        return False


def _mcp_available() -> bool:
    try:
        import mcp  # noqa: F401
        import starlette  # noqa: F401
        return True
    except ImportError:
        return False


def _mock_mem(records_or_fn):
    fn = records_or_fn if callable(records_or_fn) else (lambda mid: records_or_fn.get(mid))
    return type("Mem", (), {"get": staticmethod(fn)})()


class _ExplodingStr:
    def __str__(self):
        raise RuntimeError("sensitive serialization failure")


def _parse_mcp_response(response):
    content_type = response.headers.get("content-type", "")
    if content_type.startswith("application/json"):
        return response.json()
    if content_type.startswith("text/event-stream"):
        for line in response.text.splitlines():
            if line.startswith("data:"):
                return json.loads(line[len("data:"):].strip())
        raise AssertionError(f"SSE response had no data payload: {response.text!r}")
    raise AssertionError(f"unexpected response content-type: {content_type!r}")


@pytest.fixture
def isolated_env(tmp_path, monkeypatch):
    data_dir = tmp_path / "data"
    home_dir = tmp_path / "home"
    hermes_dir = tmp_path / "hermes"
    mnemo_home = tmp_path / "mnemo"
    backup_dir = tmp_path / "backups"
    for d in (data_dir, home_dir, hermes_dir, mnemo_home, backup_dir):
        d.mkdir(parents=True, exist_ok=True)
    monkeypatch.setenv("HOME", str(home_dir))
    monkeypatch.setenv("HERMES_HOME", str(hermes_dir))
    monkeypatch.setenv("MNEMOSYNE_HOME", str(mnemo_home))
    monkeypatch.setenv("MNEMOSYNE_DATA_DIR", str(data_dir))
    monkeypatch.setenv("MNEMOSYNE_DB_PATH", str(data_dir / "mnemosyne.db"))
    monkeypatch.setenv("MNEMOSYNE_SHARED_DB_PATH", str(data_dir / "shared" / "mnemosyne.db"))
    monkeypatch.setenv("MNEMOSYNE_BACKUP_DIR", str(backup_dir))
    monkeypatch.setenv("MNEMOSYNE_NO_EMBEDDINGS", "1")
    monkeypatch.setenv("MNEMOSYNE_LLM_ENABLED", "false")
    monkeypatch.delenv("MNEMOSYNE_MCP_BANK", raising=False)
    monkeypatch.delenv("MNEMOSYNE_MCP_TOKEN", raising=False)
    monkeypatch.delenv("MNEMOSYNE_MCP_TOKENS", raising=False)
    monkeypatch.delenv("MNEMOSYNE_AUTHOR_ID", raising=False)
    monkeypatch.delenv("MNEMOSYNE_AUTHOR_TYPE", raising=False)
    monkeypatch.delenv("MNEMOSYNE_CHANNEL_ID", raising=False)
    return data_dir


def _get_on_call_tool():
    server = _build_mcp_server()
    entry = server.get_request_handler("tools/call")
    assert entry is not None
    return entry.handler


def _call_mcp_tool(name: str, arguments, meta=None):
    from mcp.types import CallToolRequestParams

    payload = {"name": name, "arguments": arguments}
    if meta is not None:
        payload["_meta"] = meta
    params = CallToolRequestParams.model_validate(payload)
    handler = _get_on_call_tool()
    return asyncio.run(handler(None, params))


class TestMcpSchemaAndLegacyCompatibility:
    def test_public_schema_and_tool_surface_unchanged(self):
        tools = get_tool_definitions()
        names = [t["name"] for t in tools]
        assert "mnemosyne_get" in names
        get_schema = next(t for t in tools if t["name"] == "mnemosyne_get")
        assert set(get_schema["input_schema"]["properties"]) == {"memory_id", "bank"}
        assert get_schema["input_schema"]["required"] == ["memory_id"]
        assert not any("fullGet" in json.dumps(t) for t in tools)

    @pytest.mark.skipif(not _mcp_sdk_available(), reason="mcp SDK not installed")
    def test_legacy_get_without_meta_has_no_result_meta_and_uses_handle_tool_call(self):
        with patch("mnemosyne.mcp_server.handle_tool_call", return_value={"status": "ok", "memory": {"id": "id1"}}) as mock_dispatch:
            res = _call_mcp_tool("mnemosyne_get", {"memory_id": "id1"})
        mock_dispatch.assert_called_once_with("mnemosyne_get", {"memory_id": "id1"})
        assert res.meta is None
        dumped = res.model_dump(by_alias=True, exclude_none=True)
        assert "_meta" not in dumped
        assert json.loads(res.content[0].text) == {"status": "ok", "memory": {"id": "id1"}}

    @pytest.mark.skipif(not _mcp_sdk_available(), reason="mcp SDK not installed")
    def test_arguments_pretending_to_be_meta_are_ignored(self, isolated_env):
        mem = _create_instance(bank="default")
        id1 = mem.remember("first memory", scope="global")
        id2 = mem.remember("second memory", scope="global")

        fake_args = {
            "memory_id": id1,
            "_meta": {_META_KEY: [id2]},
            _META_KEY: [id2],
        }
        res = _call_mcp_tool("mnemosyne_get", fake_args)
        assert res.meta is None
        assert "_meta" not in res.model_dump(by_alias=True, exclude_none=True)
        assert json.loads(res.content[0].text)["memory"]["id"] == id1

        direct = handle_tool_call("mnemosyne_get", fake_args)
        assert direct["status"] == "ok"
        assert direct["memory"]["id"] == id1
        assert _META_KEY not in direct

    @pytest.mark.skipif(not _mcp_sdk_available(), reason="mcp SDK not installed")
    def test_non_get_tool_ignores_full_get_meta(self):
        with patch("mnemosyne.mcp_server.handle_tool_call", return_value={"status": "ok"}) as mock_dispatch:
            res = _call_mcp_tool("mnemosyne_stats", {}, meta={_META_KEY: ["id2", "id3"]})
        mock_dispatch.assert_called_once_with("mnemosyne_stats", {})
        assert res.meta is None

    @pytest.mark.skipif(not _mcp_sdk_available(), reason="mcp SDK not installed")
    @pytest.mark.parametrize("tool_name", ["mnemosyne_stats", "mnemosyne_get"])
    @pytest.mark.parametrize("bad_args", [["bad"], "bad"])
    def test_non_extension_preserves_invalid_arguments_shape(self, tool_name, bad_args):
        handler = _get_on_call_tool()
        params = SimpleNamespace(name=tool_name, arguments=bad_args, meta={_META_KEY: ["id2"]})
        with patch("mnemosyne.mcp_server.handle_tool_call", return_value={"status": "ok"}) as mock_dispatch:
            res = asyncio.run(handler(None, params))
        mock_dispatch.assert_called_once_with(tool_name, bad_args)
        assert res.meta is None


@pytest.mark.skipif(not _mcp_sdk_available(), reason="mcp SDK not installed")
class TestValidationAndFallback:
    @pytest.mark.parametrize(
        "bad_meta",
        [
            {},
            {"other": ["id2"]},
            {_META_KEY: None},
            {_META_KEY: "id2"},
            {_META_KEY: {"0": "id2"}},
            {_META_KEY: []},
            {_META_KEY: [f"id-{i}" for i in range(2, 12)]},  # 10 items (> 9)
            {_META_KEY: [123]},
            {_META_KEY: [True]},
            {_META_KEY: [None]},
            {_META_KEY: ["id2", 456]},
            {_META_KEY: [""]},
            {_META_KEY: ["id2", ""]},
            {_META_KEY: ["x" * 257]},
            {_META_KEY: ["id2", "id2"]},  # duplicate
            {_META_KEY: ["id1", "id2"]},  # includes primary
        ],
    )
    def test_malformed_extra_meta_falls_back_to_ordinary_get(self, bad_meta):
        with patch("mnemosyne.mcp_server.handle_tool_call", return_value={"status": "ok", "memory": {"id": "id1"}}) as mock_dispatch:
            res = _call_mcp_tool("mnemosyne_get", {"memory_id": "id1"}, meta=bad_meta)
        mock_dispatch.assert_called_once_with("mnemosyne_get", {"memory_id": "id1"})
        assert res.meta is None
        assert json.loads(res.content[0].text) == {"status": "ok", "memory": {"id": "id1"}}

    @pytest.mark.parametrize("bad_primary", ["", None, 123, True, ["id1"], "x" * 257])
    def test_invalid_primary_id_skips_extension(self, bad_primary):
        with patch("mnemosyne.mcp_server.handle_tool_call", return_value={"error": "memory_id is required"}) as mock_dispatch:
            res = _call_mcp_tool("mnemosyne_get", {"memory_id": bad_primary}, meta={_META_KEY: ["id2"]})
        mock_dispatch.assert_called_once_with("mnemosyne_get", {"memory_id": bad_primary})
        assert res.meta is None

    def test_exact_256_char_id_is_accepted(self):
        id_256 = "k" * 256
        mock_mem = _mock_mem(lambda mid: {"id": mid, "content": f"c:{mid}", "metadata": None})
        with patch("mnemosyne.mcp_tools._create_instance", return_value=mock_mem) as create:
            res = _call_mcp_tool("mnemosyne_get", {"memory_id": "id1"}, meta={_META_KEY: [id_256]})
        create.assert_called_once()
        assert res.meta == {_META_KEY: [{"id": id_256, "status": "ok", "content": f"c:{id_256}", "metadata": None}]}


@pytest.mark.skipif(not _mcp_sdk_available(), reason="mcp SDK not installed")
class TestSingleConstructionOrderTypesAndSideEffects:
    def test_reuses_single_instance_for_10_ids_exact_order_and_no_side_effects(self, isolated_env):
        mem = _create_instance(bank="default")
        ids = []
        for idx in range(10):
            mid = mem.remember(
                f"content-{idx}",
                metadata={"idx": idx, "nullable": None},
                scope="global",
            )
            ids.append(mid)

        # Move one entry to episodic_memory to verify both working and episodic paths work.
        episodic_id = ids[4]
        row = mem.beam.conn.execute(
            "SELECT id, content, source, timestamp, session_id, importance, metadata_json, veracity, created_at, author_id, author_type, scope FROM working_memory WHERE id = ?",
            (episodic_id,),
        ).fetchone()
        mem.beam.conn.execute(
            """
            INSERT INTO episodic_memory (id, content, source, timestamp, session_id, importance, metadata_json, veracity, created_at, author_id, author_type, scope)
            VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
            """,
            tuple(row),
        )
        mem.beam.conn.execute("DELETE FROM working_memory WHERE id = ?", (episodic_id,))
        mem.beam.conn.commit()

        before_counts = {
            t: mem.beam.conn.execute(f"SELECT COUNT(*) FROM {t}").fetchone()[0]
            for t in ("working_memory", "episodic_memory")
        }
        before_recalls = mem.beam.conn.execute(
            "SELECT id, recall_count FROM working_memory"
        ).fetchall()

        # Request out of insertion order + include a missing ID in the middle.
        primary = ids[0]
        requested_extras = [ids[9], "missing-mid", ids[4], ids[2], ids[7], ids[1], ids[8], ids[3], ids[6]]

        calls = []
        real_create = mcp_tools._create_instance

        def spy_create(*args, **kwargs):
            inst = real_create(*args, **kwargs)
            calls.append(kwargs)
            return inst

        with patch("mnemosyne.mcp_tools._create_instance", side_effect=spy_create):
            res = _call_mcp_tool(
                "mnemosyne_get",
                {"memory_id": primary},
                meta={_META_KEY: requested_extras},
            )

        assert len(calls) == 1
        primary_body = json.loads(res.content[0].text)
        assert primary_body["status"] == "ok"
        assert primary_body["memory"]["id"] == primary
        assert primary_body["memory"]["content"] == "content-0"

        entries = res.meta[_META_KEY]
        assert [e["id"] for e in entries] == requested_extras
        for entry in entries:
            if entry["id"] == "missing-mid":
                assert entry == {"id": "missing-mid", "status": "not_found"}
            else:
                orig_idx = ids.index(entry["id"])
                assert set(entry.keys()) == {"id", "status", "content", "metadata"}
                assert entry["status"] == "ok"
                assert entry["content"] == f"content-{orig_idx}"
                assert isinstance(entry["metadata"], str)
                assert json.loads(entry["metadata"])["idx"] == orig_idx
                assert json.loads(entry["metadata"])["nullable"] is None

        # Pure read: zero side effects
        after_counts = {
            t: mem.beam.conn.execute(f"SELECT COUNT(*) FROM {t}").fetchone()[0]
            for t in ("working_memory", "episodic_memory")
        }
        after_recalls = mem.beam.conn.execute(
            "SELECT id, recall_count FROM working_memory"
        ).fetchall()
        assert after_counts == before_counts
        assert after_recalls == before_recalls

    def test_preserves_serialize_types_null_and_optional_metadata(self):
        when = dt.datetime(2026, 12, 20, 6, 30, 0, tzinfo=dt.timezone.utc)
        records = {
            "p": {"id": "p", "content": "primary", "metadata": None},
            "e_dict": {
                "id": "e_dict",
                "content": "dict-meta",
                "metadata": {
                    "when": when,
                    "empty": None,
                    "flag": True,
                    "num": 42,
                    "flt": 1.5,
                    "arr": [None, "x", 3],
                },
                "extra_col": "must-not-leak",
            },
            "e_null": {"id": "e_null", "content": "null-meta", "metadata": None},
            "e_absent": {"id": "e_absent", "content": "no-meta-key"},
            "e_str": {"id": "e_str", "content": "str-meta", "metadata": '{"raw":true}'},
        }
        mock_mem = type("Mem", (), {"get": lambda self, mid: records.get(mid)})()
        with patch("mnemosyne.mcp_tools._create_instance", return_value=mock_mem):
            res = _call_mcp_tool(
                "mnemosyne_get",
                {"memory_id": "p"},
                meta={_META_KEY: ["e_dict", "e_null", "e_absent", "e_str"]},
            )
        dumped = json.loads(res.model_dump_json(by_alias=True, exclude_none=True))
        entries = dumped["_meta"][_META_KEY]
        assert entries[0] == {
            "id": "e_dict",
            "status": "ok",
            "content": "dict-meta",
            "metadata": {
                "when": "2026-12-20T06:30:00+00:00",
                "empty": None,
                "flag": True,
                "num": 42,
                "flt": 1.5,
                "arr": [None, "x", 3],
            },
        }
        assert entries[1] == {"id": "e_null", "status": "ok", "content": "null-meta", "metadata": None}
        assert entries[2] == {"id": "e_absent", "status": "ok", "content": "no-meta-key"}
        assert "metadata" not in entries[2]
        assert entries[3] == {"id": "e_str", "status": "ok", "content": "str-meta", "metadata": '{"raw":true}'}

    def test_sql_injection_like_ids_do_not_leak_or_mutate(self, isolated_env):
        mem = _create_instance(bank="default")
        real_id = mem.remember("real secret row", scope="global")
        inj1 = "x' OR '1'='1"
        inj2 = '"; DROP TABLE working_memory; --'

        res = _call_mcp_tool(
            "mnemosyne_get",
            {"memory_id": inj1},
            meta={_META_KEY: [inj2, real_id]},
        )
        assert json.loads(res.content[0].text) == {"status": "not_found", "memory_id": inj1}
        assert res.meta == {
            _META_KEY: [
                {"id": inj2, "status": "not_found"},
                {"id": real_id, "status": "ok", "content": "real secret row", "metadata": "{}"},
            ]
        }


@pytest.mark.skipif(not _mcp_sdk_available(), reason="mcp SDK not installed")
class TestBudgetsUnicodeAndPartialFailures:
    def test_oversize_unicode_terminates_prefix_within_2mib(self):
        # 700k CJK chars: < 2M chars, > 2 MiB UTF-8 (2.1 MB) and > 4.2 MB ASCII-escaped JSON.
        oversize_cjk = "あ" * 700_000
        records = {
            "p": {"id": "p", "content": "ok", "metadata": None},
            "e1": {"id": "e1", "content": "small-1", "metadata": None},
            "e2": {"id": "e2", "content": oversize_cjk, "metadata": None},
            "e3": {"id": "e3", "content": "small-3", "metadata": None},
        }
        seen = []

        def fake_get(mid):
            seen.append(mid)
            return records.get(mid)

        with patch("mnemosyne.mcp_tools._create_instance", return_value=_mock_mem(fake_get)):
            res = _call_mcp_tool(
                "mnemosyne_get",
                {"memory_id": "p"},
                meta={_META_KEY: ["e1", "e2", "e3"]},
            )
        assert seen == ["p", "e1", "e2"]
        assert res.meta == {_META_KEY: [{"id": "e1", "status": "ok", "content": "small-1", "metadata": None}]}

    def test_multi_entry_budget_caps_serialized_meta_under_2mib(self):
        chunk = "a" * 900_000
        records = {
            "p": {"id": "p", "content": "primary", "metadata": None},
            "e1": {"id": "e1", "content": chunk, "metadata": None},
            "e2": {"id": "e2", "content": chunk, "metadata": None},
            "e3": {"id": "e3", "content": chunk, "metadata": None},
        }
        with patch("mnemosyne.mcp_tools._create_instance", return_value=_mock_mem(records)):
            res = _call_mcp_tool(
                "mnemosyne_get",
                {"memory_id": "p"},
                meta={_META_KEY: ["e1", "e2", "e3"]},
            )
        entries = res.meta[_META_KEY]
        assert [e["id"] for e in entries] == ["e1", "e2"]
        meta_wire_bytes = len(json.dumps({"_meta": res.meta}, ensure_ascii=False, separators=(",", ":")).encode("utf-8"))
        meta_ascii_bytes = len(json.dumps({"_meta": res.meta}, ensure_ascii=True, separators=(",", ":")).encode("utf-8"))
        assert meta_wire_bytes <= _MAX_EXTRA_BYTES
        assert meta_ascii_bytes <= _MAX_EXTRA_BYTES

    def test_primary_over_2mib_skips_extras(self):
        big_primary = "p" * (_MAX_EXTRA_BYTES + 1024)
        seen = []

        def fake_get(mid):
            seen.append(mid)
            if mid == "p":
                return {"id": "p", "content": big_primary, "metadata": None}
            return {"id": mid, "content": "small", "metadata": None}

        with patch("mnemosyne.mcp_tools._create_instance", return_value=_mock_mem(fake_get)):
            res = _call_mcp_tool(
                "mnemosyne_get",
                {"memory_id": "p"},
                meta={_META_KEY: ["e1", "e2"]},
            )
        assert seen == ["p"]
        assert res.meta is None
        assert json.loads(res.content[0].text)["memory"]["content"] == big_primary

    def test_partial_exception_terminates_prefix_without_leaking_error(self):
        seen = []

        def fake_get(mid):
            seen.append(mid)
            if mid == "p":
                return {"id": "p", "content": "primary", "metadata": None}
            if mid == "e1":
                return {"id": "e1", "content": "first-extra", "metadata": None}
            if mid == "e2":
                raise RuntimeError("sensitive internal sqlite error")
            return {"id": mid, "content": "should-not-reach", "metadata": None}

        with patch("mnemosyne.mcp_tools._create_instance", return_value=_mock_mem(fake_get)):
            res = _call_mcp_tool(
                "mnemosyne_get",
                {"memory_id": "p"},
                meta={_META_KEY: ["e1", "e2", "e3"]},
            )
        assert seen == ["p", "e1", "e2"]
        assert res.is_error is False
        assert json.loads(res.content[0].text)["status"] == "ok"
        assert res.meta == {_META_KEY: [{"id": "e1", "status": "ok", "content": "first-extra", "metadata": None}]}

    def test_serialization_exception_terminates_prefix_without_breaking_primary(self):
        records = {
            "p": {"id": "p", "content": "primary", "metadata": None},
            "e1": {"id": "e1", "content": "first-extra", "metadata": None},
            "e2": {"id": "e2", "content": "bad-meta", "metadata": {"bad": _ExplodingStr()}},
            "e3": {"id": "e3", "content": "should-not-reach", "metadata": None},
        }
        with patch("mnemosyne.mcp_tools._create_instance", return_value=_mock_mem(records)):
            res = _call_mcp_tool(
                "mnemosyne_get",
                {"memory_id": "p"},
                meta={_META_KEY: ["e1", "e2", "e3"]},
            )
        assert res.is_error is False
        assert json.loads(res.content[0].text) == {
            "status": "ok",
            "memory": {"id": "p", "content": "primary", "metadata": None},
        }
        assert res.meta == {_META_KEY: [{"id": "e1", "status": "ok", "content": "first-extra", "metadata": None}]}

    def test_first_extra_exception_or_unusable_omits_meta(self):
        for bad_record in (
            RuntimeError("boom"),
            "not-a-dict",
            {"content": "missing-id"},
            {"id": None, "content": "null-id"},
            {"id": "wrong-id", "content": "x"},
            {"id": "e1", "content": 123},
            {"id": "e1", "content": "ok", "metadata": {"bad": object()}},
            {"id": "e1", "content": "ok", "metadata": {"bad": _ExplodingStr()}},
            {"id": "e1", "content": "ok", "metadata": {"nan": float("nan")}},
            {"id": "e1", "content": "\ud800"},
        ):
            def fake_get(mid, _bad=bad_record):
                if mid == "p":
                    return {"id": "p", "content": "primary", "metadata": None}
                if isinstance(_bad, Exception):
                    raise _bad
                return _bad

            with patch("mnemosyne.mcp_tools._create_instance", return_value=_mock_mem(fake_get)):
                res = _call_mcp_tool(
                    "mnemosyne_get",
                    {"memory_id": "p"},
                    meta={_META_KEY: ["e1", "e2"]},
                )
            assert res.is_error is False
            assert res.meta is None
            assert json.loads(res.content[0].text)["status"] == "ok"


@pytest.mark.skipif(not _mcp_sdk_available(), reason="mcp SDK not installed")
class TestBanksAuthScopeAndLogging:
    def test_independent_banks_no_cross_bank_access(self, isolated_env):
        mem_default = _create_instance(bank="default")
        mem_alpha = _create_instance(bank="alpha")
        mem_beta = _create_instance(bank="beta")

        id_def = mem_default.remember("in-default", scope="global")
        id_a1 = mem_alpha.remember("in-alpha-1", scope="global")
        id_a2 = mem_alpha.remember("in-alpha-2", scope="global")
        id_b1 = mem_beta.remember("in-beta-1", scope="global")

        res = _call_mcp_tool(
            "mnemosyne_get",
            {"memory_id": id_a1, "bank": "alpha"},
            meta={_META_KEY: [id_def, id_a2, id_b1]},
        )
        assert json.loads(res.content[0].text)["memory"]["content"] == "in-alpha-1"
        assert res.meta == {
            _META_KEY: [
                {"id": id_def, "status": "not_found"},
                {"id": id_a2, "status": "ok", "content": "in-alpha-2", "metadata": "{}"},
                {"id": id_b1, "status": "not_found"},
            ]
        }

    def test_session_scope_and_author_channel_resolution(self, isolated_env, monkeypatch):
        from mnemosyne.runtime_context import request_token_name

        foreign = _create_instance(session_id="foreign-session", bank="default")
        foreign_id = foreign.beam.remember("foreign-only", scope="session")
        mcp_inst = _create_instance(bank="default")
        global_id = mcp_inst.beam.remember("global-visible", scope="global")

        tok = request_token_name.set("agent-alpha")
        try:
            # Spoofed author_id fails just like ordinary mnemosyne_get
            bad = _call_mcp_tool(
                "mnemosyne_get",
                {"memory_id": global_id, "author_id": "agent-beta", "channel_id": "chan-1"},
                meta={_META_KEY: [foreign_id]},
            )
            assert bad.is_error is True
            assert bad.meta is None

            # Valid matching token author_id + channel_id works and keeps session isolation
            ok = _call_mcp_tool(
                "mnemosyne_get",
                {"memory_id": global_id, "author_id": "agent-alpha", "channel_id": "chan-1"},
                meta={_META_KEY: [foreign_id]},
            )
            assert ok.is_error is False
            assert ok.meta == {_META_KEY: [{"id": foreign_id, "status": "not_found"}]}
        finally:
            request_token_name.reset(tok)

    def test_mcp_bank_env_fallback_is_honored(self, isolated_env, monkeypatch):
        monkeypatch.setenv("MNEMOSYNE_MCP_BANK", "envbank")
        mem_env = _create_instance(bank="envbank")
        id1 = mem_env.remember("env-one", scope="global")
        id2 = mem_env.remember("env-two", scope="global")
        mem_def = _create_instance(bank="default")
        id_def = mem_def.remember("def-only", scope="global")

        res = _call_mcp_tool("mnemosyne_get", {"memory_id": id1}, meta={_META_KEY: [id2, id_def]})
        assert json.loads(res.content[0].text)["memory"]["content"] == "env-one"
        assert res.meta == {
            _META_KEY: [
                {"id": id2, "status": "ok", "content": "env-two", "metadata": "{}"},
                {"id": id_def, "status": "not_found"},
            ]
        }

    def test_never_logs_ids_or_meta(self, isolated_env, caplog):
        mem = _create_instance(bank="default")
        id1 = mem.remember("canary-body-one", scope="global")
        id2 = mem.remember("canary-body-two", scope="global")

        with caplog.at_level(logging.DEBUG, logger="mnemosyne"):
            res = _call_mcp_tool("mnemosyne_get", {"memory_id": id1}, meta={_META_KEY: [id2]})
        assert res.meta is not None
        log_blob = "\n".join(rec.getMessage() for rec in caplog.records)
        assert id1 not in log_blob
        assert id2 not in log_blob
        assert "fullGetV1" not in log_blob
        assert "canary-body" not in log_blob


@pytest.mark.skipif(not _mcp_available(), reason="mcp/starlette not installed")
class TestStreamableHttpRoundTrip:
    @pytest.mark.parametrize("json_response", [True, False])
    def test_streamable_http_round_trip(self, isolated_env, json_response):
        from starlette.testclient import TestClient

        mem = _create_instance(bank="work")
        id1 = mem.remember("http-first", metadata={"n": 1}, scope="global")
        id2 = mem.remember("http-second", metadata={"n": 2}, scope="global")

        app = _build_streamable_http_app(host="127.0.0.1", json_response=json_response)
        headers = {
            "Accept": "application/json, text/event-stream",
            "MCP-Protocol-Version": "2025-03-26",
        }
        with TestClient(app, base_url="http://localhost:8080") as client:
            init = client.post(
                "/mcp",
                json={
                    "jsonrpc": "2.0",
                    "id": 1,
                    "method": "initialize",
                    "params": {
                        "protocolVersion": "2025-03-26",
                        "capabilities": {},
                        "clientInfo": {"name": "bridge-test", "version": "1"},
                    },
                },
                headers=headers,
            )
            assert init.status_code == 200
            sid = init.headers["mcp-session-id"]
            notif = client.post(
                "/mcp",
                json={"jsonrpc": "2.0", "method": "notifications/initialized"},
                headers={**headers, "Mcp-Session-Id": sid},
            )
            assert notif.status_code in (200, 202, 204)

            call_resp = client.post(
                "/mcp",
                json={
                    "jsonrpc": "2.0",
                    "id": 2,
                    "method": "tools/call",
                    "params": {
                        "name": "mnemosyne_get",
                        "arguments": {"memory_id": id1, "bank": "work"},
                        "_meta": {_META_KEY: [id2, "missing-http"]},
                    },
                },
                headers={**headers, "Mcp-Session-Id": sid},
            )
            assert call_resp.status_code == 200
            body = _parse_mcp_response(call_resp)
            assert "error" not in body
            result = body["result"]
            assert result["isError"] is False
            primary = json.loads(result["content"][0]["text"])
            assert primary["status"] == "ok"
            assert primary["memory"]["id"] == id1
            assert primary["memory"]["content"] == "http-first"
            assert result["_meta"][_META_KEY] == [
                {"id": id2, "status": "ok", "content": "http-second", "metadata": '{"n": 2}'},
                {"id": "missing-http", "status": "not_found"},
            ]
