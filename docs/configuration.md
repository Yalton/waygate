# Configuration reference

Full reference for `waygate.yaml`, the runtime state file, virtual keys and secrets. The short version lives in the [README](../README.md).

## File and environment substitution

Waygate reads one YAML file (`waygate.yaml` by default, `--config` or `WAYGATE_CONFIG` to point elsewhere). Every string value may use `${ENV_VAR}` and `${ENV_VAR:-default}`, so no hosts or secrets need to be written into the file. At startup Waygate logs a warning naming each plain-text secret field when the config file is readable by other users; it names fields only, never values.

## server

| Key | Meaning |
| --- | --- |
| `listen` | Address and port to serve on (default `127.0.0.1:8900`; `--listen` overrides) |
| `read_timeout` | HTTP server read timeout |
| `write_timeout` | HTTP server write deadline; `0` disables it so long SSE streams are never cut |
| `state_file` | Optional JSON overlay that persists runtime edits across restarts |

Two ways to run it:

- **Single host:** `waygate serve` listens on `127.0.0.1:8900` for one machine.
- **Server:** `waygate serve --listen 0.0.0.0:8900` on an always-on host, so laptops, workstations and container workers share one URL and authenticate with virtual bearer keys.

## auth

```yaml
auth:
  admin_token: "${WAYGATE_ADMIN_TOKEN:-}"
  virtual_keys:
    - name: default-client
      key: "${WAYGATE_CLIENT_KEY:-wg-dev-key}"
      allowed_roles: ["*"]
```

- `admin_token` protects `/api/v1/admin/*` and interactive `/ui` mutations.
- Each virtual key authenticates client calls to `/v1/*` and `/mcp` (403 on `/api/v1/admin/*`) and can be scoped:
  - `allowed_roles` — which model roles the key may call. An empty list allows every role, so a key meant for MCP only lists a role name that does not exist.
  - `allowed_namespaces` — which MCP namespaces it may reach; `"*"` would include any added later.
  - `allowed_tools` — narrows a key to single tools, named as clients see them: `"<namespace>__<tool>"`, `"<namespace>__*"` or `"*"`. Resources and prompts of a namespace need `"<namespace>__*"`.
  - `allowed_tool_args` — fixed values for individual tool arguments (below).
- `key` holds the secret or a `${VAR}` reference. `key_sha256` holds the SHA-256 of the secret instead; each key has exactly one of the two. `printf %s "$SECRET" | waygate key hash` prints the hash.

### Tool-argument limits

`allowed_tool_args` holds a key to fixed values for one tool's arguments. Each limit names one tool exactly (no `*`); the tool must still be allowed by `allowed_tools`. A call that violates a limit is refused (JSON-RPC -32003) before it reaches the upstream, and `tools/list` narrows the schema so clients see the allowed values.

- **Fixed value:** `{label: [agent:hands-on]}` — the argument must be present with one of the listed strings. `tools/list` shows them as an `enum`.
- **Prefix:** a value ending in `*` allows every string starting with the text before it, e.g. `order:*`. `tools/list` narrows the argument to an `anyOf` with a `^prefix` pattern.
- **Array argument:** a name ending in `[]` limits an array: the argument may be left out or empty, but every element must match an allowed value.
- **Forbidden:** a name ending in `!` with no values forbids the argument; a call that passes it (other than `null`) is refused and `tools/list` drops it from the schema.

Example — a key may create tracker items with only `priority:` labels and `needs:review`, and may not set `parent` at all (because the upstream copies a parent item's labels onto the child):

```yaml
allowed_tool_args:
  tracker__create_item:
    "labels[]": ["priority:*", "needs:review"]
    "parent!": []
```

The same limit from a terminal, at runtime:

```bash
waygate key set ci-bot --tool-arg 'tracker__create_item.labels[]=priority:*,needs:review' --tool-arg 'tracker__create_item.parent!='
waygate key set ci-bot --tool-arg none   # clear the limits
```

Multiple values for one argument may be comma-separated in one flag or split across repeated `--tool-arg` flags for the same `tool.argument`; repeats merge in order without duplicates instead of keeping only the last flag. Both lines below set the same limit:

```bash
waygate key set ci-bot --tool-arg 'tracker__create_item.labels[]=priority:*,needs:review'
waygate key set ci-bot --tool-arg tracker__create_item.labels[]=priority:* --tool-arg tracker__create_item.labels[]=needs:review
```

## providers

Each entry is a model backend:

| Key | Meaning |
| --- | --- |
| `type` | `openai` or `anthropic` |
| `base_url` | Provider base URL (default per type) |
| `api_key` | Secret; use a `${VAR}` reference |
| `max_retries` | Retries on failure (used by budget reservation too) |
| `priority_header` / `priority_keys` | Optional: send different bearer tokens per load class (e.g. `foreground`/`background`) to one upstream |
| `allow_private_network` | Permit base URLs on private addresses (default off for safety) |

Model calls have no Waygate timeout: a call ends only when the client disconnects or the upstream finishes or fails. Roles and providers have no `timeout_seconds` setting (older files that still carry one load fine; the value is ignored).

## roles

Each role maps a name clients call to a provider and model, with optional defaults and fallback:

| Key | Meaning |
| --- | --- |
| `provider` / `model` | Which backend serves the role |
| `description` | Shown on `GET /v1/models` and in the UI |
| `context_length`, `max_output_tokens` | Optional limits published on `GET /v1/models`; `max_output_tokens` is also enforced on forwarded requests |
| `allow_fallback`, `fallbacks` | Ordered list of `{provider, model}` targets tried when this one fails |
| `params` | Request-parameter defaults; caller-supplied keys win (nested objects deep-merged) |
| `param_map` | Translate specific string values, e.g. map every `reasoning_effort` value to what a local server takes for "no reasoning" |
| `param_overrides` | Always replace or inject a key, overriding caller values |

Order of application: `params` → caller → `param_map` → `param_overrides`.

A role used by a budget scope must have no fallback targets (`allow_fallback: false`, `fallbacks: []`); see [budget.md](budget.md).

## mcp

```yaml
mcp:
  tool_cache_ttl: 60s
  servers:
    docs:
      transport: http
      url: "${DOCS_MCP_URL:-http://127.0.0.1:9100/mcp}"
      headers:
        Authorization: "Bearer ${DOCS_MCP_TOKEN:-}"
      timeout_seconds: 30
```

- `transport: http` — a Streamable HTTP upstream. `url` and `headers` as above; `caller_header` optionally names a header that carries the calling virtual key's name to the upstream, so the server can act for each caller under its own account (Waygate sets it; nothing a caller sends can change it).
- `transport: stdio` — a managed subprocess: `command`, `args` (quote arguments containing spaces), `env`. A stdio server gets only `PATH`, `HOME`, `USER`, `SHELL`, `TERM`, the locale, `TZ` and `TMPDIR` from Waygate's own environment, plus the variables you give it; Waygate's admin token and keys are never passed on, so name anything else it needs, e.g. `GITHUB_TOKEN=${GITHUB_TOKEN}`.
- `timeout_seconds` — longer than the longest wait the server's tools offer; Waygate ends the call when it runs out, and it counts as an upstream failure.
- `enabled: false` keeps a server registered but off.
- `tool_cache_ttl` — how long an aggregated `tools/list` result is cached per upstream. The cache is also dropped when a new client session allowed to access that namespace starts, when the upstream sends `notifications/tools/list_changed` or resets its session, and when servers are added or removed at runtime.

### Adding MCP servers at runtime

In `/ui` (signed in with the admin token), **+ Add MCP Server** picks `http` or `stdio`, and **Test Connection** starts the server and lists the tools it found before you save. Set a health URL, or turn a server off without deleting it. Saved secrets are shown masked and are kept unless you change them. After you save, the new namespace's tools are available on `/mcp` right away.

![Add MCP Server dialog for a stdio server with a quoted path argument, an environment variable and a successful connection test](images/add-mcp.png)

The same from a terminal:

```bash
waygate mcp add docs http://docs-host:9100/mcp --bearer '${DOCS_MCP_TOKEN}' --description "Docs search"
waygate mcp test docs
waygate mcp list
```

To add a hosted MCP server (GitHub's, say), put its token in a file the process reads — for Docker Compose, `github-mcp.env` next to `compose.yaml` (mode 0600; Compose loads it when it exists) — recreate the container, then register it with a reference rather than the token:

```bash
waygate mcp add github https://api.githubcopilot.com/mcp/ \
  --bearer '${GITHUB_PERSONAL_ACCESS_TOKEN}' \
  --header 'X-MCP-Toolsets=repos,issues,pull_requests,actions' \
  --description "GitHub (hosted MCP)"
```

Tokens for other upstreams go in the same kind of file (one `NAME=value` per line, mode 0600) and are registered as `--bearer '${NAME}'`.

## Virtual keys at runtime

A key is defined in `waygate.yaml` or created at runtime. Which namespaces and tools a key may reach can change at runtime, persists in the state file and needs no restart. In `/ui` the **Virtual Keys** panel shows each key's scope (never its secret); **MCP Tools** above it searches every tool by name or description. **Edit** picks namespaces and tools and **Reset** discards the runtime change. From a terminal:

```bash
waygate key list
waygate key grant reporting docs          # add a namespace
waygate key revoke reporting docs         # remove one (never the last: an empty list allows all)
waygate key set reporting --tools 'docs__search,tracker__*'
waygate key reset reporting               # back to waygate.yaml
```

Create a key that exists only in the state file:

```bash
waygate key create search-only --roles none --namespaces docs \
  --tools docs__search --secret-file ~/.config/search-only/waygate.key
waygate key delete search-only           # only keys created this way
```

The secret is shown once (in the UI dialog, or written to `--secret-file`, which must not exist yet and is created mode 0600; without the flag it is printed). Waygate stores only its SHA-256 in the state file, so a lost secret means a new key. `--roles none` gives the key MCP tools only. The key works at once, with no restart, and `waygate config export` writes it as `key_sha256`.

Add `--json` for machine-readable output. Errors exit 1.

## Secrets and the state file

Runtime edits (MCP servers, roles, providers, keys, budget scopes) live in the JSON state file that overlays the YAML. Secrets added at runtime — an MCP server's `Authorization` or other secret-named header or env var, a provider's API key, priority keys — never reach the state file in plain text. Either:

- send a `${VAR}` reference to a variable in Waygate's environment, stored as written; or
- set `WAYGATE_STATE_KEY` and send the value: Waygate encrypts it (AES-256-GCM) before writing.

Without the key, a plain value is refused. With the key, plain-text secrets left in an older state file are encrypted at the next start; without it, `serve` names those fields in a warning. Keep the key apart from backups of the state file, and keep it stable: if it changes or goes missing, encrypted fields load empty (logged at start) and must be saved again.

## Keeping the repository config in step

`waygate config export` writes `waygate.yaml` merged with the state file. Virtual-key secrets, the admin token, provider API and priority keys, and headers or env vars whose names look secret (authorization, token, key, secret, password) become `${VAR}` references; plain values from the state file get new variable names, listed on stderr. URLs, stdio arguments and other headers are copied as written, so check them before sharing the file.

- `--check` lists what the state file changes relative to `waygate.yaml`.
- `--check --against FILE` compares the export with a saved export, so it stays green after a deliberate runtime change once the saved file is refreshed.

Both exit 0 when nothing differs, 1 when something does, 2 on error. In Docker Compose:

```bash
docker compose exec waygate waygate config export --check
docker compose exec -T waygate waygate config export > waygate.live.yaml
docker compose exec -T waygate waygate config export --check --against /dev/stdin < waygate.live.yaml
```

The Compose file also runs a small `config-export` service that refreshes `live-config/waygate.live.yaml` at start and every hour. It is mode 0600, owned by the host user who owns `waygate.yaml`, and git-ignored, so a host backup always has a current copy of the live config without anyone running the command.
