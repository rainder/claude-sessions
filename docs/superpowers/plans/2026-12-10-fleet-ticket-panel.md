# FLEET ticket panel Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** `T` on a FLEET card in the TUI opens a panel with an AI summary of the card's ticket on top and the `cu fetch` text below.

**Architecture:** The FLEET server gets `GET /fleet/ticket?card=<id>`: it resolves the card from state.json, runs `cu fetch`, and starts a background `claude -p` summary cached per (ticket, `Updated:` line). The TUI opens a scrollable panel (help-panel pattern), reads the endpoint in a `fleetJob` pinned to the card's `Source`, and re-reads every 2 s while the summary is pending.

**Tech Stack:** Go stdlib only (package `main`), `cu` and `claude` CLIs exec'd without a shell.

**Spec:** `docs/superpowers/specs/2026-12-10-fleet-ticket-panel-design.md`

## Global Constraints

- Dependencies: only `golang.org/x/term` and `golang.org/x/sys`; stdlib for everything else.
- The ticket id comes from the card in state.json, never from the request.
- Ticket id pattern: `^[A-Z][A-Z0-9]*-[0-9]{1,9}$` or raw ClickUp id `^[a-z0-9]{6,16}$`.
- `cu fetch` timeout 20 s; output cap 256 KiB; failure codes `timeout`, `not_found`, `failed` — never stderr text.
- Summary: model `sonnet`, `--setting-sources ""`, `--tools ""`, provider env via `clarifyProviderEnv`, never `--resume`; 3–5 plain lines: what it is about, what it asks, where it stands.
- Cache key: (ticket id, the fetched text's `Updated:` line). Single-flight per key. Failures are not cached.
- TUI key `T` (lowercase `t` stays raw card text). Close: Esc, `q`, `T`, Ctrl-C. Poll every 2 s while `pending`.
- Every TUI-drawn string goes through `fleetDisplayText`. Network only in `fleetJob`s.
- Logs: counts and codes only — no ticket text, titles, descriptions or stderr.
- Tests never run real `cu`, `claude` or tmux: every exec goes through a `fleetDeps` seam.

## Review Focus

- **Card gone between open and read** (FLEET rewrote state): expect a `card_gone` message in the panel, not an empty panel or a crash — Task 2 test `TestFleetTicketCardGone`.
- **Ticket edited while cached** (`Updated:` line changes): expect a fresh summary, not the stale one — Task 1 test `TestTicketSummaryRekeysOnUpdate`.
- **Hostile ticket text** (ANSI/OSC escapes in a description): expect them stripped in the panel — Task 3 test `TestTicketPanelStripsEscapes`.
- **Card moved to another host / FLEET source changed while panel open**: expect the panel to show "FLEET moved" and stop polling, not read the other host — Task 3 test `TestTicketPanelSourceMoved`.
- **Two quick `T` opens of the same ticket** (or page + TUI): expect one `claude` run — Task 1 test `TestTicketSummarySingleFlight`.

---

### Task 1: Ticket summary store

**Files:**
- Create: `fleet_ticket_summary.go`
- Test: `fleet_ticket_summary_test.go`
- Modify: `fleet.go` (`fleetDeps`: add the seam and the store)

**Interfaces:**
- Produces:
  - `fleetDeps.ticketSummarize func(ctx context.Context, text string) (string, error)` — nil → `runTicketSummary`.
  - `type fleetTicketStore struct` (zero value usable; field `tickets fleetTicketStore` on `fleetDeps`).
  - `func (s *server) ticketSummary(id, text string) (summary, state, reason string)` — `state` is `"pending"`, `"ready"` or `"failed"`; on a miss it starts the run in a goroutine and returns `"pending"`. `reason` is a fixed code: `no_claude`, `timeout`, `limit`, `failed`.
  - `func ticketUpdatedLine(text string) string` — the first line starting `Updated:`, trimmed; `""` if none.
  - `func ticketSummaryArgv(prompt string) []string`.
- Behaviour: key = `id + "\x00" + ticketUpdatedLine(text)`. A failed run is remembered only until the next call (that call answers `failed` once, then retries). Ready entries persist to `<claudeSessionsStateDir()>/ticket-summaries.json` via `writeFileAtomic`, at most 200 entries (drop oldest by write time); loaded lazily on first use; a bad file = empty cache.

- [ ] **Step 1: Write the failing tests**

```go
func TestTicketSummaryPendingThenReady(t *testing.T)    // first call "pending"; after the stub returns, "ready" with its text
func TestTicketSummarySingleFlight(t *testing.T)        // 5 concurrent calls, same key → stub called once (atomic counter)
func TestTicketSummaryRekeysOnUpdate(t *testing.T)      // same id, different "Updated:" line → second stub run, new summary
func TestTicketSummaryFailureNotCached(t *testing.T)    // stub errs → "failed"; next call → "pending" and a new run
func TestTicketSummaryPersists(t *testing.T)            // XDG_STATE_HOME=t.TempDir(); a fresh server reads "ready" without running the stub
func TestTicketSummaryArgv(t *testing.T) {
	a := ticketSummaryArgv("P")
	// must contain, in order where listed: "-p", "--output-format","json", "--model","sonnet",
	// "--setting-sources","", "--tools","", "--strict-mcp-config", "--disable-slash-commands",
	// "--no-session-persistence", and end with "--","P"; must not contain "--resume".
}
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test -run 'TestTicketSummary' ./...`
Expected: FAIL (undefined: `ticketSummaryArgv`, …).

- [ ] **Step 3: Implement** `fleet_ticket_summary.go` and the `fleetDeps` fields.

`runTicketSummary` builds the prompt (fixed instruction + the ticket text cut rune-safe at 60 000 bytes, since one argv string is capped at 128 KiB on Linux), runs `runClarifyFork(ctx, clarifyClaudeBin(), os.TempDir(), ticketSummaryArgv(prompt))` with a 90 s timeout, maps `IsError` with `APIStatus` 429 or a usage-limit `APIError` to `limit`, other errors to `failed`, a deadline to `timeout`, and an empty `clarifyClaudeBin()` to `no_claude`. Trim the result and drop control characters except `\n`. Log one line per run to stderr: `ticket-summary: ok|<code> <ms>ms` (no id, no text).

- [ ] **Step 4: Run tests**

Run: `go test -run 'TestTicketSummary' ./... && go vet ./...`
Expected: PASS, vet clean.

- [ ] **Step 5: Commit**

```bash
git add fleet_ticket_summary.go fleet_ticket_summary_test.go fleet.go
git commit -m "feat(fleet): cached ticket summary runner"
```

### Task 2: `GET /fleet/ticket` endpoint

**Files:**
- Create: `fleet_ticket.go`
- Test: `fleet_ticket_test.go`
- Modify: `fleet.go` (route next to `/fleet/clarify`; `fleetDeps.ticketFetch` seam)

**Interfaces:**
- Consumes: `s.ticketSummary` (Task 1), `s.clarifyGuard`, `clarifyCardIDOK`, `s.loadFleetState`, `fleetDecisionCards`, `clarifyCuPath`.
- Produces:
  - `fleetDeps.ticketFetch func(ctx context.Context, cu, id string) ([]byte, error)` — nil → `exec.CommandContext(ctx, cu, "fetch", id)` with stdout capped at 256 KiB (`cappedBuffer`) and stderr discarded.
  - `func fleetTicketIDOK(id string) bool`.
  - Route `GET /fleet/ticket` → `s.fleetTicket`.
  - Response type (JSON, also decoded by Task 3):

```go
type fleetTicketResponse struct {
	Card          string `json:"card"`
	Ticket        string `json:"ticket"`
	Text          string `json:"text"`
	FetchError    string `json:"fetchError,omitempty"` // timeout | not_found | failed
	Summary       string `json:"summary,omitempty"`
	SummaryState  string `json:"summaryState"`          // pending | ready | failed | none
	SummaryReason string `json:"summaryReason,omitempty"`
}
```

- Behaviour: auth via `clarifyGuard` (401 `unauthorized`). Bad card id → 400 `bad_request`. Card not in `fleetDecisionCards(state)` (or a state read error) → 409 `card_gone`. Card has no ticket → 404 `no_ticket`. Ticket fails `fleetTicketIDOK` → 400 `bad_ticket`. Fetch failure → 200 with `fetchError`, empty text, `summaryState` `none`. Exit status whose stdout says the task was not found, or exit with empty stdout → `not_found`; ctx deadline → `timeout`; else `failed`. Success → text, then `s.ticketSummary(id, text)`. Use `clarifyRefuse` for error bodies. Header `Cache-Control: no-store` (clarifyGuard sets it). One stderr line per request: `ticket: <code|ok> <ms>ms` (no id, no text).

- [ ] **Step 1: Write the failing tests**

```go
func TestFleetTicketIDOK(t *testing.T)            // DR-8948, FR-84, z91464w3a9 ok; "dr-1", "DR-", "DR-1;rm", "../x", "" refused
func TestFleetTicketOK(t *testing.T)              // stub fetch returns "DR-1  title\nUpdated: x\n\nbody"; 200, Text equal, Ticket "DR-1", SummaryState "pending"; fetch got id "DR-1"
func TestFleetTicketUsesCardNotRequest(t *testing.T) // ?card=c1&ticket=DR-999 → fetch called with card c1's ticket only
func TestFleetTicketCardGone(t *testing.T)        // unknown card id → 409 {"code":"card_gone"}
func TestFleetTicketNoTicket(t *testing.T)        // card without ticket → 404 no_ticket; fetch never called
func TestFleetTicketBadTicket(t *testing.T)       // card ticket "DR-\x1b[0m1" → 400 bad_ticket; fetch never called
func TestFleetTicketFetchTimeout(t *testing.T)    // stub returns context.DeadlineExceeded → 200, FetchError "timeout", SummaryState "none"
func TestFleetTicketUnauthorized(t *testing.T)    // no bearer/cookie → 401
```

Build the server rig the way `fleet_clarify_http_test.go` does (state.json with a `cards` array in `t.TempDir()`).

- [ ] **Step 2: Run them to verify they fail**

Run: `go test -run 'TestFleetTicket' ./...`
Expected: FAIL (undefined: `fleetTicketIDOK`, 404 for the route).

- [ ] **Step 3: Implement** `fleet_ticket.go`, the seam and the route.

- [ ] **Step 4: Run tests**

Run: `go test -run 'TestFleetTicket|TestTicketSummary' ./... && go vet ./...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add fleet_ticket.go fleet_ticket_test.go fleet.go
git commit -m "feat(fleet): GET /fleet/ticket serves a card's ticket and summary"
```

### Task 3: TUI ticket panel on `T`

**Files:**
- Create: `fleet_tui_ticket.go`
- Test: `fleet_tui_ticket_test.go`
- Modify: `fleet_client.go` (client call), `fleet_tui_state.go` (key `T`, routing to the open panel, new `fleetCmd`), `fleet_tui.go` (loop job + 2 s poll + draw), `fleet_tui_help.go` (help line for `T`)

**Interfaces:**
- Consumes: `fleetTicketResponse` (Task 2), `fleetJob`/`startFleetJob`, `fleetDisplayText`, the help panel's scroll keys and `pageStep` pattern, `st.view.Source`.
- Produces:
  - `func (c *fleetClient) ticket(ctx context.Context, cardID string) (fleetTicketResponse, error)` — `GET /fleet/ticket?card=` + `url.QueryEscape`; a non-200 decodes `{"code"}` into an error carrying that code.
  - `type fleetTicketMode struct { item fleetItem; source string; view fleetTicketResponse; loaded bool; err string; scroll, page int }` on `fleetViewState` as `st.ticket`.
  - `fleetCmdTicketGet` (new `fleetCmd`), `func (st *fleetViewState) openTicket(inBatch bool, now time.Time) fleetCmd`, `func (st *fleetViewState) handleTicketKey(k string) fleetCmd`, `func (st *fleetViewState) applyTicket(cardID string, res fleetTicketResponse, err error)`, `func fleetTicketLines(st *fleetViewState, cols, rows int, now time.Time) []string`.
  - `fleetLoop` field `ticketGet func(source, cardID string) (fleetTicketResponse, error)` (the injectable runner, like `l.clarify`), one job at a time, `fleetTicketPoll = 2 * time.Second`.
- Behaviour:
  - `T` opens only on the list screen, not in a paste, not on the ship screen, with a selected card whose `Ticket != ""`; otherwise `fleetCmdNone`. Handled in `handleKey` right after the help's routing, before the plain-key switch: while `st.ticket != nil` every key goes to `handleTicketKey`.
  - Close: Esc, `q`, `Q`, `T`, Ctrl-C. Scroll: Up/Down, PgUp/PgDn/Space, Home/End, mouse wheel (same routing the help uses).
  - Layout: head line `<ticket> · ticket` + key hint; then the summary block: `summarizing…` (pending), the summary lines (ready), `no summary (<reason>)` (failed), nothing (none); a blank line; then the text (or `could not fetch: <fetchError>`, or the error code like `card_gone`). Word-wrap to `cols`. Exactly `rows` lines when `rows > 0`.
  - Poll: while open, loaded, and `SummaryState == "pending"`, re-read every `fleetTicketPoll`. A result for another card id, or arriving after close, is dropped. If `st.view.Source` no longer equals the panel's `source`, show `FLEET moved — close and reopen` and stop polling.
  - Every string from the response passes through `fleetDisplayText` before wrapping.

- [ ] **Step 1: Write the failing tests**

```go
func TestTicketKeyOpens(t *testing.T)              // card with Ticket "DR-1": handleKey("T") → fleetCmdTicketGet, st.ticket set, source = view.Source
func TestTicketKeyNeedsTicket(t *testing.T)         // card without Ticket, ship screen, inBatch → fleetCmdNone, st.ticket nil
func TestTicketKeyLowercaseTUnchanged(t *testing.T) // "t" still → fleetCmdRawText
func TestTicketPanelSwallowsKeys(t *testing.T)      // with panel open: "1","R","A","a","f","i","x","k" → no send, no other panel
func TestTicketPanelCloses(t *testing.T)            // each of Esc,"q","T","\x03" → st.ticket nil
func TestTicketPanelStripsEscapes(t *testing.T)     // Text "a\x1b]0;evil\x07b\x1b[31mc" → no line contains "\x1b"
func TestTicketPanelStates(t *testing.T)            // pending → a line "summarizing…"; ready → summary text precedes body; failed → "no summary (limit)"; FetchError "timeout" → "could not fetch: timeout"
func TestTicketPanelDropsOtherCard(t *testing.T)    // applyTicket("c2", …) while open on c1 → view unchanged
func TestTicketPanelSourceMoved(t *testing.T)       // change st.view.Source after open → line "FLEET moved — close and reopen", no poll scheduled
func TestTicketPanelPolls(t *testing.T)             // loop rig with ticketGet stub: pending → second call after fleetTicketPoll; ready → no third call
func TestTicketPanelExactRows(t *testing.T)         // fleetTicketLines(st, 80, 20, now) has len 20 for short and long text
```

Use the rigs in `fleet_tui_test.go` / `fleet_tui_clarify_test.go` for `fleetViewState` and the loop.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test -run 'TestTicket(Key|Panel)' ./...`
Expected: FAIL (undefined: `fleetCmdTicketGet`, …).

- [ ] **Step 3: Implement** the client call, state, key routing, loop job/poll, draw, and the help line (`T  the card's ticket: summary and text`). Wire `ticketGet` where `l.clarify` is wired (same client-per-source lookup).

- [ ] **Step 4: Run all tests**

Run: `go build ./... && go vet ./... && go test ./...`
Expected: all PASS (existing help/key tests included — `TestHelp…` lists may need `T` added to the swallowed keys).

- [ ] **Step 5: Commit**

```bash
git add fleet_tui_ticket.go fleet_tui_ticket_test.go fleet_client.go fleet_tui_state.go fleet_tui.go fleet_tui_help.go
git commit -m "feat(fleet tui): T opens the card's ticket with a summary"
```

### Task 4: Docs and delivery

**Files:**
- Modify: `CLAUDE.md` (FLEET section: a **Ticket panel** bullet: endpoint, card-only id, `cu` via `clarifyCuPath`, summary flags + cache key, `T` vs `t`)

- [ ] **Step 1:** Add the CLAUDE.md bullet (≤ 8 lines, house style).
- [ ] **Step 2:** Run `go build ./... && go vet ./... && go test ./...` (no pipe). Expected: PASS.
- [ ] **Step 3:** Live check on agent-workstation after install: `curl` with the bearer to `/fleet/ticket?card=<a live card with a ticket>` → 200 with text; again after ~60 s → `summaryState: ready`. Open the TUI, `F`, select that card, `T`.
- [ ] **Step 4:** Commit, then the repo workflow: merge to `main`, `make install`, `git push origin main`, `claude-sessions service restart` (on agent-workstation itself), remove the worktree and branch.
