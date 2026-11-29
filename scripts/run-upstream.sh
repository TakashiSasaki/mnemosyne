#!/usr/bin/env bash
set -euo pipefail

# Launch the unmodified upstream Mnemosyne MCP server from its standalone
# uv-managed virtual environment (completely independent of Hermes).
MNEMOSYNE_HOME_DIR="${MNEMOSYNE_HOME:-$HOME/.local/share/mnemosyne}"
UPSTREAM_PYTHON="${MNEMOSYNE_UPSTREAM_PYTHON:-$MNEMOSYNE_HOME_DIR/venv/bin/python}"

if [ ! -x "$UPSTREAM_PYTHON" ]; then
    echo "Error: Standalone Mnemosyne Python not found at $UPSTREAM_PYTHON" >&2
    exit 1
fi

exec "$UPSTREAM_PYTHON" -m mnemosyne.cli mcp "$@"
