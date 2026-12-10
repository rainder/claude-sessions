# FLEET ticket panel (`T` on a card) — design

Approved by Andy, 2026-12-10.

## Intent

On a FLEET card in the TUI, one key shows what the card's ticket is about,
without leaving FLEET: a short AI summary on top, the ticket text below.

## Goals / non-goals

- Goal: read a card's ticket in a few seconds, from the Mac or the workstation.
- Non-goals: the web page, comments, changing a ticket, opening `cu`'s own
  full-screen browser.
- Anti-goal: a request that makes the server fetch or summarize an arbitrary
  ticket id, or ticket text reaching logs.

## Approaches considered

- **A. Panel fed by `cu fetch`** — instant, plain text, no summary.
- **B. A + summary** — Andy picked this, with the summary made by
  claude-sessions itself, not by a `cu` change (`cu`'s summary is in-memory
  in its browser only, and `cu fetch` has none).
- **C. Hand the screen to `cu`'s browser** (suspend or tmux popup) — needs
  a `cu` flag, `cu` + token where the TUI runs, tmux for a popup; leaves
  FLEET's screen. Dropped.

## Design

### Server: `GET /fleet/ticket?card=<cardId>`

- FLEET auth (bearer or `cs_fleet` cookie), like the other `/fleet/*` reads.
- Resolves the card from a fresh state.json; the ticket comes from the
  card, never from the request. No card = 404 `no_card`; card without a
  ticket = 404 `no_ticket`; ticket not matching the id pattern
  (`^[A-Z][A-Z0-9]*-[0-9]{1,9}$` or a raw ClickUp id `^[a-z0-9]{6,16}$`) =
  400 `bad_ticket`.
- Runs `<cu> fetch <id>` (cu path from `clarifyCuPath`, so the workstation
  goes through `cu-with-token`), exec'd without a shell, 20 s timeout,
  output capped (e.g. 256 KiB). Failure = 200 envelope with a fixed
  `fetchError` code (`timeout`, `not_found`, `failed`), never stderr text.
- Response: `{ticket, text, fetchedAt, summary, summaryState}` where
  `summaryState` is `pending`, `ready` or `failed` (+ fixed `summaryReason`).

### Summary

- Runs on the server with Clarify's runner pieces: `clarifyClaudeBin`,
  `clarifyProviderEnv`, `--setting-sources ""`, no tools (`--tools ""`),
  model `sonnet`, the fetched text on stdin, never resuming any session.
- Prompt: 3–5 plain lines: what the ticket is about, what it asks for,
  where it stands.
- Cache keyed by (ticket id, the `Updated:` line of the fetched text):
  memory plus a small file in the state dir (temp-then-rename), so a reopen
  is instant and an edited ticket is summarized again. Single-flight per
  key; a failure is not cached (the next open retries).
- Started in the background on the first request; the request answers
  `pending` at once.

### TUI

- `T` on a selected card (list screen, not in a paste, not the ship
  screen, card has a ticket) opens the ticket panel. Lowercase `t` stays
  raw card text.
- Panel like the key help: header with ticket id, summary block (or
  "summarizing…" / the failure reason), then the `cu fetch` text. Scrolls
  with arrows, PgUp/PgDn, mouse wheel; Esc, `q` or `T` closes.
- Network in `fleetJob`s only, pinned to the card's `Source`; re-asks
  every 2 s while `pending`. Every drawn string goes through
  `fleetDisplayText`.
- Key help lists `T`.

### Logs

Counts and codes only (fetch ok/fail code, summary ok/fail code, cache
hit) — never ticket ids' text, titles, descriptions or stderr.

## Left to the builder

File split, the exact panel layout, the cache file format, test rigs (stub
the `cu` exec and the claude exec; never call real `cu`/`claude` in tests).
