<p align="center"><img src="docs/images/logo.png" alt="Waygate logo" width="128"></p>

# Waygate

One binary, one URL for every MCP tool, and one URL for role-based model calls: Waygate is an MCP switchboard and model gateway for running several AI coding harnesses and automations against shared tools and models. It builds on [Bifrost (`maximhq/bifrost`)](https://github.com/maximhq/bifrost) (Apache-2.0).

![Waygate control panel: what is failing now, MCP switchboard, searchable tools and virtual keys](docs/images/dashboard.png)

## Who it is for

You run more than one AI coding harness or automation — Claude Code, Codex, Antigravity, OpenCode, headless container fleets — and each of them needs MCP tools and model access. Without a switchboard, every machine carries hardcoded hosts, ports and model strings, a ten-server `.mcp.json`, and copies of the upstream secrets. With Waygate, each harness gets one base URL and one virtual key:

- **Role-based model routing.** Callers ask for an abstract role (`fast`, `deep`, `frontier`, `embed`) over an OpenAI- or Anthropic-compatible `/v1` API. Swapping the model behind a role is one config change, and roles can fall back to other providers.
- **MCP switchboard.** Streamable HTTP and stdio MCP servers are aggregated behind one `/mcp` endpoint, namespaced as `<namespace>__<tool>`, with per-key access limits. Upstream bearer tokens stay on the Waygate host.
- **Health tracking.** Latency, error rates and consecutive failures are tracked per upstream, with deduplicated FIRING/RESOLVED webhooks when something breaks.
- **Live control plane.** MCP servers, roles, providers and keys are added, edited and tested at runtime from the web UI, the admin API or the CLI — no restart.

Do **not** use it when one harness talks to one provider directly: a plain API key and a single MCP config are simpler, and Waygate then becomes one more process to run and one more thing that can be down.

## Quick start

Needs a Go toolchain (see `go.mod`). The repository is mirrored publicly at <https://github.com/Yalton/waygate>:

```bash
git clone https://github.com/Yalton/waygate && cd waygate
go build -o waygate ./cmd/waygate
cp waygate.example.yaml waygate.yaml   # edit providers, roles and MCP servers

export WAYGATE_ADMIN_TOKEN=change-me           # unlocks /ui and /api/v1/admin/*
export WAYGATE_CLIENT_KEY=wg-your-client-key   # virtual key that clients send
export WAYGATE_STATE_FILE=./waygate-state.json # keeps runtime edits across restarts
export WAYGATE_STATE_KEY="$(openssl rand -base64 32)" # encrypts secrets added at runtime

./waygate serve --config waygate.yaml
```

Open <http://127.0.0.1:8900/ui> and sign in with the admin token; signed out, the page shows nothing about roles, providers, MCP servers or health. `GET /healthz` and `GET /readyz` report liveness and readiness.

Values in the YAML file may use `${ENV_VAR}` and `${ENV_VAR:-default}`, so no hosts or secrets need to be written into it.

### Docker Compose

```bash
cp waygate.example.yaml waygate.yaml   # edit providers, roles and MCP servers
cp .env.example .env                   # set WAYGATE_ADMIN_TOKEN and provider keys
docker compose up -d --build
```

The container publishes on `127.0.0.1:8900` by default; set `WAYGATE_BIND=0.0.0.0` in `.env` to serve the LAN. The image has no Node or Python, so stdio MCP servers started with `npx` or `uvx` need a custom image or should run as HTTP servers instead.

### Connect a client

`waygate client-config` prints a ready-to-paste snippet for the supported clients:

```bash
waygate client-config --client claude --url http://waygate-host:8900 --token '${WAYGATE_API_KEY}'
```

> [!TIP]
> The Claude Code snippet sets a request `timeout` in milliseconds. Without it Claude Code gives an HTTP MCP server 60 s per request, so a long tool call (a render job, say) fails in the client even though Waygate and the upstream finish it. Keep it above the longest `timeout_seconds` of your MCP servers.

## An example

Point a client at the server and ask what roles exist. With the quick-start server running:

```bash
curl -s -H "Authorization: Bearer $WAYGATE_CLIENT_KEY" http://127.0.0.1:8900/v1/models
```

```json
{"object":"list","data":[
  {"id":"embed","object":"model","owned_by":"openai","description":"Text embedding model"},
  {"id":"frontier","object":"model","owned_by":"deepseek","description":"Frontier hosted reasoning model (pinned backend, no fallback)"},
  {"id":"local-deep","object":"model","owned_by":"local-llm","description":"Deep local reasoning model with optional cloud fallback","context_length":262144},
  {"id":"local-fast","object":"model","owned_by":"local-llm"}]}
```

Each `id` is a role a client can request as the `model` of a `/v1/chat/completions` call.

## Configuration

One YAML file (`waygate.yaml`, start from `waygate.example.yaml`) plus environment variables:

| Section | What it holds |
| --- | --- |
| `server` | Listen address, state file |
| `auth` | Admin token and virtual keys (role, namespace and tool scope per key) |
| `providers` | Model backends (OpenAI- and Anthropic-compatible) |
| `roles` | The role names clients call, their model, defaults and fallbacks |
| `mcp` | Upstream MCP servers (HTTP or stdio) |
| `budget` | Optional per-key, per-role spend caps with a durable ledger |
| `health` | Failure thresholds and webhooks |

Runtime edits (from the UI, admin API or CLI) persist to the JSON state file and overlay the YAML. Secrets are stored as `${VAR}` references or, with `WAYGATE_STATE_KEY` set, encrypted in the state file — never plain text. Keep the repository config in step with `waygate config export --check`. Full reference: [docs/configuration.md](docs/configuration.md), [docs/budget.md](docs/budget.md) and [docs/http-api.md](docs/http-api.md).

Backup: the state file and the budget ledger are the only writable state; back both up, and keep `WAYGATE_STATE_KEY` apart from the state-file backups.

## Status and known limits

- **One process, one host.** When Waygate is down, every client that reaches models or tools only through it loses both at once. Role fallbacks cover a failing provider, not Waygate itself; a fallback that survives a Waygate outage has to be configured in the client and point past Waygate.
- **No timeouts of its own.** Waygate never ends a model call: a call runs until the upstream finishes or fails, or the client disconnects (which cancels the upstream call at once). On shutdown, in-flight calls get 10 seconds, then are cancelled and Waygate exits within 15.
- **Budget ledger fails closed.** A missing or corrupt ledger blocks startup once it was initialized, so paid traffic never runs against an empty ledger.
- The Docker image has no Node or Python (see above).
- Actively developed; the runtime control plane and admin API are still growing. Design: [SPEC.md](SPEC.md), module map: [ARCHITECTURE.md](ARCHITECTURE.md).

## Development

```bash
go build -o waygate ./cmd/waygate
go test ./...
```

## License

MIT — see [LICENSE](LICENSE).
