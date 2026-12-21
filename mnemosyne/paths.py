"""Resolve storage without importing a client, a config file or a database."""

import os
from pathlib import Path
from typing import Optional


def standalone_home() -> Optional[Path]:
    """Opt in before import. Existing Hermes installations keep their layout."""
    mode = os.environ.get("MNEMOSYNE_STANDALONE", "").strip().lower()
    if mode in ("", "0", "false", "off", "no"):
        return None
    if mode not in ("1", "true", "on", "yes"):
        raise ValueError("MNEMOSYNE_STANDALONE must be a boolean")
    configured = os.environ.get("MNEMOSYNE_HOME")
    path = Path(configured).expanduser() if configured else Path.home() / ".local" / "share" / "mnemosyne"
    if not path.is_absolute():
        raise ValueError("standalone MNEMOSYNE_HOME must be absolute")
    return path


def default_home() -> Path:
    """Root for the active store and diagnostics."""
    root = standalone_home()
    if root is not None:
        return root
    profile = os.environ.get("HERMES_HOME")
    return (Path(profile).expanduser() if profile else Path.home() / ".hermes") / "mnemosyne"


def default_data_dir() -> Path:
    directory = os.environ.get("MNEMOSYNE_DATA_DIR")
    return Path(directory) if directory else default_home() / "data"


def local_home() -> Path:
    """Ancillary stores historically use a fixed path outside profile selection."""
    return standalone_home() or Path.home() / ".hermes" / "mnemosyne"


def local_data_dir() -> Path:
    """Keep legacy ancillary stores in place unless explicitly running standalone."""
    return default_data_dir() if standalone_home() else local_home() / "data"
