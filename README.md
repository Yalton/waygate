# Waygate

**Waygate** is a lightweight, single-binary **MCP Switchboard & Role-Based Model Gateway** built in Go on top of [Bifrost (`maximhq/bifrost`)](https://github.com/maximhq/bifrost) (Apache-2.0).

It gives every AI coding harness and automation (Claude Code, Codex, Antigravity, OpenCode, Hermes, headless container fleets) **one URL for all MCP tools** and **one URL for role-based LLM calls** — eliminating hardcoded IPs, ports, model strings, and 10-server `.mcp.json` files across machines.

## Modes (Serena / Headroom Pattern)

- **Single-host mode (`waygate serve`):** Runs locally on one developer machine with a built-in Web UI, SQLite config/telemetry store, local/cloud LLM routing, and aggregated stdio/HTTP MCP servers.
- **Server mode (`waygate serve --listen 0.0.0.0:8900`):** Runs on an always-on host so laptops, workstations, and container workers connect with a single URL and virtual bearer token.

## Core Capabilities

1. **Role-Based LLM Routing (via Bifrost):**
   - Callers request abstract roles (`local-fast`, `local-deep`, `frontier`, `embed`) over an OpenAI/Anthropic-compatible `/v1` API.
   - Swapping a local or hosted model changes **one config entry in Waygate** — zero repository code edits.
2. **Unified MCP Switchboard:**
   - Aggregates upstream HTTP and stdio MCP servers behind `/mcp` under clean tool namespaces (`beelze.*`, `shorts.*`, `mlbox.*`, `arc.*`, `opmodel.*`) with per-client scope filtering.
   - Zero hardcoded service IPs or scattered upstream bearer tokens on client machines.
3. **Built-In Call Health & Failure Webhooks:**
   - Tracks per-upstream latency, error rates, and consecutive failures; optionally emits deduplicated incident webhooks (e.g., to an operation map or `ntfy`) when an upstream tool or model backend breaks.

See [SPEC.md](SPEC.md) for the architecture and initial implementation plan.
