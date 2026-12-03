# OpenAI API Compatibility Proxy (`openai-compat-proxy`)

`openai-compat-proxy` is a standalone, Go-standard-library, loopback-only HTTP proxy (`cmd/openai-compat-proxy`, `internal/compatproxy`) designed to translate legacy OpenAI Chat Completions parameters sent by unmodified Mnemosyne 4.0.0 (`max_tokens`, `temperature`, `stop`) into the parameter set accepted by `gpt-6-luna` on `https://api.openai.com/v1/chat/completions`.

For a new host, follow `docs/deployment.md` on this repository's `main` branch. It covers both checkouts, the two OpenAI API routes, and the systemd dependencies for boot.

## Empirical Parameter Probing Evidence (`gpt-6-luna`)

All probing used minimal synthetic requests against `https://api.openai.com/v1/chat/completions` with `model: "gpt-6-luna"` and `max_completion_tokens` (no real memory data):

1. Legacy baseline (prior synthetic call): `max_tokens=2048, temperature=0, stop=["</s>", "<|user|>"]` -> `HTTP 400`, `code="unsupported_parameter"`, `param="max_tokens"`.
2. Corrected baseline (prior synthetic call): `max_completion_tokens=2048` (no `temperature`, no `stop`) -> `HTTP 200`.
3. Isolated `temperature=0` probe (with `max_completion_tokens=16`, no `stop`):
   - `HTTP 400`, `type="invalid_request_error"`, `code="unsupported_value"`, `param="temperature"` (`"Unsupported value: 'temperature' does not support 0 with this model. Only the default (1) value is supported."`).
4. Isolated `stop=["</s>", "<|user|>"]` probe (with `max_completion_tokens=16`, no `temperature`):
   - `HTTP 400`, `type="invalid_request_error"`, `code="unsupported_parameter"`, `param="stop"` (`"Unsupported parameter: 'stop' is not supported with this model."`).

Accordingly, the `gpt-6-luna` profile:
- Converts `max_tokens` (strict positive integer) -> `max_completion_tokens` (exact value preserved).
- Retains `max_completion_tokens` if already present (strict positive integer).
- Rejects requests specifying both `max_tokens` and `max_completion_tokens` simultaneously (`HTTP 400`).
- Drops `temperature` and `stop`.
- Preserves `messages`, `model`, `response_format`, and all unrelated fields verbatim (no default `response_format` injection, no automatic token-budget increase, no model fallback).

## Semantics, Behavioral Notes & Conditional Limitations

- **Sampling (`temperature` removal & determinism loss)**: Because `gpt-6-luna` rejects non-default `temperature` (e.g. `0`) and only supports the default (`1`), dropping `temperature` changes deterministic `temperature=0` requests to model-default sampling (`1`). Callers cannot rely on `temperature=0` for repeatable/deterministic extraction outputs.
- **Token budget (`max_completion_tokens`)**: On reasoning-capable models, `max_completion_tokens` caps combined reasoning + visible output tokens. The proxy preserves the caller's integer budget verbatim without inflating it; callers sending small budgets may receive empty visible content with `finish_reason="length"` if reasoning consumes the budget.
- **No streaming**: Requests with `stream: true` are rejected with `HTTP 400` (`streaming_not_supported`).
- **Strict null-parameter rejection (intentional)**: `stream` must be a JSON boolean and `max_tokens` / `max_completion_tokens` must be positive JSON integers. Sending `null` for these fields is rejected with `HTTP 400` rather than coerced or stripped, preserving strict validation semantics for Mnemosyne 4.0.0.
- **LLM conflict detector**. Mnemosyne's separate conflict detector requires an HTTPS endpoint. Configure `MNEMOSYNE_CONFLICT_LLM_BASE_URL` explicitly if enabling it. The loopback HTTP route in this guide is for Chat Completions used by the summary client.
- **Upstream LLM double call**: Unmodified Mnemosyne `remember(..., extract=True)` may issue multiple Chat Completions requests per invocation (for example, extraction plus secondary processing/conflict checks when enabled). Each outbound call is billed independently by OpenAI; the proxy enforces `upReq.GetBody = nil` so the proxy itself never adds automatic retries on top.

## Endpoints & Unsupported Surfaces

- `GET /healthz`: Returns `200 OK` JSON (`status`, `service`, `version`) locally with no external API call.
- `POST /v1/chat/completions`: Validated, transformed, and forwarded once (no automatic retries) to `https://api.openai.com/v1/chat/completions`.
- **Unsupported endpoints**: All other paths (including `/v1/embeddings`, `/v1/responses`, `/v1/models`, and trailing-slash variants) return `404 Not Found`. Non-matching HTTP methods return `405 Method Not Allowed`.

## Security & Operational Bounds

- **Loopback only**: Default `127.0.0.1:8798`; non-loopback, hostname, missing, empty (`127.0.0.1:`), or zero (`127.0.0.1:0`) port listen addresses are rejected at startup. No public Caddy or tunnel exposure.
- **Fixed upstream**: Hardcoded to `https://api.openai.com/v1/chat/completions` in `cmd/openai-compat-proxy`. Redirects are disabled (`http.ErrUseLastResponse`); any `3xx` upstream response is converted to `502 Bad Gateway` (`upstream_redirect_forbidden`) and `Location` headers are never forwarded. Ambient `HTTP_PROXY`/`HTTPS_PROXY` env vars are ignored (`Transport.Proxy = nil`).
- **Header hygiene**: Inbound hop-by-hop and forwarding headers (`Connection`, `X-Forwarded-*`, `Forwarded`, `X-Real-IP`, `Via`, etc.) are not forwarded. Duplicate `Authorization` or `Content-Type` headers are rejected (`401` / `415`).
- **Auth**: Requires a single valid `Authorization: Bearer <token>` header; forwarded upstream without storing or logging the key.
- **Strict JSON**: Rejects malformed JSON, trailing data, non-object bodies, duplicate JSON keys at any depth, JSON nesting deeper than `64` levels (`400`), and ambiguous parameter types.
- **Resource bounds**: Request body max `2 MiB` (`413`), response body max `4 MiB` (`502`), max concurrency `4` with bounded queue (`4`, returning `503 server_busy` on saturation or wait timeout), request/upstream timeout `60s` (`504`) applied before semaphore acquisition (aligned with `http.Server.WriteTimeout = RequestTimeout + 20s` and `server.Shutdown` deadline `RequestTimeout + 20s`), client cancellation propagation (`499 canceled` including during response reads), and `upReq.GetBody = nil` to prevent `net/http` (HTTP/1.1 or HTTP/2) from automatically retrying chargeable POSTs.
- **Log hygiene**: Logs only allowlisted metadata (`method`, `path`, `status`, `duration_ms`, `outcome`, allowlisted `model`, `transforms`, numeric `usage`, allowlisted `finish_reason`). Never logs request bodies, prompts, arbitrary keys, raw upstream errors, or credentials.

## Build, Run & Rollback

```bash
make build-openai-compat-proxy
./bin/openai-compat-proxy --version
./bin/openai-compat-proxy --listen 127.0.0.1:8798 --request-timeout 60s --max-concurrency 4
```

Systemd template: [`deploy/openai-compat-proxy.service`](../deploy/openai-compat-proxy.service) (uses `%h/.local/bin/openai-compat-proxy` and `TimeoutStopSec=95s` to exceed the `80s` graceful shutdown deadline). Point `~/.local/bin/openai-compat-proxy` (symlink) at the active binary (for example, a staged release binary pre-merge or `/data/mnemosyne-mcp-bridge/main/bin/openai-compat-proxy` post-merge), or override `ExecStart=` via a systemd drop-in. External staging/cutover runbooks should ensure that symlink or drop-in targets the intended binary rather than assuming `main/bin` exists pre-merge.

### Environment Variables, Fallback & Systemd Ordering

- **Chat Completions credentials**. The standalone Mnemosyne 4.0.0 summary client reads `MNEMOSYNE_LLM_API_KEY` to populate the bearer header. Set it explicitly in `~/.config/mnemosyne/env`. `OPENAI_API_KEY` can supply the embedding client credentials separately.
- **Base URL & Model**: When routing through the proxy, set `MNEMOSYNE_LLM_BASE_URL=http://127.0.0.1:8798/v1` and `MNEMOSYNE_LLM_MODEL=gpt-6-luna`.
- **Systemd ordering**: If enabled in production, `openai-compat-proxy.service` must start before `mnemosyne-mcp-upstream.service` (e.g. add `Wants=openai-compat-proxy.service` and `After=openai-compat-proxy.service` in a drop-in for `mnemosyne-mcp-upstream.service`).

### Rollback (if ever enabled in production)

> **Warning**: Reverting *only* `MNEMOSYNE_LLM_BASE_URL=https://api.openai.com/v1` while leaving `MNEMOSYNE_LLM_MODEL=gpt-6-luna` will **fail with HTTP 400** because unmodified Mnemosyne 4.0.0 sends `max_tokens`, `temperature=0`, and `stop` directly to OpenAI, which `gpt-6-luna` rejects.

1. Restore the complete backed-up LLM configuration in `~/.config/mnemosyne/env` (`MNEMOSYNE_LLM_BASE_URL`, `MNEMOSYNE_LLM_MODEL`, `MNEMOSYNE_LLM_API_KEY` / `OPENAI_API_KEY`, and any provider settings), **or** explicitly disable remote LLM extraction if no compatible direct model is configured.
2. Remove any `openai-compat-proxy.service` systemd drop-in dependency on `mnemosyne-mcp-upstream.service`, run `systemctl --user daemon-reload`, and restart `mnemosyne-mcp-upstream.service` (and `mnemosyne-mcp.service` if needed).
3. Verify service availability (`GET /healthz` on the bridge and a basic MCP tool call).
4. Disable and stop the proxy: `systemctl --user disable --now openai-compat-proxy.service`.
