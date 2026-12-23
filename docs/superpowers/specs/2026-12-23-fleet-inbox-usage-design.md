# FLEET view: INBOX list and weekly usage bar

Status: approved by Andy on 2026-12-23, with INBOX as the first list.

## Why

Cards that did not come from the ClickUp flow (a DM, a Slack message, an
email, a reminder) have a completely different context. Andy wants to see at a
glance which cards those are. He also wants the Claude account's weekly usage
in the `F` view.

## Goals

- A third open list, INBOX, for cards that did not come from a ticket.
- Each INBOX row says where the card came from.
- The weekly (7-day) usage bar in the `F` view, with no extra screen line.

Non-goals: free-form questions without options, a new card `kind`, a usage
bar on the phone page, new Anthropic calls.
Must not happen: an approval in INBOX looks or behaves like a harmless
question.

## Approaches

- A. No ticket id in the title = INBOX. No FLEET change, but it misses a DM
  about a ticket and cannot name the source.
- B. FLEET records a `source` per card, with A as the fallback. Needs a FLEET
  script and instruction change. **Andy picked B.**

## INBOX

- New optional card field `source`: `ticket`, `slack`, `dm`, `email`,
  `reminder`, `session`. `slack` is a channel, `dm` a direct message,
  `session` something a session raised that belongs to no ticket.
- `ticket` keeps the card in APPROVE or DECIDE. Any other valid value puts it
  in INBOX, also when its title names a ticket.
- Missing or unknown value: INBOX when the card has no ticket field and no
  ticket id in its title. The summary does not count: it often mentions
  related tickets. Such a row shows the tag `no ticket`.
- `source` changes the list only. `kind` still decides the confirmation step,
  `R`, `A` and push. It is not in `cardHash`.
- Order: INBOX, APPROVE, DECIDE, SENT, in the TUI and on the page. Inside INBOX: priority, then oldest
  first, as in the other lists. An answered card goes to SENT.
- An `explicit-yes` row in INBOX has a red `!`.
- Counts: each open card counts once, in its list. The main screen's FLEET
  badge gets an inbox count; the badge shows when only INBOX has
  cards. The badge's inbox count is red when INBOX holds an approval.
- Phone page: the same list, rule and source tag. The Decide tab count
  includes INBOX and is red when any open card is an approval.

## Usage bar

In the existing header row, on the right. It replaces the
"3 approve · 1 decide · 11 sent" counts, which Andy dropped (the lists
themselves show the cards):

    FLEET ● idle  state 2m ago                     work 7d ██████████░░░░░░░░░░ 48% 3d

- The live Claude account of the host FLEET runs on (Andy, after the first
  release; it was the TUI's machine), from the numbers
  the main screen already holds. Same colors and stale marker as there.
- No numbers, or Claude runs on Vertex or Bedrock: no bar.
- Narrow terminal: drop the reset time, then the account name, then shrink the
  bar, then drop the usage. FLEET's status and state age always stay.

## FLEET side (`~/.claude/skills`, not in this repo)

- `fleet-state.py`: reject an unknown `source`; warn when a decision card has
  none.
- `fleet-card.py add`: require it on a decision card.
- `fleet/page.md`: the rule for each value. `mail-triage`: `source: email`.

Order: ship the TUI and the page first, then the FLEET side. Both orders are
safe, because of the fallback.

## Left to the builder

Function names, the mark's exact position, colors of the INBOX heading and
tags, bar width.
