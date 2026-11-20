#!/usr/bin/env python3
"""Thin runtime wrapper for the Hermes-managed Mnemosyne MCP server.

Applies non-invasive runtime patches before delegating to `mnemosyne.mcp_server.main`:
1. Populates `Server.version` with SemVer 2.0.0 build metadata when empty.
2. Defaults `uvicorn.Config(..., server_header=False)` to suppress `Server: uvicorn`.
"""

from __future__ import annotations

import functools
import inspect
import logging
import sys
from typing import Optional

from version import get_version

logger = logging.getLogger("mnemosyne_mcp_wrapper")
_PATCHED = False


def apply_patches() -> str:
    """Apply runtime patches idempotently and return the resolved wrapper version."""
    global _PATCHED
    resolved_version = get_version()
    if _PATCHED:
        return resolved_version

    import mnemosyne.mcp_server as mcp_server_mod
    import uvicorn

    orig_build_mcp_server = mcp_server_mod._build_mcp_server

    @functools.wraps(orig_build_mcp_server)
    def _patched_build_mcp_server():
        server = orig_build_mcp_server()
        if not getattr(server, "version", ""):
            server.version = resolved_version
        return server

    mcp_server_mod._build_mcp_server = _patched_build_mcp_server

    orig_config_init = uvicorn.Config.__init__
    sig = inspect.signature(orig_config_init)

    @functools.wraps(orig_config_init)
    def _patched_config_init(self, *args, **kwargs):
        bound = sig.bind_partial(self, *args, **kwargs)
        if "server_header" not in bound.arguments:
            kwargs["server_header"] = False
        return orig_config_init(self, *args, **kwargs)

    uvicorn.Config.__init__ = _patched_config_init
    _PATCHED = True
    return resolved_version


def main(argv: Optional[list[str]] = None) -> None:
    """Apply patches and delegate CLI execution to `mnemosyne.mcp_server.main`."""
    args = list(sys.argv[1:] if argv is None else argv)
    # Allow seamless drop-in if invoked with leading 'mcp' subcommand
    if args and args[0] == "mcp":
        args = args[1:]

    resolved_version = apply_patches()
    logging.basicConfig(level=logging.INFO)
    logger.info("Starting mnemosyne-mcp wrapper (version=%s)", resolved_version)

    import mnemosyne.mcp_server as mcp_server_mod

    mcp_server_mod.main(args)


if __name__ == "__main__":
    main()
