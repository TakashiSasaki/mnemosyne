#!/usr/bin/env bash
set -euo pipefail

# Launch the pinned backend without inheriting a client profile or Python path.
unset HERMES_HOME HERMES_PROFILE PYTHONHOME PYTHONPATH
export MNEMOSYNE_STANDALONE=1
export MNEMOSYNE_HOME="${MNEMOSYNE_HOME:-$HOME/.local/share/mnemosyne}"
UPSTREAM_PYTHON="${MNEMOSYNE_UPSTREAM_PYTHON:-$MNEMOSYNE_HOME/venv/bin/python}"

if [ ! -x "$UPSTREAM_PYTHON" ]; then
    echo "Error: Standalone Mnemosyne Python not found at $UPSTREAM_PYTHON" >&2
    exit 1
fi

exec "$UPSTREAM_PYTHON" -I -B -m mnemosyne.cli mcp "$@"
