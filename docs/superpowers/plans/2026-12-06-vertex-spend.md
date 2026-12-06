# Vertex Claude Spend Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Show month-to-date Claude-on-Vertex spend (estimate) against an optional monthly budget in `claude-sessions usage` and the TUI header.

**Architecture:** The server polls Cloud Monitoring's Vertex token counts every 10 min (token from `gcloud`), prices them per model × token type × location, caches the result on disk, and serves it in `/usage` and `/usage/numbers`. The CLI and TUI render one `vertex` row per host.

**Tech Stack:** Go stdlib only (`net/http`, `encoding/json`, `os/exec`, `time/tzdata`), package `main`.

**Spec:** `docs/superpowers/specs/2026-12-06-vertex-spend-design.md`

## Global Constraints

- Dependencies: only `golang.org/x/term`, `golang.org/x/sys` + stdlib.
- Claude only: keep `model_user_id` with prefix `claude-`; drop `count-tokens`.
- Billing month: calendar month in `America/Los_Angeles`.
- Regional premium: `location != "global"` × 1.10.
- Unknown model or token type: never $0 silently; listed in `Unpriced`.
- `Reason` is a fixed tag from: `no token`, `unauthorized`, `rate limited`, `server error`, `unreachable`, `bad data` — never error text.
- Config `~/.config/claude-sessions/vertex-spend.json` (`ConfigDir()`), missing = off, bad file keeps last good.
- Cache `claudeSessionsStateDir()/vertex-spend.json` via `writeFileAtomic`.
- Test seams `vertexAccessToken` and `vertexMonitoringGet` panic in `TestMain`.
- Poll interval 10 min, server only. Clients never fetch.

## Review Focus

- First day of a month in Vilnius but still last month in Pacific (e.g. 2026-12-01 05:00 Vilnius): spend still counts November → test in Task 1.
- A model with an `@date` suffix (`claude-haiku-4-5@20251001`) prices as the bare id → test in Task 1.
- Monitoring returns `nextPageToken`: all pages summed → test in Task 2.
- gcloud missing or logged out: row stays with last good numbers, `Stale`, `Reason "no token"`; with no prior numbers, a row with `Reason` and no $ → test in Task 2.
- Month rolls over while a stale cache from last month is on disk: old numbers dropped, not shown as this month → test in Task 2.

---

### Task 1: Config, prices, billing month, cost (pure)

**Files:**
- Create: `vertex_spend.go`
- Test: `vertex_spend_test.go`

**Interfaces:**
- Produces:
  - `type vertexPrice struct { Input, Output, CacheWrite, CacheWrite1h, CacheRead float64 }` (json `input`, `output`, `cacheWrite`, `cacheWrite1h`, `cacheRead`; USD per 1M tokens)
  - `type vertexSpendConfig struct { Enabled bool; Project string; BudgetUSD float64; Prices map[string]vertexPrice }` (json `enabled`, `project`, `budgetUSD`, `prices`)
  - `func parseVertexSpendConfig(data []byte, defaultProject string) (vertexSpendConfig, error)` — empty `project` → `defaultProject`; negative budget → error.
  - `func vertexDefaultProject() string` — `ANTHROPIC_VERTEX_PROJECT_ID` from `~/.claude/settings.json` `env`, "" on any failure.
  - `type vertexTokenRow struct { Model, Type, Location string; Tokens int64 }`
  - `func vertexBillingMonth(now time.Time) (start, reset time.Time)` — Pacific month start and next month start.
  - `func vertexSpendUSD(rows []vertexTokenRow, prices map[string]vertexPrice) (usd float64, unpriced []string)` — `prices` = defaults overlaid with config; unpriced entries are sorted, unique `model` or `model/type`.
  - `var vertexDefaultPrices map[string]vertexPrice`
  - `type VertexSpend struct { Project string; SpentUSD, BudgetUSD, Pct float64; MonthStart, ResetsAt, FetchedAt time.Time; Stale bool; Reason string; Unpriced []string }` (json camelCase; `budgetUSD`, `pct`, `reason`, `unpriced` omitempty)

Token type → field: `input`→Input, `output`→Output, `cache_write_input`→CacheWrite, `cache_write_1h_input`→CacheWrite1h, `cache_read_input`→CacheRead.

`vertexDefaultPrices` (Anthropic list, 2026-12-06), input/output/cacheWrite/cacheWrite1h/cacheRead:
- `claude-haiku-4-5` 1/5/1.25/2/0.10
- `claude-haiku-5-5` 0.10/0.50/0.125/0.20/0.01
- `claude-sonnet-4-5`, `claude-sonnet-4-6` 3/15/3.75/6/0.30
- `claude-sonnet-5` 2/10/2.50/4/0.20
- `claude-sonnet-5-5` 2/10/2.50/4/0.10
- `claude-opus-4-5`, `-4-6`, `-4-7`, `-4-8`, `claude-opus-5` 5/25/6.25/10/0.50
- `claude-opus-5-5` 4/20/5/8/0.20
- `claude-fable-5` 10/50/12.50/20/1
- `claude-fable-5-1` 10/50/12.50/20/0.25
- `claude-fable-5-2` 8/40/10/16/0.20

- [ ] **Step 1: Write failing tests**

```go
func TestVertexSpendUSD(t *testing.T) {
	rows := []vertexTokenRow{
		{"claude-opus-5-5", "input", "global", 1_000_000},        // $4
		{"claude-opus-5-5", "cache_read_input", "global", 10_000_000}, // $2
		{"claude-haiku-4-5@20251001", "output", "global", 1_000_000},  // $5
		{"claude-sonnet-5-5", "output", "eu", 1_000_000},          // $10 × 1.1 = $11
		{"count-tokens", "input", "global", 9_000_000},            // dropped
		{"gemini-4-neon", "input", "global", 9_000_000},           // dropped
		{"claude-new-9", "input", "global", 1},                    // unpriced
		{"claude-opus-5-5", "weird_type", "global", 1},            // unpriced
	}
	usd, unpriced := vertexSpendUSD(rows, vertexDefaultPrices)
	if math.Abs(usd-22) > 1e-9 { t.Fatalf("usd = %v, want 22", usd) }
	want := []string{"claude-new-9", "claude-opus-5-5/weird_type"}
	if !reflect.DeepEqual(unpriced, want) { t.Fatalf("unpriced = %q", unpriced) }
}

func TestVertexBillingMonth(t *testing.T) {
	vilnius, _ := time.LoadLocation("Europe/Vilnius")
	start, reset := vertexBillingMonth(time.Date(2026, 12, 1, 5, 0, 0, 0, vilnius))
	pt, _ := time.LoadLocation("America/Los_Angeles")
	if !start.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, pt)) || !reset.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, pt)) {
		t.Fatalf("start %v reset %v", start, reset)
	}
}

func TestParseVertexSpendConfig(t *testing.T) {
	c, err := parseVertexSpendConfig([]byte(`{"enabled":true,"budgetUSD":1000,"prices":{"claude-opus-5-5":{"input":3}}}`), "proj")
	if err != nil || !c.Enabled || c.Project != "proj" || c.BudgetUSD != 1000 || c.Prices["claude-opus-5-5"].Input != 3 { t.Fatalf("%+v %v", c, err) }
	if _, err := parseVertexSpendConfig([]byte(`{"budgetUSD":-1}`), ""); err == nil { t.Fatal("negative budget accepted") }
	if _, err := parseVertexSpendConfig([]byte(`{`), ""); err == nil { t.Fatal("torn file accepted") }
}
```

Plus a config-price-override test: overlay `{"claude-opus-5-5":{"input":3,...}}` on defaults changes the $4 line to $3.

- [ ] **Step 2: Run** `go test -run 'Vertex' .` — expect FAIL (undefined).
- [ ] **Step 3: Implement** in `vertex_spend.go`. Import `_ "time/tzdata"` so `LoadLocation("America/Los_Angeles")` works on any host. Strip an `@…` suffix from the model before lookup.
- [ ] **Step 4: Run** `go test -run 'Vertex' .` — PASS.
- [ ] **Step 5: Commit** `feat(usage): price Vertex Claude token counts per model, type and location`

---

### Task 2: Fetch, poller, cache

**Files:**
- Create: `vertex_spend_fetch.go`
- Modify: `main_test.go` (or wherever `TestMain` stubs fetchers) — the two new seams panic.
- Modify: `server.go` — start the hub in `cmdServer` next to the grok/codex hubs.
- Test: `vertex_spend_fetch_test.go`

**Interfaces:**
- Consumes: Task 1 types and funcs.
- Produces:
  - `var vertexAccessToken = func(ctx context.Context) (string, error)` — runs `gcloud auth print-access-token` with a 20 s timeout (pattern of `collectOutput`), trims output.
  - `var vertexMonitoringGet = func(ctx context.Context, url, token string) (status int, body []byte, err error)` — 30 s timeout, body capped at 4 MiB.
  - `func fetchVertexTokens(ctx context.Context, project string, start, end time.Time) ([]vertexTokenRow, error)` — query below, follows `nextPageToken`, sums all points per series.
  - `func vertexReason(err error) string` — the fixed tags; token failure → `no token`, 401/403 → `unauthorized`, 429 → `rate limited`, 5xx → `server error`, transport error → `unreachable`, decode → `bad data`.
  - `type vertexSpendHub struct` with `func newVertexSpendHub(configPath, cachePath string, now func() time.Time) *vertexSpendHub`, `func (h *vertexSpendHub) run(ctx context.Context)` (immediate pass, then every `vertexSpendInterval = 10 * time.Minute`), `func (h *vertexSpendHub) pass(ctx context.Context)`, `func (h *vertexSpendHub) snapshot() []VertexSpend` (nil when disabled).
  - `func loadVertexSpendCache(path string, now time.Time) []VertexSpend` — disk-only read for `?cached=1` and the CLI; drops entries whose `MonthStart` is not the current billing month.
  - `func vertexSpendCachePath() string` = `filepath.Join(claudeSessionsStateDir(), "vertex-spend.json")`; `func vertexSpendConfigPath() string` = `filepath.Join(ConfigDir(), "vertex-spend.json")`.

Query (`GET https://monitoring.googleapis.com/v3/projects/<project>/timeSeries`), URL-encoded:
`filter=metric.type="aiplatform.googleapis.com/publisher/online_serving/token_count" AND resource.label.model_user_id=starts_with("claude-")`,
`interval.startTime`, `interval.endTime` (RFC 3339 UTC), `aggregation.alignmentPeriod=<end-start whole seconds, min 60>s`, `aggregation.perSeriesAligner=ALIGN_SUM`, `aggregation.crossSeriesReducer=REDUCE_SUM`, `aggregation.groupByFields` = `resource.label.model_user_id`, `metric.label.type`, `resource.label.location`. Decode `timeSeries[].resource.labels.{model_user_id,location}`, `metric.labels.type`, `points[].value.int64Value` (string).

Pass: reload config on mtime/size change (bad file keeps last good, logged once per change); disabled → snapshot nil, no fetch. Enabled: token → fetch → price → `VertexSpend{Pct: spent/budget*100 when budget>0}` → write cache → swap in memory. Failure: keep last good numbers of the same billing month with `Stale=true, Reason=tag`, `FetchedAt` unchanged; no last good → `VertexSpend{Project, Reason, MonthStart, ResetsAt}` with no $.

- [ ] **Step 1: Write failing tests** (seams stubbed per test):
  - `TestFetchVertexTokensPages`: fake `vertexMonitoringGet` returns page 1 with `nextPageToken:"p2"` and page 2; rows from both are returned; the second request carries `pageToken=p2`; the URL contains the `starts_with("claude-")` filter.
  - `TestVertexReason`: table of (status/err → tag) over all six tags.
  - `TestVertexSpendHubPass`: temp config `{"enabled":true,"project":"p","budgetUSD":100}`, fake token + fake Monitoring with opus-5-5 1M input → snapshot `SpentUSD 4, Pct 4`, cache file written and `loadVertexSpendCache` returns it.
  - `TestVertexSpendHubFailureKeepsLastGood`: second pass with token error → `Stale`, `Reason "no token"`, `SpentUSD 4`, same `FetchedAt`.
  - `TestVertexSpendHubNoPriorNumbers`: first pass 403 → one row, `Reason "unauthorized"`, `SpentUSD 0`, `Stale false`.
  - `TestVertexSpendMonthRollover`: cache written with November `MonthStart`; `loadVertexSpendCache` at a December time returns nil; a hub whose clock moved to December with a failing fetch does not show November $.
  - `TestVertexSpendHubDisabled`: missing config → `snapshot()` nil, seams never called.
- [ ] **Step 2: Run** `go test -run 'Vertex' .` — FAIL.
- [ ] **Step 3: Implement**; start `newVertexSpendHub(vertexSpendConfigPath(), vertexSpendCachePath(), time.Now).run(ctx)` in `cmdServer` and keep the hub on the server struct for Task 3.
- [ ] **Step 4: Run** `go test -run 'Vertex' .` — PASS; `go vet ./...` clean.
- [ ] **Step 5: Commit** `feat(usage): server polls Vertex Claude token counts every 10 min`

---

### Task 3: Transport

**Files:**
- Modify: `usage_numbers.go` (`usageNumbersResponse` at :49, `build()` at :312, cached build at :254, local fallback `collectUsageNumbers` at :666)
- Modify: `server.go` (`/usage` handler near :1150)
- Modify: `remote.go` (host usage struct near :102)
- Test: `usage_numbers_test.go`, `remote_test.go` (or the existing tests for these files)

**Interfaces:**
- Consumes: `vertexSpendHub.snapshot()`, `loadVertexSpendCache`, `vertexSpendCachePath()`.
- Produces:
  - `usageNumbersResponse.Vertex []VertexSpend` json `vertex,omitempty`.
  - `/usage` key `vertex_spend` (`[]VertexSpend`, omitted when empty); remote decode field `VertexSpend []VertexSpend` json `vertex_spend` on the host struct, nil from older servers; the TUI's per-host data carries it to the header.

Live server build → `hub.snapshot()`; `?cached=1` and the CLI local fallback → `loadVertexSpendCache(vertexSpendCachePath(), now)` (never fetch).

- [ ] **Step 1: Failing tests:** `/usage/numbers` JSON includes `"vertex"` from a stub hub; `?cached=1` reads the cache file; `/usage` includes `vertex_spend`; a remote `/usage` body without the key decodes with nil `VertexSpend`.
- [ ] **Step 2: Run** — FAIL. **Step 3: Implement.** **Step 4: Run** `go test ./...` — PASS (the pre-existing macOS-only `TestClarifyRunFailureModes` child.pid failure excepted).
- [ ] **Step 5: Commit** `feat(usage): serve Vertex spend in /usage and /usage/numbers`

---

### Task 4: Render

**Files:**
- Modify: `usage_numbers.go` (`renderUsageNumbers` at :738)
- Modify: `render.go` (`writeUsageHeader` at :1075 and its callers :2134, :2456), `tui.go` (~:508)
- Test: `usage_numbers_test.go`, `render_test.go`

**Interfaces:**
- Consumes: `usageNumbersResponse.Vertex`, per-host `VertexSpend`.
- Produces: `func vertexSegs(v VertexSpend) []…` in the existing header segment type; `writeUsageHeader` gains a `vertex []VertexSpend` parameter.

Copy (exact):
- Table row: tool `vertex`, account = project, window `month`, pct = `Pct` (blank without budget), amount `$412.30 / $1,000.00 est` (no budget: `$412.30 est`), resets = existing reset formatting of `ResetsAt`. Stale/Reason use the existing stale column; unpriced appends ` +unpriced` to the amount.
- Header segment: `vx $412/$1,000 41%`; no budget `vx $412`; with a `Reason` and no numbers `vx ?`. % colours as the other bars (amber ≥ 80, red ≥ 100). Dollars via the existing `moneyGrouped`.
- The fit search drops the `vx` segment before any Claude account segment.

- [ ] **Step 1: Failing tests:** table row strings for budget / no budget / stale / unpriced; header segment text for 41% and 100% (red), and that a narrow width drops `vx` first.
- [ ] **Step 2: Run** — FAIL. **Step 3: Implement.** **Step 4: Run** `go build ./... && go vet ./... && go test ./...` — PASS (same exception).
- [ ] **Step 5: Commit** `feat(usage): vertex spend row in usage and the TUI header`

---

### Task 5: Docs, config, deploy

- [ ] **Step 1:** CLAUDE.md "Usage polling": one bullet — Vertex spend (vertex_spend*.go): server-only 10-min poll of Monitoring token counts, Claude only, priced per model/type/location (+10% non-global), Pacific billing month, config `vertex-spend.json` (missing = off), cache in the state dir, seams `vertexAccessToken`/`vertexMonitoringGet` panic in `TestMain`, estimate until a billing export replaces it.
- [ ] **Step 2:** Merge to main, `make install`, push, deploy agent-workstation (per CLAUDE.md Workflow).
- [ ] **Step 3:** On agent-workstation write `~/.config/claude-sessions/vertex-spend.json` `{"enabled": true}` (budget when Andy names one), wait one pass, run `claude-sessions usage` and check the vertex row is there and its $ matches a hand computation from the Monitoring query within rounding.
