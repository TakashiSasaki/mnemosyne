# Development

- Language: Go only. Do not add Python code, virtualenvs, or extra interpreters.
- Never modify or patch the standalone upstream `mnemosyne` package (`site-packages`). All behaviour adjustments live in this bridge.
- Before changing Mnemosyne's GPT-6 Luna route, check the existing [OpenAI API compatibility proxy](README.md#openai-api-compatibility-proxy) on `feature/openai-compat-proxy`.
- Never write `mnemosyne.db` directly; talk to the upstream MCP server through MCP (read-only SQLite access to `data/shared/mnemosyne.db` is limited to `mnemosyne_shared_get` / `mnemosyne_get`).
- Prefer transparent corrections of existing tools over adding new ones. Preserve upstream tool schemas, results and error status unless a change is documented in `docs/behaviors.md`.
- Pin the upstream `tools/list` schema hash and log a warning on drift; never fail silently after an upstream update.
- Keep credentials, tunnel IDs, host-specific service configuration and real memory contents out of Git.
- Validate with `go vet ./...`, `go test -race ./...` and `go build ./cmd/mnemosyne-mcp-bridge`.
- Stamp builds with SemVer build metadata `<base>+local.<short-sha>[.dirty]` (CLI `--version`, MCP server info, startup log, `/healthz`).
