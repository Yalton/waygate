# Waygate Specification (`v0.1` — Pre-Audit Plan)

- **Date:** 2026-12-01
- **Location:** `/data/fast/Projects/Tech/AI/Waygate`
- **Language / License Goal:** Go (wrapping [maximhq/bifrost](https://github.com/maximhq/bifrost), Apache-2.0), shippable standalone open-source project with zero bespoke homelab names in source code.

---

## 1. Purpose

Provide a single network switchboard for agentic engineering and automation ecosystems:
1. **Model Outlet (`/v1/*`):** Wraps Bifrost's Go engine to expose role-based model aliases (`local-fast`, `local-deep`, `frontier`, `embed`, or user-defined roles) with automatic provider fallback, virtual keys, and budget caps. Waygate sets no deadline on model calls: a call ends only when the upstream finishes or fails, or when the client disconnects. A disconnect cancels the upstream call at once, streaming or not; Bifrost closes the upstream socket when the request context is cancelled. Bifrost's provider request timeout and stream idle timeout are set beyond any real call; roles and providers have no `timeout_seconds`.
2. **Tool Outlet (`/mcp`):** Multiplexes registered upstream MCP servers (Streamable HTTP and managed stdio subprocesses) behind one authenticated Streamable HTTP MCP endpoint with `<namespace>.<tool>` prefixing, per-token allowlists, and connection pooling.
3. **Service Directory & Health Surface (`/api/v1/catalog`, `/healthz`, Web UI):** Serves a machine-readable directory of registered capabilities/upstreams, live status, and optional state-transition failure webhooks when an upstream errors repeatedly.

---

## 2. Planned Implementation Breakdown (Ready for Beads)

1. **Bootstrap Go module & Bifrost embedded/sidecar runner (`waygate serve`):**
   - Single config file (`waygate.yaml` + env var interpolation, `.env.example` included, zero hardcoded hosts/models).
   - Exposes `/healthz`, `/readyz`, and Bifrost-backed `/v1/chat/completions`, `/v1/messages`, `/v1/embeddings`, and `/v1/models` mapped to configured role aliases (`fast`/`local-fast`, `background`, `deep`/`local-deep`, `judge`, `frontier`, `embed`).
   - **Drop-in `ancilla/inference-router` parity (added post-audit):** Supports per-role `allow_fallback: false` (fail-fast when required by operator policy), per-role JSON body parameter rules (`params` for defaults where caller keys win, `param_map` for translating specific string values such as `reasoning_effort: {medium: high}`, and `param_overrides` for forcing values over caller keys — applied in order `params` → caller → `param_map` → `param_overrides`, with nested objects deep-merged), and priority-header upstream token selection (e.g. mapping `X-Ancilla-Priority` or configurable priority headers to foreground/background GPU scheduler tokens) so `Waygate` replaces `ancilla/inference-router` 1-for-1 without running two routers.
2. **Streamable HTTP MCP Switchboard (`/mcp`):**
   - Aggregates upstream Streamable HTTP MCP servers (and optional local stdio servers, which receive only a fixed set of basic variables such as `PATH`, `HOME` and the locale from Waygate's environment plus their own declared `env`) with persistent HTTP keep-alive pools, `<namespace>__<tool>` / `<namespace>.<tool>` routing, `tools/list` caching (a namespace's cached list is dropped when a new client session permitted to use that namespace starts with `initialize` on `/mcp`, when an upstream emits `notifications/tools/list_changed` or resets/restarts its session, and when an MCP server is added or removed at runtime, so an upstream schema change is never masked for a session that starts after it; within the TTL a session otherwise keeps its cached list because Waygate pushes no `listChanged` notifications to clients), and per-virtual-key namespace permissions. A key may also carry `allowed_tools` (`<namespace>__<tool>`, `<namespace>__*` or `*`): `tools/list`, `tools/call` and the catalog then cover only those tools, a refused call returns JSON-RPC error -32003 without reaching the upstream, and resources and prompts of a namespace need `<namespace>__*`. A key may also carry `allowed_tool_args` (`{"<namespace>__<tool>": {"<argument>": ["value", ...]}}`): a call to that tool must pass each listed argument as one of its allowed strings, or it is refused with -32003 without reaching the upstream, and `tools/list` shows the allowed values as an `enum` on those arguments. An allowed value ending in `*` is a prefix (`order:*`). An argument name ending in `[]` (`"labels[]"`) limits an array argument instead: it may be absent, null or empty, every element must be an allowed string, and `tools/list` narrows its `items` and keeps it optional. An argument name ending in `!` with an empty value list (`"parent!": []`) forbids the argument: a call that passes it non-null is refused, and `tools/list` removes it from the schema. Tool results are passed through unchanged when they are valid MCP `CallToolResult`s; when an upstream sends `structuredContent` that is not an object (a bare list, for one), or no `content` list, Waygate wraps the value as `structuredContent: {"result": <value>}` and adds a text block holding the JSON, so strict clients accept it. Prompts and resources are optional in MCP: Waygate asks an upstream for them only when its `initialize` answer declared them, and re-reads that answer after a session reset and every 10 minutes for a server without sessions. Tool lists load in parallel, each for at most 30 s, and a load goes on when the caller that started it has gone, so a closed page never leaves an error behind.
3. **Failure Detection & Webhook Emitter:**
   - Rolling health window per upstream MCP and model provider; emits deduplicated `FIRING` / `RESOLVED` webhook events (compatible with `opmodel-mcp` `report_incident` and `ntfy` JSON webhooks) when an upstream fails `N` consecutive calls or `/healthz` probes. A refusal that is the caller's own mistake (unknown tool, bad arguments) or an unsupported optional list is an answer, not a failure.
   - Reported `state` is about now: `healthy`; `degraded` (the last call failed, or at least 3 and a quarter of the last 15 minutes' calls failed and no 3 calls in a row have worked since); `firing` (`N` failures in a row, until a call works); `unknown` (no calls, or only an old failure). While degraded or firing, `last_error` and `cause` say why: `down` (no answer), `misconfigured` (wrong address, credentials, certificate or command) or `erroring` (it answers with errors). `recent_failures` / `recent_total` cover the last 15 minutes; the totals cover the time since start.
4. **Minimal Web UI & Client Bootstrap Generator (`waygate client-config`):**
   - Lightweight status & route page showing registered roles, MCP namespaces, a searchable tool list folded by namespace, what is failing now and why, and one-command client snippet generator for Claude Code, Codex, Antigravity, and OpenCode.

---

## 3. HTTP API (as built)

Every route the server registers, written exactly as it appears in `internal/server/http.go` and `internal/server/admin.go`. "Client key" means a virtual key, from `auth.virtual_keys` or created through `POST /api/v1/admin/keys`, sent as `Authorization: Bearer <key>`. A key in waygate.yaml has exactly one of `key` (the secret, usually `${VAR}`) and `key_sha256` (64 lowercase hex digits of its SHA-256); a key created at runtime is stored only as its SHA-256 in the state file. "Admin" means `WAYGATE_ADMIN_TOKEN` as a bearer token or the session cookie set by `POST /ui/login`; client keys get 403 on admin routes, and admin routes return 503 when no admin token is configured. Errors are JSON: `{"error": {"type": "...", "message": "..."}}` (OpenAI style) everywhere except `POST /v1/messages`, which returns the Anthropic error shape.

### Health and UI

| Route | Auth | Purpose |
| --- | --- | --- |
| `GET /healthz` | none | Liveness: `{"status":"ok"}` |
| `GET /readyz` | none | Readiness: 503 until the router has loaded providers and roles |
| `GET /ui` | admin to view and edit | Control panel; without an admin session it renders only the sign-in form and no configuration or health |
| `POST /ui/login` | admin token in the JSON body | Sets an HttpOnly admin session cookie |
| `POST /ui/logout` | none | Clears the admin session cookie |
| `GET /favicon.ico` | none | Embedded favicon |
| `GET /ui/logo.png` | none | Embedded logo shown in the control panel header |

### Model routing (`/v1`)

| Route | Auth | Purpose |
| --- | --- | --- |
| `GET /v1/models` | client key | Roles the key may use, as OpenAI-style models (includes optional `context_length` and `max_output_tokens` when set on a role) |
| `POST /v1/chat/completions` | client key | OpenAI chat completions; `model` names a role |
| `POST /v1/messages` | client key | Anthropic messages; `model` names a role |
| `POST /v1/embeddings` | client key | OpenAI embeddings; `model` names a role |
| `GET /v1/budget/receipts` | client key | Budget receipts for the calling virtual key |
| `GET /v1/budget/receipts/{id}` | client key | One budget receipt, only when owned by the calling virtual key |

On shutdown (SIGTERM) Waygate gives in-flight calls 10 s, then cancels them and exits within 15 s. A cut stream ends with an error event of type `server_shutdown` (OpenAI) or an `api_error` event (Anthropic) instead of a normal end; a cut non-streaming call gets 503 with the same error type. In-flight `/mcp` tool calls are cancelled at the same point. Clients should retry.

### MCP switchboard and catalog

| Route | Auth | Purpose |
| --- | --- | --- |
| `POST /mcp` | client key | Streamable HTTP MCP endpoint aggregating every enabled upstream as `<namespace>__<tool>` |
| `DELETE /mcp` | client key | MCP session termination; returns 204 (Waygate keeps no per-session state) |
| `GET /api/v1/catalog` | client key | Roles, MCP namespaces and tools, and upstream health the key may see. Each namespace has a `status` (`ok`, `loading`, or the failure cause `down`, `misconfigured`, `erroring`) and `not_offered`, the optional MCP features it lacks |
| `POST /api/v1/catalog/refresh` | client key | Same as the catalog, after re-fetching every upstream tool list |

With `caller_header` set on an HTTP MCP server, Waygate sends the name of the calling virtual key in that header on `tools/call`, `resources/read` and `prompts/get`. The name comes from the key the request was authenticated with, so a caller cannot choose another one, and the server must accept the header only together with Waygate's own token. Session setup and tool-list loads are shared by all callers and carry no name; neither do calls when no virtual keys are configured. The server sees a renamed or re-created key by its name alone.

### Admin API

`PUT` creates or replaces, applies at once without a restart, and persists to the state file. Responses redact secrets as `••••••••`; sending that placeholder back on `PUT` or `test` keeps the saved value. A secret value in a `PUT` is written to the state file encrypted with `WAYGATE_STATE_KEY`, or kept as written when it is a `${VAR}` reference; without the key a plain secret gets 400 `validation_error`.

| Route | Purpose |
| --- | --- |
| `GET /api/v1/admin/mcp` | List MCP servers |
| `GET /api/v1/admin/mcp/{namespace}` | Read one MCP server |
| `PUT /api/v1/admin/mcp/{namespace}` | Create or replace an MCP server; `enabled: false` keeps it saved but stops serving and tracking it |
| `DELETE /api/v1/admin/mcp/{namespace}` | Remove an MCP server |
| `POST /api/v1/admin/mcp/{namespace}/test` | Connect to a draft (request body) or saved server and list its tools, without saving |
| `GET /api/v1/admin/roles` | List roles |
| `GET /api/v1/admin/roles/{role}` | Read one role |
| `PUT /api/v1/admin/roles/{role}` | Create or replace a role |
| `DELETE /api/v1/admin/roles/{role}` | Remove a role |
| `GET /api/v1/admin/providers` | List providers |
| `GET /api/v1/admin/providers/{provider}` | Read one provider |
| `PUT /api/v1/admin/providers/{provider}` | Create or replace a provider |
| `DELETE /api/v1/admin/providers/{provider}` | Remove a provider |
| `GET /api/v1/admin/keys` | List virtual keys: name, roles, namespaces, tools, `source` (`waygate.yaml` or `runtime`), and which fields were changed at runtime. Never returns key secrets or hashes |
| `POST /api/v1/admin/keys` | Create a key: `{"name", "allowed_roles", "allowed_namespaces", "allowed_tools"?}`. Roles and namespaces are required (`["none"]` gives no model access; `["*"]` all). Returns 201 `{"key", "secret"}` with `Cache-Control: no-store`; the secret is never returned again. 409 when the name exists. The key works at once and survives restarts |
| `DELETE /api/v1/admin/keys/{name}` | Delete a key created through `POST`; 409 for a waygate.yaml key |
| `GET /api/v1/admin/keys/{name}` | Read one virtual key (no secret) |
| `PUT /api/v1/admin/keys/{name}` | Change only `allowed_namespaces`, `allowed_tools` and/or `allowed_tool_args` (replaced whole; `{}` clears it) of a key; omitted fields keep their value. An empty list is refused (it would mean "allow all"; send `["*"]`), and a newly added namespace must be a configured MCP server |
| `DELETE /api/v1/admin/keys/{name}/override` | Drop the key's runtime scope change; the scope it was defined or created with applies again |
| `GET /api/v1/admin/budget/scopes` | List budget scope summaries (cap, held, reserved, settled, remaining, blocked reason) |
| `GET /api/v1/admin/budget/scopes/{scope}` | Read one budget scope summary |
| `PUT /api/v1/admin/budget/scopes/{scope}` | Create or replace a budget scope; validates, persists to the state file and reloads |
| `DELETE /api/v1/admin/budget/scopes/{scope}` | Remove a budget scope (tombstones a `waygate.yaml` scope) |
| `GET /api/v1/admin/budget/entries` | List budget ledger entries/receipts; query `scope`, `status`, `limit` |
| `GET /api/v1/admin/budget/entries/{id}` | Read one ledger entry/receipt |
| `POST /api/v1/admin/budget/entries/{id}/resolve` | Resolve a held or over-reserved entry with authoritative `settled_usd` and/or usage tokens, optional provider/billing ids and note |
| `GET /api/v1/admin/budget/holds` | List outstanding reservations and ambiguous held entries; query `scope` |
| `GET /api/v1/admin/budget/denials` | List durable denial audit records; query `scope`, `limit` |

### Budget admission and cost ledger

A budget scope matches a virtual key name and role (`budget.scopes.<name>` with `keys`, `roles`, `cap_usd`, `max_input_tokens`, `max_output_tokens`, `image_tokens`, `max_attempts` and `prices`). Before every budgeted provider forward, Waygate atomically reserves worst-case cost (request bytes + per-image tokens, bounded output tokens times `n`, times retry attempts) in a durable JSON ledger (atomic write + file and parent-directory fsync, mode 0600), denying unaffordable requests with HTTP 402 `budget_error` before any provider call and recording a denial audit entry. On first run Waygate creates an empty ledger and `<ledger>.initialized` marker; a missing ledger whose marker exists, an unreadable ledger or a corrupt, blank, truncated or structurally invalid ledger (missing/unsupported `version` or missing/null `entries`) fails startup without rewriting the file instead of starting empty. Any ledger persistence failure fails closed: the operation returns a denial/error, its in-memory mutation is rolled back, and the process blocks further budget admissions until restarted. Settled responses count uncached input, cached input, cache write and output tokens once each from provider usage; over-reservation preserves actual cost and flags/blocks until resolved. Missing usage, lost replies, disconnects, upstream errors, route drift/fallback or restart recovery retain the full reservation as `held` and block new admissions in that scope until authoritative resolution. Every admitted request carries `X-Waygate-Budget-Receipt-Id` and can be fetched by its virtual key at `/v1/budget/receipts/{id}`. Roles in a budget scope with fallback targets are refused admission.
