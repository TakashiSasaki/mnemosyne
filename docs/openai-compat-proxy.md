# OpenAI API Compatibility Proxy (`openai-compat-proxy`)

`openai-compat-proxy` is a standalone, Go-standard-library, loopback-only HTTP proxy (`cmd/openai-compat-proxy`, `internal/compatproxy`) designed to translate legacy OpenAI Chat Completions parameters sent by unmodified Mnemosyne 4.0.0 (`max_tokens`, `temperature`, `stop`) into the parameter set accepted by `gpt-6-luna` on `https://api.openai.com/v1/chat/completions`.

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

## Semantics & Behavioral Notes

- **Sampling (`temperature` removal)**: Because `gpt-6-luna` rejects non-default `temperature` (e.g. `0`) and only supports the default (`1`), dropping `temperature` changes deterministic `temperature=0` requests to model-default sampling (`1`).
- **Token budget (`max_completion_tokens`)**: On reasoning-capable models, `max_completion_tokens` caps combined reasoning + visible output tokens. The proxy preserves the caller's integer budget verbatim without inflating it; callers sending small budgets may receive empty visible content with `finish_reason="length"` if reasoning consumes the budget.
- **No streaming**: Requests with `stream: true` are rejected with `HTTP 400` (`streaming_not_supported`).

## Endpoints & Unsupported Surfaces

- `GET /healthz`: Returns `200 OK` JSON (`status`, `service`, `version`) locally with no external API call.
- `POST /v1/chat/completions`: Validated, transformed, and forwarded once (no automatic retries) to `https://api.openai.com/v1/chat/completions`.
- **Unsupported endpoints**: All other paths (including `/v1/embeddings`, `/v1/responses`, `/v1/models`, and trailing-slash variants) return `404 Not Found`. Non-matching HTTP methods return `405 Method Not Allowed`.

## Security & Operational Bounds

- **Loopback only**: Default `127.0.0.1:8798`; non-loopback or hostname listen addresses are rejected at startup. No public Caddy or tunnel exposure.
- **Fixed upstream**: Hardcoded to `https://api.openai.com/v1/chat/completions` in `cmd/openai-compat-proxy`. Redirects are disabled (`http.ErrUseLastResponse`) and `Location` headers are never forwarded. Ambient `HTTP_PROXY`/`HTTPS_PROXY` env vars are ignored (`Transport.Proxy = nil`).
- **Header hygiene**: Inbound hop-by-hop and forwarding headers (`Connection`, `X-Forwarded-*`, `Forwarded`, `X-Real-IP`, `Via`, etc.) are not forwarded.
- **Auth**: Requires a single valid `Authorization: Bearer <token>` header; forwarded upstream without storing or logging the key.
- **Strict JSON**: Rejects malformed JSON, trailing data, non-object bodies, duplicate JSON keys at any depth, and ambiguous parameter types.
- **Resource bounds**: Request body max `2 MiB` (`413`), response body max `4 MiB` (`502`), max concurrency `4`, upstream timeout `60s` (`504`) with client cancellation propagation, zero automatic paid POST retries.
- **Log hygiene**: Logs only allowlisted metadata (`method`, `path`, `status`, `duration_ms`, `outcome`, allowlisted `model`, `transforms`, numeric `usage`, allowlisted `finish_reason`). Never logs request bodies, prompts, arbitrary keys, raw upstream errors, or credentials.

## Build, Run & Rollback

```bash
make build-openai-compat-proxy
./bin/openai-compat-proxy --version
./bin/openai-compat-proxy --listen 127.0.0.1:8798 --request-timeout 60s --max-concurrency 4
```

Systemd template: [`deploy/openai-compat-proxy.service`](../deploy/openai-compat-proxy.service).

**Rollback** (if ever enabled in production):
1. Restore `MNEMOSYNE_LLM_BASE_URL=https://api.openai.com/v1` in `~/.config/mnemosyne/env` and restart `mnemosyne-mcp-upstream.service`.
2. `systemctl --user disable --now openai-compat-proxy.service`.
