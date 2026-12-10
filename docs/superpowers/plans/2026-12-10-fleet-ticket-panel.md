# FLEET ticket box Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** `T` on a FLEET card opens the info dialog's ticket summary box for the card's ticket.

**Architecture:** Refactor `showInfoDialog` (info_dialog.go) into a shared modal loop with an optional conversation section; add `showTicketDialog`; the FLEET loop runs it on a new `fleetCmdTicket`, like `fleetCmdRawText`.

**Tech Stack:** Go stdlib (package `main`).

**Spec:** `docs/superpowers/specs/2026-12-10-fleet-ticket-panel-design.md`

## Global Constraints

- Only `golang.org/x/term` and `golang.org/x/sys` as dependencies.
- Ticket check on the card's raw ticket: `^[A-Z][A-Z0-9]*-[0-9]{1,9}$`.
- Lowercase `t` behaviour unchanged. Every card string drawn goes through `fleetDisplayText`.
- Tests never run real `cu`, `claude`, `codex` or tmux (`cuFetchFunc` / summarize seams).

## Review Focus

- **Card ticket `-x` or with escapes**: no fetch, toast `ticket is not a plain id` — test `TestFleetTicketKeyRefusesBadTicket`.
- **Session list `i` unchanged** (conversation section still drawn) — existing `info_dialog_test.go` stays green.
- **`T` while a panel/chat/Clarify/help is open**: routed to that view, no box — test `TestFleetTicketKeyUnderPanels`.

---

### Task 1: `T` opens the ticket box

**Files:**
- Modify: `info_dialog.go` (optional convo section; shared loop; `showTicketDialog`)
- Modify: `fleet_tui_state.go` (`fleetCmdTicket`, key `T`), `fleet_tui.go` (run the modal like `fleetCmdRawText`), `fleet_tui_help.go` (help line)
- Modify: `CLAUDE.md` (FLEET section, one line on `T`)
- Test: `info_dialog_test.go`, `fleet_tui_keys_test.go`

**Interfaces:**
- `renderInfoDialog(header []string, ticketSec, convoSec *asyncSection, cols, rows int) string` — `convoSec == nil` now draws no conversation divider/section.
- `func runInfoDialog(header []string, ticketSec, convoSec *asyncSection, wakes []wakeFD)` — the loop body of today's `showInfoDialog` (closes both sections on return). `showInfoDialog` calls it.
- `func showTicketDialog(ticketID, title string, wakes []wakeFD)` — header `[ticketID, title]` (title omitted when empty), ticket section from `fetchTicketSummaryCached`, no convo section.
- `var fleetTicketIDRe = regexp.MustCompile(`^[A-Z][A-Z0-9]*-[0-9]{1,9}$`)`; `func (st *fleetViewState) openTicket(inBatch bool) fleetCmd` returns `fleetCmdTicket` or `fleetCmdNone` (+ toast on a bad/missing ticket).

- [ ] **Step 1: Failing tests**

```go
func TestRenderInfoDialogTicketOnly(t *testing.T)        // renderInfoDialog(hdr, ticketSec, nil, 80, 24) contains "ticket:" and not "conversation"
func TestFleetTicketKeyOpens(t *testing.T)               // card rawTicket "FR-84": handleKey("T") == fleetCmdTicket
func TestFleetTicketKeyRefusesBadTicket(t *testing.T)    // rawTicket "", "-x", "DR-\x1b[0m1", "dr-1": fleetCmdNone; non-empty ones set toast "ticket is not a plain id"
func TestFleetTicketKeyUnderPanels(t *testing.T)         // help / clarify / chat open: "T" never returns fleetCmdTicket
func TestFleetTicketKeyShipAndPaste(t *testing.T)        // ship screen or inBatch: fleetCmdNone
func TestFleetLowercaseTStillRaw(t *testing.T)           // "t" == fleetCmdRawText
```

- [ ] **Step 2:** `go test -run 'TestRenderInfoDialogTicketOnly|TestFleetTicketKey|TestFleetLowercaseT' ./...` → FAIL (undefined).
- [ ] **Step 3:** Implement per Interfaces. In `fleet_tui.go`, handle `fleetCmdTicket` beside `fleetCmdRawText`: `showTicketDialog(rawTicket, fleetDisplayText(title), wakes)`, then `screen.Invalidate()` and `break`. Help line: `T  the card's ticket summary`. CLAUDE.md: one line under FLEET TUI keys.
- [ ] **Step 4:** `go build ./... && go vet ./... && go test ./...` → PASS (no pipe).
- [ ] **Step 5:** Commit `feat(fleet tui): T opens the card's ticket summary`.
