# FLEET INBOX list and usage bar: implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: superpowers:executing-plans. Execution method: native, one fresh reviewer at the end.

**Goal:** A first list, INBOX, for cards that did not come from a ticket, and the live account's 7-day bar in the `F` header row.
**Architecture:** `source` is decoded once per card; one pure rule (`fleetCardOrigin` in Go, `cardOrigin` on the page, node-tested against each other) picks the list. The bar is drawn from the main screen's usage hub snapshot, passed in as a func.
**Tech Stack:** Go stdlib, plain JS in fleet.html, Python FLEET scripts.
**Spec:** docs/superpowers/specs/2026-12-23-fleet-inbox-usage-design.md

## Global Constraints

- `source` values: `ticket`, `slack`, `dm`, `email`, `reminder`, `session`. Tag without one: `no ticket`.
- Fallback reads the raw ticket field and the title, never the summary.
- `kind` alone decides confirmation, `R`, `A` and push. `source` is not in `cardHash`.
- Order INBOX, APPROVE, DECIDE, SENT. No new Anthropic call, no new dependency.
- Drawn tags are fixed strings, never the card's text.

## Review Focus

- `source` is a number, an array or `"Slack"`: fallback, no crash (Task 1, 3).
- An `explicit-yes` INBOX card still opens the approval panel/sheet (Task 1, 3).
- Only INBOX cards are open: badge, Decide count, empty state and "next card" see them (Task 1, 3).
- Narrow header: status and age stay, no wrapped line (Task 2).
- No reading, expired reset, stale reading, Vertex/Bedrock (Task 2).

### Task 1: INBOX in Go

Files: `fleet_card.go`, `fleet_view.go`, `fleet_tui.go`, `fleet_raw.go`, `fleet_badge.go`; tests in new `fleet_inbox_test.go` and existing fixtures.
Produces: `fleetCardView.Source string` (valid value or ""), `fleetCardOrigin(c fleetCardView) string` ("" = ticket flow, else the tag), `fleetSecInbox` (before `fleetSecApprove`), `fleetCardCounts{Inbox, InboxApprove, Approve, Decide, Sent int}`.

- [ ] Tests: shared table `fleetOriginCases` (each value; bad types; ticket field; id in title; id only in summary; dm with an id in the title); section order; counts; row `email    ! title` with red `!`; badge `FLEET 3 inbox · 1 approve · 2 decide`, shown for INBOX only and red with an approval; hash unchanged by `source`; Enter panel of an INBOX approval says "Approve this write?".
- [ ] Run `go test ./... -run 'Fleet'`: fails to build. Implement. Passes. Commit.

### Task 2: usage in the header row

Files: `fleet_tui.go`, `fleet_tui_state.go`, `tui.go`; new `fleet_usage_line.go` and test.
Produces: `fleetUsageText(l *accountUsageLine, room int, now time.Time) string`; `runFleetView` takes `usage func() *accountUsageLine`; `fleetViewState.usage`.

- [ ] Tests: wide row ends in `work 7d <10 cells> 48% 3d` right-aligned; as room shrinks: reset, name, bar to 4, nothing; nil, no 7-day window and past reset; stale marker; the counts are gone; every width 20..200 fits with status and age present.
- [ ] Implement; tui.go returns nil when the provider is Vertex or Bedrock. Commit.

### Task 3: phone page

Files: `fleet.html`; test in `fleet_inbox_test.go`.
Produces: `cardOrigin(c)`; `#sec-inbox`, `#n-inbox`, `#list-inbox` first in `.col-decide`.

- [ ] Tests: node run of `cardOrigin` on `fleetOriginCases`; the page has `sec-inbox` before `sec-yes`; `nextOpenKey` and `scrollToCard` query `#list-inbox` first.
- [ ] Implement: `decisionCard(c, explicit, true)` keeps `explicit` from `kind`; Decide badge counts INBOX and is red on any open approval. Check in Chromium at phone and desktop width. Commit.

### Task 4: docs, review, ship

- [ ] CHANGELOG, CLAUDE.md rule. `go build`, `go vet`, `go test`. One `code-reviewer` pass; fix findings.
- [ ] Merge to main, `make install`, push, `service restart` (this host is agent-workstation).

### Task 5: FLEET side (`~/.claude/skills`, after the deploy)

- [ ] `fleet-state.py`: `SOURCES`, error on an unknown value, warning `missing source: <id>`. `fleet-card.py add`: refuse a decision card without it. Test with `HOME=<tmpdir>` only.
- [ ] `fleet/page.md` rule; `mail-triage` spec gets `source: email`.
