# FLEET ticket box (`T` on a card) — design

Approved by Andy, 2026-12-10. Revised the same day (Andy chose A): reuse the
session list's `i` info dialog instead of a new server endpoint.

## Intent

On a FLEET card in the TUI, one key shows what the card's ticket is about,
without leaving FLEET.

## Goals / non-goals

- Goal: `T` on a card opens the same ticket summary box the session list's
  `i` shows, with only the ticket section.
- Non-goals: the web page, a server endpoint, the full description under the
  summary, changing a ticket, scrolling.
- Anti-goal: a card's ticket string reaching `cu`'s argv unchecked (a value
  starting with `-` would be read as a flag).

## Approaches considered

- **Server endpoint + new summary store** (first approved plan) — dropped:
  it duplicated `fetchTicketSummaryCached` (info_ticket.go), which already
  runs `cu fetch --with-comments` + the configured claude/codex summarizer,
  caches for 1 h, and falls back to raw text when summarizing fails.
- **Hand the screen to `cu`'s browser** — dropped earlier (needs a `cu` flag,
  leaves FLEET).
- **A. Reuse the info dialog (picked)** — one key, a ticket-only variant of
  the existing modal; runs where the TUI runs, like `i` today.

## Design

- `T` on the FLEET list screen (not the ship screen, not in a paste) with a
  selected card whose raw ticket passes `^[A-Z][A-Z0-9]*-[0-9]{1,9}$` opens
  the box; otherwise nothing (a card with a bad ticket toasts
  `ticket is not a plain id`). Lowercase `t` stays the raw card text.
- The modal is the info dialog's own loop, refactored so the conversation
  section is optional: header lines (ticket id, card title through
  `fleetDisplayText`), one divider, the `ticket` section from
  `fetchTicketSummaryCached`. Close keys are the info dialog's
  (`resumePromptsClose`).
- The FLEET loop runs it the way it runs the raw view (`fleetCmdRawText`):
  synchronously, then `screen.Invalidate()` and drop the rest of the batch.
- Key help lists `T`. CLAUDE.md FLEET section gets one line.
