# Vertex Claude spend: month-to-date vs a budget

Date: 2026-12-06. Size: small change (one new fetcher, one new usage row).

## Intent

agent-workstation bills Claude Code through Vertex AI (`~/.claude/settings.json`
env: `CLAUDE_CODE_USE_VERTEX=1`, project `trecs-aero-playground`). Andy wants
to watch the monthly Claude spend against a budget, next to the existing
subscription usage rows.

- Goal: one row per host that bills through Vertex: month-to-date Claude $
  (estimate), the budget, % used, and when the month resets.
- Non-goals (v1): Gemini or other non-Claude Vertex spend; per-session or
  per-ticket cost; the FLEET page (a later step, same JSON); alerts.
- Anti-goal: a number that looks exact when it is not. The row is labeled an
  estimate until billed data replaces it; an unpriced model never counts as $0.

## Approaches (Andy picked 1)

1. **Cloud Monitoring token counts × list price.** About 5 min behind, works
   today with the existing gcloud login. An estimate (no discounts, taxes).
2. BigQuery billing export. Exact, hours behind; needs a billing admin to
   turn it on (none exists today). Planned as a later swap-in (see below).
3. Budgets API. Holds the budget, not the spend; spend only via Pub/Sub.

## Design

**Config** `~/.config/claude-sessions/vertex-spend.json` (missing = off,
re-read on mtime/size change, a bad file keeps the last good one, as
`auto-switch.json`):

```json
{ "enabled": true, "project": "trecs-aero-playground", "budgetUSD": 1000,
  "prices": { "claude-opus-5-5": { "input": 4, "output": 20, "cacheWrite": 5,
              "cacheWrite1h": 8, "cacheRead": 0.2 } } }
```

`project` defaults to `ANTHROPIC_VERTEX_PROJECT_ID` from settings.json env.
`budgetUSD` optional (no budget = spend only, no %). `prices` overrides the
built-in table per model id, USD per 1M tokens.

**Fetch** (server only, every 10 min, only when enabled):
- Token: `gcloud auth print-access-token` through the existing timeout helper
  (`collectOutput`). No new dependency.
- `GET monitoring.googleapis.com/v3/projects/<p>/timeSeries`, metric
  `aiplatform.googleapis.com/publisher/online_serving/token_count`, from the
  start of the billing month to now, one alignment period, summed, grouped by
  `model_user_id`, `metric.label.type`, `resource.label.location`.
- Billing month = calendar month in America/Los_Angeles (Google bills in
  Pacific time). The reset shows in local time.
- Keep `model_user_id` starting `claude-`; drop `count-tokens`.
- $ = Σ tokens × price[model][type] / 1e6; `location != global` × 1.10
  (Anthropic's documented regional/multi-region premium for 4.5+).
  Token types: `input`, `output`, `cache_read_input`, `cache_write_input`
  (5 min), `cache_write_1h_input`. An unknown type or model: tokens kept, the
  row says `unpriced: <model>`; its $ is not guessed.
- Built-in prices = Anthropic list price (platform.claude.com pricing,
  2026-12-06), since Google's page could not be read by machine; Haiku 5.5's
  >100K-prompt tier cannot be told apart in the metric, so the lower rate is
  used and the doc says so. Config `prices` corrects any drift.
- Cache file under `$XDG_STATE_HOME/claude-sessions/vertex-spend.json`
  (`writeFileAtomic`): numbers, `fetchedAt`, month. A failed fetch keeps the
  last good numbers with `Stale` and a fixed `Reason` tag (`no token`,
  `unauthorized`, `rate limited`, `server error`, `unreachable`, `bad data`),
  never error text. A new month drops the old numbers.

**Transport:** `/usage` (identity, cache only) and `/usage/numbers` gain
`vertex: [{project, spentUSD, budgetUSD, pct, resetsAt, fetchedAt, stale,
reason, unpriced}]`. Old clients ignore the field; old servers simply have
no row.

**Render:**
- `claude-sessions usage`:
  `vertex  trecs-aero-playground  month  41%  $412.30 / $1,000.00 est  in 25d (Jan 1)`
- TUI header: a `vx` segment per host, `vx $412/$1,000 41%`, the same
  colours as the other % bars (amber ≥ 80%, red ≥ 100%); no budget = `vx $412`.

**Seams/tests:** the token call and the HTTP fetch are seams (`TestMain`
panics on them, like the usage fetchers). Pricing, month boundary in PT,
unpriced models, regional premium and stale handling get table tests.

## Later: billed $ from a billing export

When a BigQuery billing export exists, the row switches to billed cost for
the month from the export (Claude SKUs on that project) plus the Monitoring
estimate only for the hours since the export's latest `usage_end_time`, and
drops the `est` tag once the export covers everything but the last hours.
Config gains `"billingExport": "<project>.<dataset>.<table>"`.

## Left to the builder

Exact Go type names, where the segment sits in the header fit search
(`writeUsageHeader` drops it before any Claude account segment), and the
10-minute timer wiring next to the existing hubs.
