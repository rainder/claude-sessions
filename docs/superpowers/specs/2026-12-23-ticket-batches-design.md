# Ticket batches: related tickets in one session and one PR

Status: approved by Andy, 2026-12-23.
Marks: **[Andy]** = Andy decided it. **[proposed]** = the author's call, open to correction.
**[relayed]** = Andy approved it in another session (terraform-plan-task-3) and confirmed it here, 2026-12-23.

## Why

Related tickets are worked in separate sessions today, each with its own PR. Each PR pays again
for review rounds, checks, the rule-impact report, the deploy, and the re-read and finalize.

**[Andy]** The aim is fewer PRs, and faster development and rollout.

Measure: merged tickets per merged PR in trecs-brain, two weeks before and after the switch-on.

## Goals

- A new ticket joins the live session or the waiting batch that already covers its area.
- One batch is one session, one worktree and one PR.
- Every way to start a ticket follows the same rule: `cu` on the Mac, FLEET, `/spawn`, and a
  session started by hand.

## Non-goals

- No grouping logic in `cu`. Only its display changes (see *Display on the Mac*).
- No grouping on other hosts. A launch to `delta` starts as today.
- No grouping across repositories. A batch holds trecs-brain tickets only.
- No ClickUp marker for a batch. ClickUp links mean "see also" and are not read as membership.

## Anti-goals

- A ticket is lost, or two sessions work on it, because the ledger was wrong.
- One stuck ticket holds back the finished ones.
- `Ctrl+R` waits for FLEET or for a filing run.
- Grouping only because tickets name the same engine or the same large file.

## Approaches

| | How | Trade-off |
|---|---|---|
| **A. Ledger, checked at launch (picked by Andy)** | Each ticket is filed into a batch ahead of time: first by FLEET, now by a short separate run **[relayed]**. The launch code reads that decision. | New state to keep correct. |
| B. FLEET without a ledger | FLEET compares each ticket with the backlog and sessions every time. | Least to build. Repeats the reading, can decide differently each time, does not cover `cu`. |
| C. `cu` writes `grp:` tags | The classifier also picks the group. | Visible to all, but `cu` sees one ticket at a time and no session state. |

For A, the check was first proposed as a wrapper on the Mac. **[Andy]** `cu` runs on the Mac, while
the ledger and the sessions are on `agent-workstation`, so the check lives in `claude-sessions` on the
workstation.

## How it works

```
cu (Mac) Ctrl+R -> claude-sessions new --server agent-workstation -> POST /sessions/new --+
FLEET, /spawn, by hand on the workstation -> claude-sessions new (local path) ------------+
                                                                                          v
                                                     shared launch check, under a file lock
        batch live and open       -> add the ticket, tell the session   "joined DR-10346"
        batch waiting             -> start one session for all of it    "started 3 tickets"
        its own PR is in review   -> refuse, name the session           "DR-10509 is in review"
        not filed / ledger error  -> start alone, as today              "started DR-10509"
```

### The ledger

One JSON file on the workstation, `~/.claude/fleet/batches.json`. All writes go through
`claude-sessions` under one file lock, because the server, the CLI and several sessions write to it.

A batch holds: id, stage, fix area (one line, `<layer>: <mechanism>` where a class is known), files,
tickets, the highest model tier of its tickets, the session (tmux name and session id), and the PR
number. A ticket holds its id, `cx:` tier, and who filed it and why (one line).

A ticket is in at most one open batch. A batch of one is normal.

| Stage | Meaning | Can a ticket join? |
|---|---|---|
| `waiting` | filed, no session | yes |
| `starting` | claimed by a launch, session not up yet | yes |
| `working` | session live, no PR yet | yes |
| `review` | PR open | no: a new ticket for the area is filed into the next batch |
| `done` | PR merged, or batch dropped | no |

- The claim (`waiting` to `starting`) is written before the session starts. A failed start puts the
  batch back to `waiting`. Right before it starts anything, a launch reads the ledger again: when the
  claim is a minute old or not its own any more, it starts nothing and says to try again.
- A batch resume uses the tmux name that an ordinary resume of the conversation uses, so tmux refuses
  the second of two.
- `batch begin` without a session list does not take over a started batch of another tmux session: it
  refuses (exit 1) and says to try again.
- A `starting`, `working` or `review` batch with no live session is an orphan. The next launch of one of
  its tickets resumes the old conversation when the session id is known, because it holds the findings,
  the worktree and Andy's go. Otherwise it starts fresh. FLEET lists orphans in its scan.
- `migrate` and resume change the tmux name, so a session is live when its tmux name **or** its session
  id matches.

### Tickets that moved on

A session can take a ticket without `batch begin`, and a ticket can be finished elsewhere. Its entry
would wait for ever, and filing would add new tickets to finished work (37 of 54 on 2026-12-24).

- The server loop compares each waiting ticket with the snapshot of the backlog poll. It makes no
  ClickUp call of its own.
- A ticket that two good polls, at least 30 minutes apart, did not hold leaves its waiting batch. An
  empty or old snapshot does not count, and a restart starts the count again.
- It goes to a `done` batch, so the record stays, and it is filed again when it comes back to the
  backlog. A batch that loses its last ticket is `done`.
- A ticket that a live session is named after stays. So does one that a session had joined, and one
  without a ClickUp id: filing could not tell later that it was closed.

### Pull requests

A session can open and merge a PR without `batch stage`. On 2026-12-28 most `working` batches had their
PRs out already, and went on taking new tickets.

- Every 5 minutes the server loop asks GitHub (`gh`, one call) for the account's open and newest merged
  PRs into `develop`. A PR ships the tickets in the `(DR-n)` that ends its title or a commit subject, else the
  one in its branch name.
- A ticket with a PR is joined. When every joined ticket of a batch has one, the batch goes to `review`,
  or to `done` when all are merged. Tickets that nobody worked on move to a new waiting batch.
- While another joined ticket has no PR, the batch stays `working`, and only its merged tickets leave,
  into a `done` batch.
- A draft, or a PR younger than 10 minutes, changes nothing: the session is still at it, so its ticket is joined and keeps the batch
  `working`. A batch whose launch is under way is left alone. A PR that merged
  before the ticket was filed does not count.

### The launch check

- It applies only when the prompt is a pickup: a bare `DR-n`, or `/pickup-next-ticket` followed by one
  or more `DR-n` and any further text. Any other prompt starts as today. `cu` sends a bare `DR-n`.
  `spawn.sh` puts "New worktree." before every prompt, so the match must allow that line.
- **Eligibility is checked again at launch and at join**, not only when the ticket is filed. A member
  that is no longer in `backlog`, no longer Andy's, blocked, parked, or by a paused creator stays behind
  in a waiting batch. The ticket that the caller named follows today's rules for a named ticket.
- The HTTP path and the local path call the same function. They are separate today
  (`spawnSession` in `server.go`, `cmdNewLocal` in `commands.go`).
- It keeps the `request_id` behaviour: a retried request replays its first answer.
- A batch start uses the prompt `/pickup-next-ticket DR-a DR-b DR-c`, plus any further text of the call.
  The tickets that the caller named come first, in the caller's order, then the others in ledger order.
- **Model [proposed].** A batch runs on the highest tier of its tickets, unless FLEET stored a model on
  the batch. FLEET does that when a `cx:high` ticket has a known cause and Opus is enough. A join never
  switches the model of a live session.
- **[Andy] The check never switches the program.** A batch launched with Grok runs on Grok, also when it
  holds a `cx:high` ticket or prompt work. The raise happens only within the program the caller chose.
  FLEET still picks the program for its own launches, so its rule "prompt work goes to Fable" stays.
- `--alone` skips the check. The ticket leaves its waiting batch and gets a batch of its own. It is
  refused, with the session name, when another live session already works on that ticket.
- The answer says what happened, in a new field. The tmux name stays alone on stdout, because `spawn.sh`
  reads it as a name.
- **Off by default**, switched on by a config file, like the other FLEET features here. Any ledger
  error starts the session as today and logs the reason. A broken ledger never blocks a launch.

### Joining a live session

1. The ticket is written to the batch. The ledger is the truth; the message is only a nudge.
2. A one-line message goes to the session. It never types into a person's draft or an open question
   dialog, and waits until the box is free. No Go path does this for ordinary sessions today: the
   FLEET outbox serves FLEET only, in memory, for 60 minutes. The server needs a queue that survives a
   restart, and a local launch hands the message to the server.
3. The session reads its batch again right before it opens the PR, so a late message loses nothing. It
   names the tickets that it worked on (`batch stage bN review --tickets ...`). A joined ticket that it
   does not name goes to a new waiting batch, and FLEET gets one line about it.
4. `batch move` does not take a joined ticket from a live session, because nothing would tell it. That
   session releases it with `batch leave`.
   A move to the started batch that already holds a ticket which is not joined (the filing run put it
   there) joins it, and the session gets the usual line (2026-12-26).
5. A message holds only text that the server made. The findings of a handover are stored on the batch,
   at most 10, and `batch show` prints them as data from another session.

### A short run files tickets

**[relayed]** A separate headless Claude run files new tickets, not FLEET. No long-lived session: the
ledger is the memory.

1. **Trigger.** The webhook reader touches an empty file `~/.cache/clickup-events/assigned/<ClickUp task id>`
   when a ticket is assigned to Andy, at creation or later. Its mtime is the time of the event. The
   reader and its Terraform belong to the other session (`clickup-tui` `webhook/`), and are not live yet.
2. **Wait.** The server waits about 30 s, because new tickets are still edited in the first seconds.
   Tickets that arrive close together go into one run.
3. **Read once.** Each ticket is read from ClickUp one time (`cu fetch <task id>`). That read gives the DR
   number, title, tags, status and description. No other ClickUp call is made for filing (429 risk). A
   ticket that is not in `backlog` is skipped.
4. **Decide.** The run compares the tickets with the open batches (fix area, files) and gives a batch and
   a one-line reason for each. Older tickets are not read again. A ticket that cannot start yet gets its
   own batch and a flag.
5. **Record.** The ledger is written, the trigger file is deleted, and FLEET gets one line: ticket, batch,
   stage, flag. The reason stays in the ledger (`batch show`), because a ticket's text can steer its words
   and FLEET reads the line as input. **FLEET still decides what starts and when.**

- One run at a time, so two related tickets created together see each other.
- **Backup.** The backlog poll finds tickets that no event brought or whose run failed, and skips filed
  ones. It may slow from 60 s to 5 min while `~/.cache/clickup-events/heartbeat` is younger than 180 s.
  The same poll sends FLEET its "turned urgent" events, so those can then come up to 5 min late.
- **[proposed]** The server does the read and the ledger write. The run gets the text on stdin with no
  tools and answers in JSON, which the server checks. Ticket text is untrusted, and `cu` locks down its
  classifier the same way.
- **[proposed]** The trigger file is deleted only if its mtime has not changed since the read, so an event
  during a run is not lost. Skipped tickets are deleted too. The reader removes files after 24 h.
- **[proposed]** The `cx:` tag can still be missing at the read. The tier then stays unknown, and the launch
  takes it from the latest backlog poll, with no extra call.
- **Model.** Opus first, tried on about 20 existing tickets, so that Andy can check the groups and see the
  cost. If Sonnet groups them as well, use Sonnet.

What the run and FLEET follow:

- Tickets belong together when they share a rule, a file region or an invariant, when one depends on
  another, or when one repairs or follows up another. The same engine alone is not a reason.
- **[Andy, 2026-12-24]** When in doubt, group. Small fixes belong together when they are in the same area:
  the same document type, processing step or feature, even with different causes and functions. On 300
  merged tickets this gave 154 batches, and the rule of 2026-12-23 gave 216.
- A ticket gets its own batch when it is large, when it is only a data run, or when nothing else is in its
  area. A small fix does not go with a large ticket.
- A ticket that waits for an answer, a decision or another team stays alone, marked unsure. Unsure means
  only that for the run. A ticket that waits only for a ticket of an open batch joins that batch, except
  when that ticket is large or unsure itself: then it stays alone and is unsure too. The code also marks a
  ticket when the run names a batch it cannot join, or gives bad answers three times. Filing adds nothing
  to a batch with an unsure ticket that no session has yet. A `batch move` to a batch clears the mark.
- **[Andy]** No limit on the number of tickets. Tiers can be mixed. This replaces "up to 3 tickets",
  "same model tier" and "each ticket gets its own PR" in FLEET's `standing-rules.md`.
- Not filed: BIPs, tickets for other repositories, date tickets (Ruslan), `parked` or `blocked` tickets,
  and `follow-up` tickets below urgent (Andy, 2026-12-17). Batching does not loosen that rule.
- The backlog fill ranks batches, not tickets, by the best-ranked ticket in each. A batch uses one slot.
  A join uses none.
- `slots.py` and `fleet_work.go` read ticket ownership from session names. They must read the ledger
  too, or the other members look unowned and are offered again. The name pattern in `fleet_work.go`
  also accepts only 4-digit ids after the first, so it misses five-digit tickets.

### Pickup works a batch

`/pickup-next-ticket` takes one or more tickets.

- At the start it moves every ticket of the batch to `in development`, in one worktree named after the
  first ticket.
- It investigates each ticket, then gives **one** report with a section per ticket. Andy's go is still
  needed before code. A ticket that joins later gets a short report of its own.
- Before code it records the real fix area and files. If an earlier open batch already covers the same
  area, it hands its tickets and findings to that session and stops. Shared files are a prompt to
  check, not proof: `generateADEvents.ts` holds many unrelated rules.
- **[proposed] One commit per ticket**, so a bad change can be found and reverted alone.
- **[proposed] No hostages.** A ticket that waits on an expert or a design decision, or that turns out
  unrelated, leaves the batch with a reason. It goes back to `backlog` in a
  batch of its own, or in a batch that the session names. It is not read or filed a second time.
- It sets `review`, with its tickets, right before `gh pr create`. The PR body and the test plan have a part per ticket.
  Each ticket gets the PR comment.
- After the merge, every ticket moves to `testing` and goes to its own creator. Then the batch is `done`
  and `/end` runs.

A session started by hand, outside `claude-sessions new`, registers itself at pickup with the same
command, so the rule still holds. With routing off that command changes nothing and exits with 3
(`batch: switched off`), and the session works as today. `--tmux NAME` registers a live session also then.

### Display on the Mac

**[Andy]** `cu` and `claude-sessions` get a small display update:

- The launch notice says what happened: "DR-10509 joined DR-10346", "started 3 tickets", or "DR-10509 is
  in review".
- Every ticket of a live batch counts as having a session, so `cu` does not flag it as in development
  with no session.
- An old build on either side keeps working: it shows today's notice.

## Cases

| Case | Result |
|---|---|
| `Ctrl+R` on three filed, related tickets | First press starts all three. The next two say "already in the DR-10346 session". |
| `Ctrl+R` on related tickets that are not filed yet | Each starts alone. The later session finds the earlier one before code and hands over. |
| `Ctrl+R` on a ticket whose own PR is in review | Nothing starts. The answer names the session. A dead session is resumed. |
| `Ctrl+R` on a new ticket for an area whose PR is in review | A new session starts with the next batch. |
| One member is blocked or stale at launch | It stays behind. The rest start. |
| FLEET is down | Tickets are still filed and still group. Nothing starts by itself. |
| A filing run fails | The poll files the ticket later. Until then it starts alone. After three failures alone a ticket rests 30 minutes, then 2 hours, then 6 hours. |
| 12 paid runs fail in 24 hours | Filing pauses, also after a restart. The last 4 of them are kept for tickets that do not rest. |
| `cu` prints another format | After three unreadable tickets in a row all reading waits 1, 5, then 15 minutes. |
| The workstation is down | The launch fails, as today. |

## Rollout

1. Ledger, commands and launch check in `claude-sessions`, switched off.
2. `/pickup-next-ticket`, FLEET and `/spawn` changes.
3. Trial of the filing run on about 20 tickets. Andy checks the groups and the cost, and the model is set.
   Then the run files the rest of the backlog, and Andy looks over the batches once.
4. Switch on. Turning the switch off restores today's launches.

The skills live in `~/.claude/skills` on the workstation. The Mac needs new builds of `cu` and
`claude-sessions` for the display. Grouping works before they are installed.

## Left to the builder

Command names and flags, the exact JSON, how long a `starting` claim lasts, the file lock, the log
format, and how `done` batches are removed.
