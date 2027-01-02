# Budget admission and cost receipts

Full reference for the durable, per-request budget ledger. The short version lives in the [README](../README.md).

Waygate can hold a per-request budget ledger for chosen virtual-key and role combinations (`budget.scopes` in `waygate.yaml`; scopes can also be changed at runtime through the admin API and persist in the state file). Keys and roles outside every scope behave exactly as before and get no ledger entries or budget headers.

## How admission works

Before Waygate forwards a budgeted model request (`/v1/chat/completions`, `/v1/messages` or `/v1/embeddings`, streaming or not), it atomically reserves the conservative worst-case USD cost in the ledger on disk:

- **Input tokens:** every non-image byte of the merged request body (all messages, system text, tool schemas and tool results) plus `image_tokens` for each image/vision block (default 4096; image URL/base64 payload bytes are bounded by that charge instead of being counted byte-for-byte as text).
- **Output tokens:** the smallest positive ceiling among the request's `max_tokens`/`max_completion_tokens`, the role's `max_output_tokens` and the scope's `max_output_tokens`, multiplied by `n`; Waygate enforces that ceiling on the forwarded request. A budgeted chat request with no positive output ceiling is refused.
- **Attempts:** multiplied by one plus the provider's `max_retries` (or `max_attempts` when the scope sets it), so retries cannot overspend.
- **Prices:** `provider/model` (then `model`, then `*`) in the scope's `prices`, with the highest input-side rate used for the reservation. `cache_write_usd_per_million_tokens` defaults to the input price.

If remaining budget cannot cover the reservation, or the scope has an unresolved hold or over-reservation, Waygate refuses the request **before any provider call** with HTTP 402 and an OpenAI/Anthropic-shaped `budget_error` carrying `code`, `scope`, `denial_id`, `requested_usd`, `cap_usd` and `remaining_usd`. The denial is appended to the durable audit log. A budgeted role must have no fallback targets (`allow_fallback: false`, `fallbacks: []`); otherwise admission is refused.

## Settlement

After a completed response Waygate settles actual usage from the provider response, counting uncached input, cached input, cache write and output tokens once each (Bifrost reports cache reads/writes as subsets of total prompt tokens; impossible bucket totals keep the hold). Unused reservation is released.

If actual cost, input tokens or output tokens exceed the reservation, the actual charge is preserved, the receipt is flagged `over_reserved`, and further admissions are refused until an operator resolves it. Missing usage, a lost reply, client disconnect, upstream error, a stream without finish, route drift or fallback, or an in-flight reservation recovered after restart keeps the **whole reservation held** (`status: "held"`), keeps the charge in the ledger, and blocks new admissions for that scope until resolved with authoritative accounting.

## Receipts and response headers

Every admitted request copies its receipt identifier to `X-Waygate-Budget-Receipt-Id` (plus `X-Waygate-Budget-Scope`, `X-Waygate-Budget-Reserved-USD`, `X-Waygate-Budget-Status` and `X-Waygate-Budget-Settled-USD` where known). The caller can read its own receipts with its virtual key:

```bash
curl -H "Authorization: Bearer $YOUR_VIRTUAL_KEY" \
  http://waygate-host:8900/v1/budget/receipts/bgt-...
curl -H "Authorization: Bearer $YOUR_VIRTUAL_KEY" \
  http://waygate-host:8900/v1/budget/receipts
```

A receipt records `request_id`, `scope`, `key_name`, `role`, endpoint, stream flag, `reserved_usd`, `held_usd`, `settled_usd`/`actual_usd`, status, expected and actual upstream `provider`/`model`, `fallback` (always false on a settled receipt), usage tokens (`input_tokens`, `output_tokens`, `cached_tokens`, `cache_write_tokens`), provider response id, optional billing receipt id from resolution, timestamps and any over-reservation or hold reason. Another virtual key cannot read the receipt.

## Operator endpoints

An operator with the admin token can inspect and configure scopes:

```bash
waygate-admin() { curl -H "Authorization: Bearer $WAYGATE_ADMIN_TOKEN" "$@"; }
waygate-admin http://waygate-host:8900/api/v1/admin/budget/scopes
waygate-admin http://waygate-host:8900/api/v1/admin/budget/scopes/my-scope
waygate-admin -X PUT -H 'Content-Type: application/json' -d @scope.json \
  http://waygate-host:8900/api/v1/admin/budget/scopes/my-scope
waygate-admin 'http://waygate-host:8900/api/v1/admin/budget/entries?scope=my-scope'
waygate-admin http://waygate-host:8900/api/v1/admin/budget/entries/bgt-...
waygate-admin http://waygate-host:8900/api/v1/admin/budget/holds
waygate-admin 'http://waygate-host:8900/api/v1/admin/budget/denials?scope=my-scope'
waygate-admin -X POST -H 'Content-Type: application/json' \
  -d '{"settled_usd":0,"note":"authoritative no-charge"}' \
  http://waygate-host:8900/api/v1/admin/budget/entries/bgt-.../resolve
```

`resolve` supplies authoritative settlement (USD and/or usage token fields and optional provider response/billing receipt ids) for a held or over-reserved entry, releases its hold and clears the scope block while preserving the actual charge in the receipt and summary.

## The ledger file

The ledger file is JSON, mode 0600, written atomically with file and parent-directory fsync on every admission/settlement/denial. It defaults to `<state_file>.budget.json` when a state file is configured (otherwise `waygate-budget.json` in the working directory), or set `budget.ledger_file` / `WAYGATE_BUDGET_LEDGER_FILE`.

On startup any reservation still `reserved` is recovered as `held` (`restart_recovered`), never cleared. The first run creates an empty ledger and a `<ledger>.initialized` marker durably so later loss can be detected:

- If the ledger file is missing but its marker exists, startup is refused (`budget ledger missing after initialization`) so paid traffic cannot run against an empty ledger.
- A corrupt, unreadable, truncated or structurally invalid ledger (blank, `null`, missing/unsupported `version`, or missing/`null` `entries`) also fails startup without rewriting the file.
- If any durable ledger write fails, that operation fails closed: admission is denied with `ledger_error`, mutations roll back, and the process refuses further ledger admissions until restarted.

Delete both the ledger and its marker only when intentionally resetting history.

## Setting up a supervised paid trial

A receipt proves Waygate's per-request admission and settlement record; reconcile it against provider billing records for the actual upstream provider/model. For a supervised paid trial, use a dedicated virtual key allowed only one pinned role (fixed provider and model, `allow_fallback: false`, `fallbacks: []`, no MCP namespaces), give that key to the deployment under trial and never the admin token, and put the request through the budgeted scope. See `waygate.example.yaml` for a complete worked example.
