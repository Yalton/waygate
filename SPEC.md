# Waygate Specification (`v0.1` — Pre-Audit Plan)

- **Date:** 2026-12-01
- **Location:** `/data/fast/Projects/Tech/AI/Waygate`
- **Language / License Goal:** Go (wrapping [maximhq/bifrost](https://github.com/maximhq/bifrost), Apache-2.0), shippable standalone open-source project with zero bespoke homelab names in source code.

---

## 1. Purpose

Provide a single network switchboard for agentic engineering and automation ecosystems:
1. **Model Outlet (`/v1/*`):** Wraps Bifrost's Go engine to expose role-based model aliases (`local-fast`, `local-deep`, `frontier`, `embed`, or user-defined roles) with automatic provider fallback, virtual keys, and budget caps.
2. **Tool Outlet (`/mcp`):** Multiplexes registered upstream MCP servers (Streamable HTTP and managed stdio subprocesses) behind one authenticated Streamable HTTP MCP endpoint with `<namespace>.<tool>` prefixing, per-token allowlists, and connection pooling.
3. **Service Directory & Health Surface (`/api/v1/catalog`, `/healthz`, Web UI):** Serves a machine-readable directory of registered capabilities/upstreams, live status, and optional state-transition failure webhooks when an upstream errors repeatedly.

---

## 2. Planned Implementation Breakdown (Ready for Beads)

1. **Bootstrap Go module & Bifrost embedded/sidecar runner (`waygate serve`):**
   - Single config file (`waygate.yaml` + env var interpolation, `.env.example` included, zero hardcoded hosts/models).
   - Exposes `/healthz`, `/readyz`, and Bifrost-backed `/v1/chat/completions`, `/v1/messages`, `/v1/embeddings`, and `/v1/models` mapped to configured role aliases (`fast`/`local-fast`, `background`, `deep`/`local-deep`, `judge`, `frontier`, `embed`).
   - **Drop-in `ancilla/inference-router` parity (added post-audit):** Supports per-role `allow_fallback: false` (fail-fast when required by operator policy), per-role default JSON body parameter injection (`params`, e.g. `chat_template_kwargs`, `reasoning_effort`), and priority-header upstream token selection (e.g. mapping `X-Ancilla-Priority` or configurable priority headers to foreground/background GPU scheduler tokens) so `Waygate` replaces `ancilla/inference-router` 1-for-1 without running two routers.
2. **Streamable HTTP MCP Switchboard (`/mcp`):**
   - Aggregates upstream Streamable HTTP MCP servers (and optional local stdio servers) with persistent HTTP keep-alive pools, `<namespace>__<tool>` / `<namespace>.<tool>` routing, `tools/list` caching, and per-virtual-key namespace permissions.
3. **Failure Detection & Webhook Emitter:**
   - Rolling health window per upstream MCP and model provider; emits deduplicated `FIRING` / `RESOLVED` webhook events (compatible with `opmodel-mcp` `report_incident` and `ntfy` JSON webhooks) when an upstream fails `N` consecutive calls or `/healthz` probes.
4. **Minimal Web UI & Client Bootstrap Generator (`waygate client-config`):**
   - Lightweight status & route page showing registered roles, MCP namespaces, recent error counts, and one-command client snippet generator for Claude Code, Codex, Antigravity, and OpenCode.
