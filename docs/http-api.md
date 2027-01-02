# HTTP API reference

The full HTTP surface, request IDs, the request log and health webhooks. The short version lives in the [README](../README.md).

## Endpoints

| Path | Auth | Purpose |
| --- | --- | --- |
| `POST /v1/chat/completions`, `/v1/messages`, `/v1/embeddings`, `GET /v1/models` | virtual key | Role-based model calls (OpenAI and Anthropic formats) |
| `POST /mcp` | virtual key | Aggregated MCP switchboard (Streamable HTTP) |
| `GET /api/v1/catalog` | virtual key | Tool catalog and upstream health |
| `GET /v1/budget/receipts`, `GET /v1/budget/receipts/{id}` | virtual key | The caller key's budget receipts and settled/hold state |
| `/api/v1/admin/{mcp,roles,providers}/...` | admin token | Runtime create, update, delete and test |
| `/api/v1/admin/keys/...` | admin token | Read keys and change their namespace and tool scope at runtime |
| `/api/v1/admin/budget/...` | admin token | Budget scopes, ledger entries/receipts, holds, denials and authoritative resolution |
| `GET /ui` | admin token (sign in on the page) | Control panel; signed out it shows only the sign-in form |
| `GET /healthz`, `GET /readyz` | none | Liveness and readiness |

Model tools carry no Waygate timeout of their own: a model call ends only when the client disconnects or the upstream finishes or fails. See [configuration.md](configuration.md) for the `timeout_seconds` setting on MCP upstreams.

## Request IDs

Every response carries an `X-Request-Id` header. Waygate keeps a caller-supplied `X-Request-Id` (up to 128 printable characters) and otherwise makes one; a caller-supplied ID is not checked for uniqueness, so treat it as a correlation hint, not proof of origin.

## The request log

When a model call ends, Waygate writes one log line to stderr with that ID, the endpoint, role, the provider and model that served the call (`fallback=true` when a fallback target answered), whether it streamed, the duration, time to first token, token counts and how it ended:

- `done`: the call completed (for a stream, the model sent its finish reason).
- `client_cancel`: the client disconnected first.
- `shutdown`: Waygate was stopping and cancelled the call after its 10-second grace period.
- `deadline`: the caller's own context deadline expired; Waygate sets none.
- `upstream_error`: the provider failed, including connection and upstream timeouts.

A call whose upstream never answers and whose client stays connected writes no line until one of them ends it. Example:

```text
level=INFO msg="model call" request_id=e2e-trace-42 endpoint=chat role=deep provider=up model=m stream=false fallback=false duration_ms=54 end=done prompt_tokens=5 completion_tokens=1
```

## Shutdown behaviour

Waygate never ends a model call on its own: a call runs until the upstream finishes or fails, or until the client disconnects. A client disconnect cancels the upstream call at once, streaming or not, including while the upstream is still reading the prompt: Waygate closes the upstream connection. The one exception is shutdown: on SIGTERM Waygate stops accepting connections, gives in-flight calls 10 seconds, then cancels them and exits within 15 seconds. A stream cut this way ends with an error event of type `server_shutdown` instead of `[DONE]`, and a non-streaming call gets a 503 with the same type, so clients know to retry. In-flight MCP tool calls are cancelled at the same point. The request log records such calls with `end=shutdown`.

Images returned by tools (an `image_url` part in a `role: tool` message, or an image in an Anthropic `tool_result`) reach the model in a user message placed right after the tool results, because the OpenAI wire takes text only in tool messages; the tool message keeps its text and a note pointing to the image.

## Upstream health and webhooks

Waygate tracks latency, error rates and consecutive failures for every upstream (`health` section in the config: window size, failure threshold, optional periodic `/healthz` probes). It can send deduplicated FIRING/RESOLVED webhooks (generic JSON or ntfy) when a tool server or model backend breaks. The control panel and the catalog say whether a failing upstream is down, misconfigured or answering with errors, and do not count a missing optional feature as a fault.
