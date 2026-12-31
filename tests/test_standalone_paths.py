"""Independence of the standalone MCP installation from Hermes profiles."""

import os
from pathlib import Path
import sqlite3
import subprocess
import sys

import pytest


@pytest.mark.parametrize("profile", [False, True])
@pytest.mark.parametrize("custom_data", [False, True])
def test_standalone_store_and_support_files(tmp_path, profile, custom_data):
    home = tmp_path / "user"
    home.mkdir()
    root = tmp_path / "mnemosyne"
    data = tmp_path / "custom" if custom_data else root / "data"
    env = {
        "PATH": os.environ["PATH"],
        "HOME": str(home),
        "MNEMOSYNE_STANDALONE": "1",
        "MNEMOSYNE_HOME": str(root),
        "MNEMOSYNE_NO_EMBEDDINGS": "1",
        "MNEMOSYNE_LLM_ENABLED": "false",
        "OPENBLAS_NUM_THREADS": "1",
    }
    if custom_data:
        env["MNEMOSYNE_DATA_DIR"] = str(data)
    if profile:
        env["HERMES_HOME"] = str(tmp_path / "foreign-profile")
        for foreign in [Path(env["HERMES_HOME"]), home / ".hermes"]:
            legacy = foreign / "mnemosyne" / "data"
            legacy.mkdir(parents=True)
            (foreign / ".env").write_text("UNRELATED_PROFILE=wrong\n")
            with sqlite3.connect(legacy / "triples.db") as c:
                c.execute("CREATE TABLE unrelated(n)")
            c.close()
    # Run without the test runner's import-time caches and plugin stubs.
    script = """
import os, sys
from pathlib import Path
sys.path.insert(0, sys.argv[1])
root, data = map(Path, sys.argv[2:])
db = data / "mnemosyne.db"
from mnemosyne import cli, diagnose, mcp_tools
from mnemosyne.core import (
    annotations, banks, beam, canonical, config, content_sanitizer,
    embeddings, fleet_census, local_llm, media, memory, persona, plugins,
    streaming, triples,
)
from mnemosyne.dr.recovery import get_default_paths
from mnemosyne.core import federation_handshake
assert Path(cli._default_data_dir()) == banks.DEFAULT_DATA_DIR == data
assert beam.DEFAULT_DB_PATH == memory.DEFAULT_DB_PATH == db
assert beam._default_db_path() == memory._default_db_path() == db
assert canonical._default_db_path() == media._default_db_path() == db
assert mcp_tools._shared_db_path() == data / "shared" / "mnemosyne.db"
assert config._default_config_path() == data / "config.yaml"
assert get_default_paths() == (data, data.parent / "backups", db)
assert diagnose.LOG_DIR == root / "logs"
assert Path(embeddings._FASTEMBED_CACHE_DIR) == root / "cache" / "fastembed"
assert local_llm.MODEL_CACHE_DIR == root / "models"
assert persona.DEFAULT_PERSONA_FILE == root / "memory" / "persona.md"
assert plugins.DEFAULT_PLUGIN_DIR == root / "plugins"
assert fleet_census.default_fleet_root() == root
assert fleet_census.shared_db_path(root) == mcp_tools._shared_db_path()
assert fleet_census.root_db_path(root) == federation_handshake.root_db_path(root) == db
(root.parent / "profiles").mkdir()
assert federation_handshake.resolve_fleet_root(db) is None
assert content_sanitizer._blob_root() == root / "blobs"
sha = content_sanitizer._store_blob(b"test blob")
assert (root / "blobs" / sha[:2] / sha[:4] / sha).read_bytes() == b"test blob"
assert triples._resolve_default_db() == annotations.DEFAULT_DB == data / "triples.db"
assert not (data / "triples.db").exists()
instance = memory.Mnemosyne(session_id="standalone-test")
assert streaming.DeltaSync(instance).checkpoint_dir == root / "sync"
assert db.is_file()
assert not any(m == "hermes_constants" or m.startswith("hermes_agent") for m in sys.modules)
"""
    subprocess.run(
        [sys.executable, "-I", "-B", "-c", script, Path(__file__).resolve().parents[1], root, data],
        env=env, cwd=home, check=True, timeout=30,
    )
    if not profile:
        assert not (home / ".hermes").exists()


def test_standalone_uses_only_explicit_dotenv(tmp_path, monkeypatch):
    from mnemosyne.mcp_server import _load_dotenv

    monkeypatch.chdir(tmp_path)
    monkeypatch.setenv("MNEMOSYNE_STANDALONE", "true")
    monkeypatch.delenv("UNRELATED_PROFILE", raising=False)
    for key in ("MNEMOSYNE_HOME", "HERMES_HOME"):
        path = tmp_path / key
        path.mkdir()
        (path / ".env").write_text("UNRELATED_PROFILE=wrong\n")
        monkeypatch.setenv(key, str(path))
    (tmp_path / ".env").write_text("UNRELATED_PROFILE=wrong\n")
    assert _load_dotenv() is None
    assert _load_dotenv(str(tmp_path / "missing")) is None
    assert "UNRELATED_PROFILE" not in os.environ
    chosen = tmp_path / "explicit.env"
    chosen.write_text("UNRELATED_PROFILE=explicit\n")
    assert _load_dotenv(str(chosen)) == str(chosen)
    assert os.environ["UNRELATED_PROFILE"] == "explicit"


def test_standalone_home_is_explicit_and_absolute(tmp_path, monkeypatch):
    from mnemosyne.paths import default_home, standalone_home

    monkeypatch.setenv("HOME", str(tmp_path))
    monkeypatch.setenv("HERMES_HOME", str(tmp_path / "profile"))
    monkeypatch.delenv("MNEMOSYNE_HOME", raising=False)
    monkeypatch.setenv("MNEMOSYNE_STANDALONE", "0")
    assert standalone_home() is None
    assert default_home() == tmp_path / "profile" / "mnemosyne"
    monkeypatch.setenv("MNEMOSYNE_STANDALONE", "on")
    assert default_home() == tmp_path / ".local" / "share" / "mnemosyne"
    monkeypatch.setenv("MNEMOSYNE_HOME", "relative")
    with pytest.raises(ValueError, match="absolute"):
        default_home()
    monkeypatch.setenv("MNEMOSYNE_STANDALONE", "typo")
    with pytest.raises(ValueError, match="boolean"):
        default_home()
