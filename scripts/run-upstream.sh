#!/usr/bin/env bash
set -euo pipefail

HERMES_HOME_DIR="${HERMES_HOME:-$HOME/.hermes}"
HERMES_AGENT_DIR="$HERMES_HOME_DIR/hermes-agent"
HERMES_BOOTSTRAP_PY="$HERMES_HOME_DIR/tools/python-3.14.9+20261021-linux-arm64/bin/python3"

if [ ! -x "$HERMES_BOOTSTRAP_PY" ]; then
    HERMES_BOOTSTRAP_PY="$(command -v python3)"
fi

# Dynamically locate Hermes's active plugin virtual environment Python without creating any new venv.
HERMES_PYTHON="$("$HERMES_BOOTSTRAP_PY" -c "
import sys
from pathlib import Path
agent_path = Path('$HERMES_AGENT_DIR')
if agent_path.exists():
    sys.path.insert(0, str(agent_path))
    try:
        import pm.environments as pe
        v = pe.selected_venv(agent_path)
        print(pe.venv_python(v))
    except Exception:
        pass
" 2>/dev/null || true)"

if [ -z "$HERMES_PYTHON" ] || [ ! -x "$HERMES_PYTHON" ]; then
    echo "Error: Could not locate active Hermes venv python under $HERMES_AGENT_DIR" >&2
    exit 1
fi

# Launch the unmodified upstream Mnemosyne MCP server module directly.
exec "$HERMES_PYTHON" -m mnemosyne.cli mcp "$@"
