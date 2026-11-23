# mnemosyne-mcp-bridge

A Go MCP bridge that sits in front of the Hermes-managed, **unmodified** Mnemosyne MCP server
and adjusts its behaviour, so that Hermes updates cannot overwrite the adjustments.

```text
client (agy / ChatGPT tunnel / Caddy)
   -> 127.0.0.1:8787   mnemosyne-mcp-bridge   (this repository)
   -> 127.0.0.1:<port> upstream Mnemosyne MCP (unmodified, started from the Hermes venv)
```

Status: scaffold only. See [docs/design.md](docs/design.md) and [docs/behaviors.md](docs/behaviors.md).

Licensed under the [MIT License](LICENSE).
