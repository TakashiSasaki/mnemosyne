"""Unit tests for the mnemosyne-mcp runtime wrapper."""

from __future__ import annotations

import re
import sys
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

import server as wrapper_server
import version as wrapper_version


class WrapperTests(unittest.TestCase):
    def test_get_version_format(self) -> None:
        ver = wrapper_version.get_version()
        self.assertRegex(
            ver,
            r"^\d+\.\d+\.\d+(\+local\.[0-9a-f]+(\.dirty)?)?$",
        )

    def test_patches_populate_server_version_and_disable_uvicorn_header(self) -> None:
        resolved = wrapper_server.apply_patches()
        import mnemosyne.mcp_server as mcp_server_mod
        import uvicorn

        srv = mcp_server_mod._build_mcp_server()
        self.assertEqual(srv.version, resolved)
        self.assertTrue(bool(srv.server_info.version))

        app = mcp_server_mod._build_streamable_http_app(host="127.0.0.1", path="/mcp")
        cfg_default = uvicorn.Config(app, host="127.0.0.1", port=8787)
        self.assertFalse(cfg_default.server_header)

        cfg_explicit = uvicorn.Config(app, host="127.0.0.1", port=8787, server_header=True)
        self.assertTrue(cfg_explicit.server_header)


if __name__ == "__main__":
    unittest.main()
