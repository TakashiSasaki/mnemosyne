"""Regression tests for core distribution METADATA runtime dependencies."""

from __future__ import annotations

import importlib.util
import re
import shutil
import subprocess
import sys
import zipfile
from email import policy
from email.parser import BytesParser
from pathlib import Path


ROOT = Path(__file__).resolve().parents[1]


def _build_core_wheel_offline(tmp_path: Path) -> Path:
    build_root = tmp_path / "core"
    shutil.copytree(
        ROOT,
        build_root,
        ignore=shutil.ignore_patterns(
            ".git", ".venv", "venv", "env", "build", "dist", "*.egg-info", "__pycache__"
        ),
    )
    wheel_dir = tmp_path / "core-wheels"
    wheel_dir.mkdir(parents=True, exist_ok=True)

    if importlib.util.find_spec("build") is not None:
        cmd = [
            sys.executable,
            "-m",
            "build",
            "--wheel",
            "--no-isolation",
            "--outdir",
            str(wheel_dir),
        ]
    else:
        cmd = [
            sys.executable,
            "-m",
            "pip",
            "wheel",
            "--no-deps",
            "--no-build-isolation",
            "--wheel-dir",
            str(wheel_dir),
            ".",
        ]

    subprocess.run(
        cmd,
        cwd=build_root,
        check=True,
        capture_output=True,
        text=True,
    )
    wheels = list(wheel_dir.glob("*.whl"))
    assert len(wheels) == 1, f"expected one core wheel, found {wheels}"
    return wheels[0]


def _read_wheel_metadata(wheel_path: Path):
    with zipfile.ZipFile(wheel_path) as archive:
        metadata_paths = [
            path for path in archive.namelist() if path.endswith(".dist-info/METADATA")
        ]
        assert len(metadata_paths) == 1, (
            f"expected one wheel METADATA file, found {metadata_paths}"
        )
        return BytesParser(policy=policy.default).parsebytes(
            archive.read(metadata_paths[0])
        )


def test_core_wheel_metadata_requires_numpy_unconditionally(tmp_path: Path):
    """Built mnemosyne-memory wheel METADATA must declare numpy as a base dependency."""
    wheel = _build_core_wheel_offline(tmp_path)
    metadata = _read_wheel_metadata(wheel)
    requires_dist = metadata.get_all("Requires-Dist", [])

    # Unconditional base dependencies have no `; ...` extra marker.
    base_requires = [req for req in requires_dist if ";" not in req]

    numpy_base_reqs = [
        req
        for req in base_requires
        if re.match(r"^numpy(?:\s|\(|$|[><=!~])", req, re.IGNORECASE)
    ]
    assert numpy_base_reqs, (
        f"expected unconditional numpy in wheel METADATA Requires-Dist, got {requires_dist!r}"
    )
    assert any(
        ">=1.26.4" in req and "<3" in req for req in numpy_base_reqs
    ), f"unexpected numpy constraint in wheel METADATA: {numpy_base_reqs!r}"

    pyyaml_base_reqs = [
        req
        for req in base_requires
        if re.match(r"^pyyaml(?:\s|\(|$|[><=!~])", req, re.IGNORECASE)
    ]
    assert pyyaml_base_reqs, (
        f"expected unconditional PyYAML in wheel METADATA Requires-Dist, got {requires_dist!r}"
    )
