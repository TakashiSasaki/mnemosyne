"""Regression checks for the fork's offline merge tools."""

import json
from pathlib import Path
import runpy
import shutil
import subprocess
import sys

import pytest

from mnemosyne import host_shared, host_snapshot

SCRIPTS = Path(__file__).resolve().parents[1] / "scripts"


def test_verify_upgrade_catches_silent_changes_and_closed_history(tmp_path):
    compare = runpy.run_path(str(SCRIPTS / "verify_host_upgrade.py"))[
        "compare_snapshot"
    ]
    source, backup, copy = (tmp_path / name for name in ("source", "backup", "copy"))
    for rel in (host_snapshot.MEMORY, host_snapshot.SHARED):
        target = source / rel
        target.parent.mkdir(exist_ok=True, parents=True)
        with host_snapshot._open(target, "rwc") as db, db:
            for table in ("working_memory", "episodic_memory"):
                db.execute(
                    f"CREATE TABLE {table}(id TEXT, content TEXT, session_id TEXT, scope TEXT)"
                )
            db.execute("CREATE TABLE consolidated_facts(id TEXT)")
            db.execute("INSERT INTO consolidated_facts VALUES ('entry')")
            if rel == host_snapshot.MEMORY:
                host_shared.ensure_schema(db)
                db.executescript("""
                    INSERT INTO working_memory VALUES ('live', 'current', 'mcp_default', 'session');
                    INSERT INTO shared_revisions
                       (key, version, memory_id, kind, content, body, importance, veracity, metadata_json,
                        created_at, superseded_at, current_memory_id, owned_memory_id)
                    VALUES ('example', 1, 'old', 'meta', 'first', 'one', 1, 'stated', '{}', 'a', 'b', NULL, NULL),
                           ('example', 2, 'prior', 'meta', 'current', 'two', 1, 'stated', '{}', 'b', NULL, 'live', 1);
                """)
    host_snapshot.snapshot(source, backup, tmp_path / "lock", timeout=5)
    host_snapshot.restore(backup, copy)
    assert compare(backup, copy)["revisions"] == 2
    with host_snapshot._open(copy / host_snapshot.SHARED, "rw") as db, db:
        db.execute(
            "ALTER TABLE consolidated_facts ADD COLUMN source_mentions_json TEXT"
        )
    assert compare(backup, copy)["active_keys"] == 1
    for rel, sql in (
        (host_snapshot.MEMORY, "UPDATE working_memory SET content='other'"),
        (
            host_snapshot.MEMORY,
            "UPDATE shared_revisions SET metadata_json='null' WHERE version=1",
        ),
        (host_snapshot.MEMORY, "DELETE FROM shared_revisions WHERE version=1"),
        (
            host_snapshot.SHARED,
            "UPDATE consolidated_facts SET source_mentions_json='[]'",
        ),
    ):
        with host_snapshot._open(copy / rel, "rw") as db:
            db.execute(sql)
            db.commit()
        with pytest.raises(ValueError):
            compare(backup, copy)
        shutil.copyfile(backup / rel, copy / rel)
        assert compare(backup, copy)["revisions"] == 2


@pytest.mark.skipif(not shutil.which("git"), reason="requires Git")
def test_inspect_reports_conflicts_without_touching_staging(tmp_path):
    # Synthetic commits use an isolated object store, index and Git config.
    env = {
        "PATH": str(Path(shutil.which("git")).parent) + ":/usr/bin:/bin",
        "HOME": str(tmp_path),
        "GIT_CONFIG_NOSYSTEM": "1",
    }

    def git(*args):
        return subprocess.check_output(
            ["git", *args], cwd=tmp_path, env=env, text=True
        ).strip()

    def commit(text, parent=None):
        file.write_text(text, encoding="utf-8")
        git("add", "--", file.name)
        parents = ["-p", parent] if parent else []
        return git("commit-tree", git("write-tree"), *parents, "-m", "synthetic")

    git("init", "-q")
    git("config", "user.name", "Fixture")
    git("config", "user.email", "fixture@example.invalid")
    file = tmp_path / "two words"
    base = commit("base\n")
    fork, upstream = commit("ours\n", base), commit("theirs\n", base)
    staged = git("write-tree")
    file.write_text("local edit", encoding="utf-8")
    for target, rc in ((upstream, 1), (base, 0)):
        result = subprocess.run(
            [
                sys.executable,
                "-IB",
                str(SCRIPTS / "inspect_host_merge.py"),
                "--fork",
                fork,
                "--upstream",
                target,
                "--json",
            ],
            cwd=tmp_path,
            env=env,
            capture_output=True,
            text=True,
        )
        assert result.returncode == rc, result.stderr
        report = json.loads(result.stdout)
        assert report["base"] == base
        assert report["incoming_commits"] == rc
        assert report["conflicts"] == (["two words"] if rc else [])
        assert git("write-tree") == staged
        assert file.read_text(encoding="utf-8") == "local edit"
