# Design

## Goals
- Adjust Mnemosyne MCP behaviour without touching upstream code (Hermes manages and updates it).
- Replace the Python runtime monkey patches in `/data/mnemosyne-mcp` with Go, so no new Python environments are needed.
- Keep clients unchanged: the bridge takes over `127.0.0.1:8787`; Caddy, tunnel-client and `mcp_config.json` stay as is. The upstream moves to another loopback port.

## Architecture
- Official Go MCP SDK: MCP client to the upstream, MCP server (Streamable HTTP) to clients.
- Tool catalog comes from the upstream; adjustments are declarative transformations (description/annotation rewrite, argument normalization, result post-processing, composite calls).
- Upstream schema hash is pinned; drift is logged and optionally disables only the affected adjustment.

## Replaces the Python monkey patches (`/data/mnemosyne-mcp/main/server.py`)
1. `Server.version` stamping -> bridge reports its own `<base>+local.<sha>[.dirty]` in server info.
2. `uvicorn server_header=False` -> not needed (Caddy `header_down -Server`; bridge never emits it).
3. `GET /healthz` -> served by the bridge.
After migration the upstream is started unmodified: `python -m mnemosyne.cli mcp --transport streamable-http ...` using the Hermes venv.

## Rollout
1. Pass-through proxy + `/healthz` + schema pinning on a side port.
2. Contract tests comparing `tools/list` and representative `tools/call` against the upstream.
3. Swap ports (bridge -> 8787, upstream -> side port). Rollback = swap back. `tunnel-client@mnemosyne` keeps pointing at 8787 (no duplicate poller).
4. Add behaviours one by one (see `behaviors.md`).

## Risks
- Session handling (`Mcp-Session-Id`, DELETE, SSE flush) must match what Caddy/Google/ChatGPT clients expect.
- Host `go` is 1.22.2; check toolchain requirements of the Go MCP SDK before choosing its version.
