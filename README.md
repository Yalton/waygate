<p align="center"><img src="docs/images/logo.png" alt="Waygate logo" width="128"></p>

# Waygate

**Waygate** is a single-binary **MCP switchboard and role-based model gateway** written in Go. It builds on [Bifrost (`maximhq/bifrost`)](https://github.com/maximhq/bifrost) (Apache-2.0).

Every AI coding harness and automation (Claude Code, Codex, Antigravity, OpenCode, Hermes, headless container fleets) gets **one URL for all MCP tools** and **one URL for role-based LLM calls**. You no longer need hardcoded IPs, ports, model strings, or a ten-server `.mcp.json` on each machine.

![Waygate control panel: what is failing now, MCP switchboard, searchable tools and virtual keys](docs/images/dashboard.png)

## What it does

1. **Role-based LLM routing (via Bifrost).** Callers ask for an abstract role (`local-fast`, `local-deep`, `frontier`, `embed`) over an OpenAI- or Anthropic-compatible `/v1` API. Swapping the model behind a role is one config change in Waygate, with no code edits in the repositories that call it. Roles can fall back to other providers. Waygate never ends a model call on its own: a call runs until the upstream finishes or fails, or until the client disconnects. A client disconnect cancels the upstream call at once, streaming or not, including while the upstream is still reading the prompt: Waygate closes the upstream connection. Roles and providers have no timeout setting. The one exception is shutdown: on SIGTERM Waygate stops accepting connections, gives in-flight calls 10 seconds, then cancels them and exits within 15 seconds. A stream cut this way ends with an error event of type `server_shutdown` instead of `[DONE]`, and a non-streaming call gets a 503 with the same type, so clients know to retry. In-flight MCP tool calls are cancelled at the same point. The request log records such calls with `end=shutdown`. An image a tool returns (an `image_url` part in a `role: tool` message, or an image in an Anthropic `tool_result`) reaches the model in a user message placed right after the tool results, because the OpenAI wire takes text only in tool messages; the tool message keeps its text and a note pointing to the image.
2. **Unified MCP switchboard.** Waygate aggregates upstream Streamable HTTP and stdio MCP servers behind one `/mcp` endpoint. Tools are namespaced as `<namespace>__<tool>` (for example `memory__search_nodes`), and each virtual key can be limited to certain namespaces (`allowed_namespaces`) or to single tools (`allowed_tools`, for example `["vapula__submit_job", "docs__*"]`). Upstream bearer tokens stay on the Waygate host.
3. **Call health and failure webhooks.** Waygate tracks latency, error rates and consecutive failures for every upstream. It can send deduplicated FIRING/RESOLVED webhooks (generic JSON, `ntfy`, or an operation map) when a tool server or model backend breaks. The control panel and the catalog say whether a failing upstream is down, misconfigured or answering with errors, and do not count a missing optional feature as a fault.
4. **Live control plane.** MCP servers, roles and providers can be added, edited, tested and removed at runtime from the web UI, the admin API or the CLI. Changes apply without a restart and persist to a JSON state file that overlays the YAML config.

## When Waygate is down

Waygate is one process on one host. When it stops, every client that reaches models or tools only through it loses both at once:

- Model calls to `/v1` fail with a connection error. A client with no model route of its own (Hermes on the workstation, whose `model.base_url` is Waygate's `/v1`) can no longer think at all.
- Every MCP tool behind `/mcp` disappears. Tools the client runs itself, such as local stdio servers, keep working.
- Role fallbacks do not help here: they live inside Waygate and cover a provider that fails, not Waygate itself. A fallback that survives a Waygate outage has to be configured in the client and point past Waygate, for example straight at the model server.

Upstream bearer tokens stay on the Waygate host, so a client cannot fall back to an MCP server directly without being given its own credential.

## Add MCP servers from the web UI

Sign in to `/ui` with the admin token, then click **+ Add MCP Server**. Pick `http` and give a URL, a bearer token and any extra headers, or pick `stdio` and give the command line (quote arguments that contain spaces) and any environment variables. Values may reference `${ENV_VAR}`. A stdio server gets only `PATH`, `HOME`, `USER`, `SHELL`, `TERM`, the locale, `TZ` and `TMPDIR` from Waygate's own environment, plus the variables you give it; Waygate's admin token and keys are never passed on, so name anything else it needs, for example `GITHUB_TOKEN=${GITHUB_TOKEN}`. You can also set a health URL and turn a server off without deleting it. **Test Connection** starts the server and lists the tools it found before you save. Saved secrets are shown masked and are kept unless you change them.

![Add MCP Server dialog for a stdio server with a quoted path argument, an environment variable and a successful connection test](docs/images/add-mcp.png)

After you save, the new namespace's tools are available on `/mcp` right away. The same works from a terminal:

```bash
waygate mcp add docs http://docs-host:9100/mcp --bearer '${DOCS_MCP_TOKEN}' --description "Docs search"
waygate mcp test docs
waygate mcp list
```

To add GitHub's hosted MCP server, put `GITHUB_PERSONAL_ACCESS_TOKEN=<token>` in `github-mcp.env` next to `compose.yaml` (mode 0600; Compose loads it when it exists), recreate the container, then register it with a reference rather than the token:

```bash
waygate mcp add github https://api.githubcopilot.com/mcp/ \
  --bearer '${GITHUB_PERSONAL_ACCESS_TOKEN}' \
  --header 'X-MCP-Toolsets=repos,issues,pull_requests,actions' \
  --description "GitHub (hosted MCP)"
```

Tokens for other MCP upstreams go in `mcp-secrets.env` the same way: one `NAME=value` per line, mode 0600, registered as `--bearer '${NAME}'`.

## Change what a key can reach

A key is defined in `waygate.yaml` or created at runtime. Which MCP namespaces and tools a key may reach can change at runtime, persists in the state file and needs no restart. In `/ui` the **Virtual Keys** panel shows each key's scope (never its secret); **MCP Tools** above it searches every tool by name or description. **Edit** picks namespaces and tools and **Reset** discards the runtime change. From a terminal:

```bash
waygate key list
waygate key grant paperclip agora          # add a namespace
waygate key revoke paperclip agora         # remove one (never the last: an empty list allows all)
waygate key set paperclip --tools 'vapula__submit_job,agora__*'
waygate key reset paperclip                # back to waygate.yaml
```

A key can also be held to fixed values for one tool's arguments. Here the key may call `vapula__add_label` only with `label` set to `agent:hands-on`:

```bash
waygate key set supervisor --tool-arg vapula__add_label.label=agent:hands-on
waygate key set supervisor --tool-arg none   # clear the limits
```

In `waygate.yaml` the same limit is `allowed_tool_args: {vapula__add_label: {label: [agent:hands-on]}}`. Each listed argument must be present as one of its allowed strings; any other call is refused (JSON-RPC -32003) before it reaches the upstream. `tools/list` shows the allowed values as an `enum`. The limit names one tool exactly, with no `*`; the tool must still be allowed by `allowed_tools`.

A value ending in `*` allows every string starting with the text before it. An argument name ending in `[]` limits an array argument: the argument may be left out or empty, but every element must match an allowed value. Here `create_bead` may set only `order:` labels and `needs:owner`, so the key cannot add `fleet` or `agent:<id>`:

```bash
waygate key set supervisor --tool-arg 'vapula__create_bead.labels[]=order:*,needs:owner'
```

`tools/list` then narrows the argument's `items` (an `enum`, or `anyOf` with a `^prefix` pattern for prefix values) and leaves it optional.

An argument name ending in `!` with no values forbids the argument: a call that passes it (other than `null`) is refused, and `tools/list` drops it from the schema. Vapula's `create_bead` copies a parent bead's labels to the child, so a label limit also needs `parent` forbidden:

```bash
waygate key set supervisor --tool-arg 'vapula__create_bead.labels[]=order:*,needs:owner' --tool-arg 'vapula__create_bead.parent!='
```

In `waygate.yaml` that is `allowed_tool_args: {vapula__create_bead: {"labels[]": ["order:*", needs:owner], "parent!": []}}`.

Add `--json` for machine-readable output. Errors exit 1.

### Create a key

**New Key** in `/ui`, or from a terminal:

```bash
waygate key create picker --roles none --namespaces opmodel \
  --tools opmodel__work_items --secret-file ~/.config/picker/waygate.key
waygate key delete picker                  # only keys created this way
```

The secret is shown once (in the dialog, or written to the `--secret-file`, which must not exist yet and is created mode 0600; without the flag it is printed). Waygate stores only its SHA-256 in the state file, so a lost secret means a new key. `--roles none` gives the key MCP tools only. The key works at once, with no restart, and `waygate config export` writes it as `key_sha256`.

A key in `waygate.yaml` can be stored the same way: put `key_sha256: <hex>` in place of `key:`. `printf %s "$SECRET" | waygate key hash` prints the hash. Each key has exactly one of `key` and `key_sha256`; existing `key: ${VAR}` keys keep working.

## Budget admission and cost receipts

Waygate can hold a durable, per-request budget ledger for chosen virtual-key and role combinations (`budget.scopes` in `waygate.yaml`; scopes can also be changed at runtime through the admin API and persist in the state file). Keys and roles outside every scope behave exactly as before and get no ledger entries or budget headers.

Before Waygate forwards a budgeted model request (`/v1/chat/completions`, `/v1/messages` or `/v1/embeddings`, streaming or not), it atomically reserves the conservative worst-case USD cost in the ledger on disk:

- input tokens: every non-image byte of the merged request body (all messages, system text, tool schemas and tool results) plus `image_tokens` for each image/vision block (default 4096; image URL/base64 payload bytes are bounded by that charge instead of being counted byte-for-byte as text);
- output tokens: the smallest positive ceiling among the request's `max_tokens`/`max_completion_tokens`, the role's `max_output_tokens` and the scope's `max_output_tokens`, multiplied by `n`; Waygate enforces that ceiling on the forwarded request. A budgeted chat request with no positive output ceiling is refused;
- attempts: multiplied by one plus the provider's `max_retries` (or `max_attempts` when the scope sets it), so retries cannot overspend;
- prices: `provider/model` (then `model`, then `*`) in the scope's `prices`, with the highest input-side rate used for the reservation. `cache_write_usd_per_million_tokens` defaults to the input price.

If remaining budget cannot cover the reservation, or the scope has an unresolved hold or over-reservation, Waygate refuses the request **before any provider call** with HTTP 402 and an OpenAI/Anthropic-shaped `budget_error` carrying `code`, `scope`, `denial_id`, `requested_usd`, `cap_usd` and `remaining_usd`. The denial is appended to the durable audit log. A budgeted role must have no fallback targets (`allow_fallback: false`, `fallbacks: []`); otherwise admission is refused.

After a completed response Waygate settles actual usage from the provider response, counting uncached input, cached input, cache write and output tokens once each (Bifrost reports cache reads/writes as subsets of total prompt tokens; impossible bucket totals keep the hold). Unused reservation is released. If actual cost, input tokens or output tokens exceed the reservation, the actual charge is preserved, the receipt is flagged `over_reserved`, and further admissions are refused until an operator resolves it. Missing usage, a lost reply, client disconnect, upstream error, a stream without finish, route drift or fallback, or an in-flight reservation recovered after restart keeps the **whole reservation held** (`status: "held"`), keeps the charge in the ledger, and blocks new admissions for that scope until resolved with authoritative accounting.

Every admitted request copies its receipt identifier to `X-Waygate-Budget-Receipt-Id` (plus `X-Waygate-Budget-Scope`, `X-Waygate-Budget-Reserved-USD`, `X-Waygate-Budget-Status` and `X-Waygate-Budget-Settled-USD` where known). The caller can read its own receipts with its virtual key:

```bash
curl -H "Authorization: Bearer $WAYGATE_STUDIO_PAID_KEY" \
  http://waygate:8900/v1/budget/receipts/bgt-...
curl -H "Authorization: Bearer $WAYGATE_STUDIO_PAID_KEY" \
  http://waygate:8900/v1/budget/receipts
```

A receipt records `request_id`, `scope`, `key_name`, `role`, endpoint, stream flag, `reserved_usd`, `held_usd`, `settled_usd`/`actual_usd`, status, expected and actual upstream `provider`/`model`, `fallback` (always false on a settled receipt), usage tokens (`input_tokens`, `output_tokens`, `cached_tokens`, `cache_write_tokens`), provider response id, optional billing receipt id from resolution, timestamps and any over-reservation or hold reason. Another virtual key cannot read the receipt.

An operator with the admin token can inspect and configure scopes:

```bash
waygate-admin() { curl -H "Authorization: Bearer $WAYGATE_ADMIN_TOKEN" "$@"; }
waygate-admin http://waygate:8900/api/v1/admin/budget/scopes
waygate-admin http://waygate:8900/api/v1/admin/budget/scopes/studio-paid
waygate-admin -X PUT -H 'Content-Type: application/json' -d @scope.json \
  http://waygate:8900/api/v1/admin/budget/scopes/studio-paid
waygate-admin 'http://waygate:8900/api/v1/admin/budget/entries?scope=studio-paid'
waygate-admin http://waygate:8900/api/v1/admin/budget/entries/bgt-...
waygate-admin http://waygate:8900/api/v1/admin/budget/holds
waygate-admin 'http://waygate:8900/api/v1/admin/budget/denials?scope=studio-paid'
waygate-admin -X POST -H 'Content-Type: application/json' \
  -d '{"settled_usd":0,"actual_provider":"deepseek","actual_model":"deepseek-flash","note":"authoritative no-charge"}' \
  http://waygate:8900/api/v1/admin/budget/entries/bgt-.../resolve
```

`resolve` supplies authoritative settlement (USD and/or usage token fields and optional provider response/billing receipt ids) for a held or over-reserved entry, releases its hold and clears the scope block while preserving the actual charge in the receipt and summary. The ledger file is JSON, mode 0600, written atomically with file and parent-directory fsync on every admission/settlement/denial; it defaults to `<state_file>.budget.json` when a state file is configured (otherwise `waygate-budget.json` in the working directory), or set `budget.ledger_file` / `WAYGATE_BUDGET_LEDGER_FILE`. On startup any reservation still `reserved` is recovered as `held` (`restart_recovered`), never cleared. The first run creates an empty ledger and a `<ledger>.initialized` marker durably so later loss can be detected. If the ledger file is missing but its marker exists, startup is refused (`budget ledger missing after initialization`) so paid traffic cannot run against an empty ledger; a corrupt, unreadable, truncated or structurally invalid ledger (blank, `null`, missing/unsupported `version`, or missing/`null` `entries`) also fails startup without rewriting the file. If any durable ledger write fails, that operation fails closed (admission is denied with `ledger_error`, mutations roll back, and this process refuses further ledger admissions until restarted). Delete both the ledger and its marker only when intentionally resetting history.

A receipt proves Waygate's per-request admission and settlement record; reconcile it against provider billing records for the actual upstream provider/model. For the supervised Studio paid trial, use a dedicated virtual key allowed only the pinned `frontier` role (`provider: deepseek`, `model: deepseek-flash`, `allow_fallback: false`, `fallbacks: []`, no MCP namespaces), give that key to the Studio/Hermes deployment and never the admin token, and put the request through the budgeted scope. See `waygate.example.yaml` for a complete `studio-paid` example.

## Keep the repository config in step

Runtime edits live only in the state file. `waygate config export` writes `waygate.yaml` merged with the state file. Virtual-key secrets, the admin token, provider API and priority keys, and headers or env vars whose names look secret (authorization, token, key, secret, password) become `${VAR}` references; plain values from the state file get new variable names, listed on stderr. URLs, stdio arguments and other headers are copied as written, so check them before sharing the file.

- `--check` lists what the state file changes relative to `waygate.yaml`.
- `--check --against FILE` compares the export with a saved export, so it stays green after a deliberate runtime change once the saved file is refreshed.

Both exit 0 when nothing differs, 1 when something does, 2 on error. In Docker Compose:

```bash
docker compose exec waygate waygate config export --check
docker compose exec -T waygate waygate config export > waygate.live.yaml
docker compose exec -T waygate waygate config export --check --against /dev/stdin < waygate.live.yaml
```

The Compose file also runs a small `config-export` service that refreshes `live-config/waygate.live.yaml` at start and every hour. It is mode 0600, owned by the host user who owns `waygate.yaml`, and git-ignored, so a host backup always has a current copy of the live config without anyone running the command.

## Quick start

```bash
go build -o waygate ./cmd/waygate
cp waygate.example.yaml waygate.yaml   # edit providers, roles and MCP servers

export WAYGATE_ADMIN_TOKEN=change-me          # unlocks /ui and /api/v1/admin/*
export WAYGATE_CLIENT_KEY=wg-your-client-key  # virtual key that clients send
export WAYGATE_STATE_FILE=./waygate-state.json # keeps runtime edits across restarts
export WAYGATE_STATE_KEY="$(openssl rand -base64 32)" # encrypts secrets added at runtime

./waygate serve --config waygate.yaml
```

Open <http://127.0.0.1:8900/ui> and sign in with the admin token; signed out, the page shows nothing about roles, providers, MCP servers or health. `GET /healthz` and `GET /readyz` report liveness and readiness.

Values in the YAML file may use `${ENV_VAR}` and `${ENV_VAR:-default}`, so no hosts or secrets need to be written into it.

Secrets added at runtime (an MCP server's `Authorization` or other secret-named header or env var, a provider's API key, priority keys or secret-named headers) never reach the state file in plain text. Either send a `${VAR}` reference to a variable in Waygate's environment, which is stored as written, or set `WAYGATE_STATE_KEY` and send the value: Waygate encrypts it (AES-256-GCM) before writing. Without the key, a plain value is refused. With the key, plain-text secrets left in an older state file are encrypted at the next start; without it, `serve` names those fields in a warning. Keep the key apart from backups of the state file, and keep it stable: if it changes or goes missing, encrypted fields load empty (logged at start) and must be saved again.

### Docker Compose

```bash
cp waygate.example.yaml waygate.yaml   # edit providers, roles and MCP servers
cp .env.example .env                   # set WAYGATE_ADMIN_TOKEN and provider keys
docker compose up -d --build
```

Keep secrets (virtual keys, provider API keys, MCP `Authorization` headers) in `.env` and refer to them from `waygate.yaml` as `${VAR}`. At startup Waygate logs a warning naming each plain-text secret field when the config file is readable by other users. It names fields only, never values.

The container publishes on `127.0.0.1:8900` by default; set `WAYGATE_BIND=0.0.0.0` in `.env` to serve the LAN. Edits made at runtime are kept in the `waygate-data` volume. Services running on the Docker host are reachable from the container as `host.docker.internal`, so use that name instead of `127.0.0.1` in `waygate.yaml` and `.env`. The image does not include Node or Python, so stdio MCP servers launched with `npx` or `uvx` need a custom image or should be run as HTTP MCP servers instead.

### Modes

- **Single host:** `waygate serve` listens on `127.0.0.1:8900` for one machine.
- **Server:** `waygate serve --listen 0.0.0.0:8900` on an always-on host, so laptops, workstations and container workers share one URL and authenticate with virtual bearer keys. The repository includes a `Dockerfile` and `compose.yaml` (see above).

## Connect a client

`waygate client-config` prints a ready-to-paste snippet for `claude`, `codex`, `antigravity`, `opencode`, `hermes` or `chezmoi`:

```bash
waygate client-config --client claude --url http://waygate-host:8900 --token '${WAYGATE_API_KEY}'
```

For Claude Code this produces:

```json
{
  "mcpServers": {
    "waygate": {
      "type": "http",
      "url": "http://waygate-host:8900/mcp",
      "headers": { "Authorization": "Bearer ${WAYGATE_API_KEY}" },
      "timeout": 330000
    }
  }
}
```

`timeout` is in milliseconds. Without it Claude Code gives an HTTP MCP server 60 s to answer each request, so a long tool call (an mlbox render, say) fails in the client with "The operation timed out." even though Waygate and the upstream finish it. Keep it above the longest `timeout_seconds` of your MCP servers. A running Claude Code session reads it only when it starts again.

The snippet also includes optional `ANTHROPIC_BASE_URL` / `ANTHROPIC_AUTH_TOKEN` exports to route model calls through Waygate.

## HTTP surface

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

Every response carries an `X-Request-Id` header. Waygate keeps a caller-supplied `X-Request-Id` (up to 128 printable characters) and otherwise makes one; a caller-supplied ID is not checked for uniqueness, so treat it as a correlation hint, not proof of origin. When a model call ends, Waygate writes one log line to stderr with that ID, the endpoint, role, the provider and model that served the call (`fallback=true` when a fallback target answered), whether it streamed, the duration, time to first token, token counts and how it ended:

- `done`: the call completed (for a stream, the model sent its finish reason).
- `client_cancel`: the client disconnected first.
- `shutdown`: Waygate was stopping and cancelled the call after its 10-second grace period.
- `deadline`: the caller's own context deadline expired; Waygate sets none.
- `upstream_error`: the provider failed, including connection and upstream timeouts.

A call whose upstream never answers and whose client stays connected writes no line until one of them ends it. Example:

```
level=INFO msg="model call" request_id=e2e-trace-42 endpoint=chat role=deep provider=up model=m stream=false fallback=false duration_ms=54 end=done prompt_tokens=5 completion_tokens=1
```

See [SPEC.md](SPEC.md) for the design and [ARCHITECTURE.md](ARCHITECTURE.md) for the module map.
