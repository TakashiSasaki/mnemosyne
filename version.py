"""Version helper for mnemosyne-mcp wrapper with SemVer 2.0.0 build metadata."""

from __future__ import annotations

import subprocess
from pathlib import Path


def _base_version() -> str:
    """Return the installed mnemosyne package version, or '0.0.0' if unavailable."""
    try:
        import mnemosyne

        ver = getattr(mnemosyne, "__version__", "")
        if isinstance(ver, str) and ver.strip():
            return ver.strip()
    except Exception:
        pass
    return "0.0.0"


def get_version() -> str:
    """Return '<mnemosyne_version>+local.<short-sha>[.dirty]' when Git metadata is available."""
    base = _base_version()
    repo_dir = Path(__file__).resolve().parent
    try:
        rev = subprocess.check_output(
            ["git", "rev-parse", "--short=7", "HEAD"],
            cwd=repo_dir,
            stderr=subprocess.DEVNULL,
            text=True,
        ).strip()
        if not rev:
            return base

        diff = subprocess.run(
            ["git", "status", "--porcelain"],
            cwd=repo_dir,
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
            text=True,
            check=False,
        )
        suffix = ".dirty" if diff.stdout.strip() else ""
        return f"{base}+local.{rev}{suffix}"
    except Exception:
        return base
