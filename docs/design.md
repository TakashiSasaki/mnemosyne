# Design

## Goals
- Adjust Mnemosyne MCP behaviour without touching upstream code.
- Replace the legacy Python runtime monkey patches (archived on the `python-old` branch) with a single static Go binary.
- Keep clients unchanged: the bridge serves `127.0.0.1:8787` (used by Caddy, `tunnel-client`, and local MCP clients) while the unmodified upstream runs on `127.0.0.1:8797`.

## Architecture
- Official Go MCP SDK: MCP client to the upstream, MCP server (Streamable HTTP) to clients.
- Upstream runs unmodified via `python -m mnemosyne.cli mcp --transport streamable-http` in the standalone `uv` environment (`/home/ubuntu/.local/share/mnemosyne/venv`).
- Tool catalog comes from the upstream; adjustments are declarative transformations (description/annotation rewrite, argument normalization, result post-processing, composite calls).
- Upstream schema hash is pinned; drift is logged and optionally disables only the affected adjustment.
- Version stamping (`<base>+local.<sha>[.dirty]`), `/healthz`, and `Server` header hygiene (no `uvicorn` header emitted by the bridge) are handled natively in Go.

## Operational Notes
- Session handling (`Mcp-Session-Id`, `DELETE`, `HEAD`, SSE flush) matches Caddy/Google/ChatGPT Streamable HTTP client expectations.
- See `behaviors.md` for the full list of implemented behaviour adjustments.
