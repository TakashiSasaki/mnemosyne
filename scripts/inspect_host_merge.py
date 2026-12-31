#!/usr/bin/env python3
"""Inspect committed fork/upstream history without checking out or staging a merge."""

import argparse
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile


def git(*args, env=None, allowed=(0,)):
    command = ["git", "--no-replace-objects", *args]
    result = subprocess.run(command, stdout=subprocess.PIPE, env=env)
    if result.returncode not in allowed:
        raise RuntimeError(f"git {args[0]} exited with {result.returncode}")
    return result


def revision(ref):
    return (
        git("rev-parse", "--verify", "--end-of-options", ref + "^{commit}")
        .stdout.strip()
        .decode()
    )


def paths(data):
    return {os.fsdecode(path) for path in data.split(b"\0") if path}


def changed(base, tip):
    return paths(
        git(
            "diff",
            "--no-ext-diff",
            "--no-renames",
            "--name-only",
            "-z",
            base,
            tip,
            "--",
        ).stdout
    )


def trial(fork, upstream):
    # Even a simulated merge can write trees and blobs. Keep them out of the
    # shared object store, particularly when inspecting old conflict ranges.
    objects = os.fsdecode(
        git(
            "rev-parse", "--path-format=absolute", "--git-path", "objects"
        ).stdout.rstrip(b"\n")
    )
    with tempfile.TemporaryDirectory(prefix="mnemosyne-merge-") as tmp:
        info = Path(tmp, "info")
        info.mkdir()
        if "\n" in objects:
            raise ValueError("unsupported newline in object path")
        (info / "alternates").write_bytes(os.fsencode(objects) + b"\n")
        result = git(
            "merge-tree",
            "--write-tree",
            "-z",
            "--name-only",
            "--no-messages",
            fork,
            upstream,
            env=dict(os.environ, GIT_OBJECT_DIRECTORY=tmp),
            allowed=(0, 1),
        )
        tree, sep, rest = result.stdout.partition(b"\0")
        if not tree or not sep or (result.returncode and not paths(rest)):
            raise RuntimeError("unexpected merge-tree result")
        return sorted(paths(rest))


def inspect(fork, upstream):
    fork, upstream = revision(fork), revision(upstream)
    bases = git("merge-base", "--all", fork, upstream).stdout.decode().splitlines()
    if len(bases) != 1:
        raise ValueError("expected one common ancestor")
    base = bases[0]
    own, incoming = map(
        int,
        git(
            "rev-list", "--left-right", "--count", fork + "..." + upstream
        ).stdout.split(),
    )
    incoming_paths = changed(base, upstream)
    shared = changed(base, fork) & incoming_paths
    conflicts = trial(fork, upstream)
    return dict(
        fork=fork,
        upstream=upstream,
        base=base,
        fork_commits=own,
        incoming_commits=incoming,
        incoming_paths=len(incoming_paths),
        conflicts=conflicts,
        shared_paths=sorted(shared),
        review_after_auto_merge=sorted(shared.difference(conflicts)),
    )


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--fork", default="HEAD", help="local Core revision (default HEAD)"
    )
    parser.add_argument(
        "--upstream",
        default="upstream/main",
        help="local ref or commit (default upstream/main)",
    )
    parser.add_argument(
        "--json", action="store_true", help="emit a machine-readable report"
    )
    args = parser.parse_args()
    try:
        report = inspect(args.fork, args.upstream)
    except (OSError, RuntimeError, ValueError) as exc:
        print(f"Could not inspect merge. {exc}", file=sys.stderr)
        return 2
    if args.json:
        print(json.dumps(report, indent=2))
    else:
        for name in ("fork", "upstream", "base"):
            print(name, report[name])
        print(
            f"{report['incoming_commits']} incoming commits, {report['incoming_paths']} changed paths, "
            f"{report['fork_commits']} fork-only commits"
        )
        for label, field in (
            ("Conflicts", "conflicts"),
            ("Review after auto-merge", "review_after_auto_merge"),
        ):
            print(f"{label} ({len(report[field])})")
            for path in report[field]:
                print(" ", json.dumps(path, ensure_ascii=False))
    return 1 if report["conflicts"] else 0


if __name__ == "__main__":
    sys.exit(main())
