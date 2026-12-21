# Development

- Language: Go only. Do not add Python code, virtualenvs, or extra interpreters.
- Never modify or patch the standalone upstream `mnemosyne` package (`site-packages`). All behaviour adjustments live in this bridge.
- Follow the [deployment guide](docs/deployment.md) on a new host. Before changing Mnemosyne's GPT-6 Luna route, check the existing proxy on `mcp-bridge-openai-compat-proxy`.
- For a portable deployment, build the release with `scripts/build-host-release.sh` and use the revisions in `deploy/revisions.env`. Check the installed units and data paths as well as MCP, backup, and restore. Keep the runtime independent from the source checkout filesystem.
- Never write `mnemosyne.db` directly; talk to the upstream MCP server through MCP (read-only SQLite access to `data/shared/mnemosyne.db` is limited to `mnemosyne_shared_get` / `mnemosyne_get`).
- Prefer transparent corrections of existing tools over adding new ones. Preserve upstream tool schemas, results and error status unless a change is documented in `docs/behaviors.md`.
- Pin the upstream `tools/list` schema hash and log a warning on drift; never fail silently after an upstream update.
- Keep credentials, tunnel IDs, host-specific service configuration and real memory contents out of Git.
- Validate with `go vet ./...`, `go test -race ./...` and `go build ./cmd/mnemosyne-mcp-bridge`.
- Stamp builds with SemVer build metadata `<base>+local.<short-sha>[.dirty]` (CLI `--version`, MCP server info, startup log, `/healthz`).
