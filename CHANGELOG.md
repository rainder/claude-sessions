# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/);
this project follows [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- New sessions (new, resume, migrate) get a memory cap on Linux with systemd:
  24 GiB each, so a runaway job is killed instead of slowing the whole host. The
  session itself keeps running. `~/.config/claude-sessions/session-memory-max`
  holds another number of GiB, or `off`.

- FLEET send queue: a chat message, card answer, batch or session message sent
  from the Fleet view (TUI) or the page is saved at once, queued on the server
  and retried until it is typed. A slow or restarting server no longer loses it
  ("deadline exceeded"). A queued answer shows as answered; a text that can no
  longer be delivered comes back to the user.

- FLEET INBOX: a new first list, in the Fleet view (TUI) and on the page, for
  open cards that did not come from a ClickUp ticket. A card's new optional
  `source` (`ticket`, `slack`, `dm`, `email`, `reminder`, `session`) decides,
  and shows as a tag on the row; a card without one lands there as `no ticket`
  when neither its ticket field nor its title names a ticket. An approval in
  INBOX keeps its red mark and its confirmation. The main screen's FLEET badge
  and the page's Decide count include it.

- Fleet view (TUI): the header row shows the 7-day usage bar of the Claude
  account live on the host FLEET runs on, from the main screen's own readings,
  in place of the `N approve · N decide · N sent` counts. No bar while that
  host runs Claude on Vertex or Bedrock.

- FLEET holds: `/fleet/state` gains `holds`, the model families Andy put on
  hold with a one-line reason each, cleaned from state.json's `holds` (which
  fleet-state.py stamps from its `HOLDS`; null when none). The FLEET page's
  capacity strip marks a held family with an amber `HOLD` pill and its
  reason, and shows its tile even with no session. The Fleet view (TUI)
  draws one amber line under the header, e.g. `Fable HOLD — no new spawns;
  …`, cut to the terminal width.

- FLEET page: every decision card (shut or open), sent row and done row shows
  an `Affects:` line under the title, one chip per environment from the
  card's new optional `envs` list (`prod` red, `sandbox` amber, `dev` blue,
  `predev` purple, `local` and `none` grey), always in that order. A card
  without `envs` shows a grey `env: not set`. Unknown values are dropped.
  `envs` is not part of the card hash, so setting it never reopens an answer.

- Fleet view (TUI): the details panel shows the same `Affects: prod, dev`
  line under the card's section and priority line, each environment in the
  page's colour and wrapped on a narrow terminal, and the raw text screen
  (`t`) prints it plain. A card without `envs` shows no line.

- FLEET page: the chat panel switch is now `FLEET | CHAT | SLACK`. SLACK is
  Andy's Slack-triage session, the one session named `SLACK`, with CHAT's
  guards, its own log, draft, images and send note, and it polls only while
  shown. The browser remembers the last target by name (an old `chat`
  choice still opens CHAT). `/fleet/state` gains `desks`, one entry per
  desk in switch order; `desk` stays CHAT's for one release. A desk view
  pins each request to its own desk (`desk=<NAME>`, `"desk": "<NAME>"`), so
  a draft written for SLACK is refused (409 `not_desk`) if CHAT now holds
  SLACK's old tmux session, and the other way round. While FLEET shows, the
  line beside the switch gives every unusable desk's reason.

- FLEET page: a `FLEET | CHAT` switch on the chat panel. CHAT shows and
  types into Andy's desk session, the one session named `CHAT`, through the
  session view's guarded send path, even when that session is disabled for
  FLEET. Each target keeps its own log, draft and images, so a message can
  never go to the other one. The choice is kept per browser; when CHAT is not
  usable the switch is disabled with the reason beside it, and a CHAT view
  that loses its session stays put with send disabled. `/fleet/state` gains a
  `desk` object (alive, tmux, status, tool, or a short reason). The CHAT view
  asks with `desk=1` / `"desk": true`, so a new session in CHAT's old tmux
  session is refused (409 `not_desk`), never shown or typed into as CHAT. A
  dot on the FLEET button marks a FLEET reply that arrived while CHAT was
  shown.

- FLEET Clarify: a side chat about one open decision card, in the TUI's
  FLEET view (`k`) and on the `/fleet` page (the Clarify button). The
  answers come from a read-only fork of FLEET's own conversation, so FLEET
  is not interrupted and never sees the questions. The fork may read files
  and run a fixed list of look-ups (`git log`, `gh pr view`, `cu fetch`, …)
  and nothing else. Draft for FLEET asks the fork to write the decision the
  chat reached; Andy edits it and sends it as an Other answer through the
  usual path, so nothing reaches FLEET without his send. One chat per card,
  kept on the server across devices, until the card is answered or gone.
  Claude FLEET only: a grok fork cannot be held to look-ups.

- The TUI text can be selected and copied. `v` on the session list or in the
  inspector is select mode: mouse capture goes off, so a drag selects text and
  Cmd+C copies it; an amber hint shows, and `v` or Esc turns the mouse back
  on. An attach or prompt no longer turns capture back on behind select mode.
  The FLEET view keeps mouse capture on and has no select mode: there, use
  Option+drag (iTerm2) or the new `t` key. `t` shows the
  selected card's raw text: no indent, no hard wrap, the terminal soft-wraps,
  so a long command copies as one line, and capture is off on that screen.
  iTerm2's Option+drag also selects while capture is on.

- The TUI FLEET view (`F`) takes the mouse. The wheel over the details panel
  scrolls it 3 lines. The wheel over the card list moves the selection one
  card. A click on a card row selects that card. A click never sends, picks an
  option or confirms. While a confirm panel is open, and on the empty-view
  ship screen, the mouse does nothing. A plain drag no longer selects text in
  this view.

- FLEET card summaries in the TUI have clickable links (OSC 8): a markdown
  link `[4388c878](https://…)` shows only `4388c878`, and a bare http(s) URL
  links to itself; Cmd+click opens it in iTerm2. Other URL schemes show the
  label without a link. A label with a scheme, a non-ASCII letter or any
  dotted name other than the target's host shows the real target instead,
  in the TUI and on the FLEET page. Escapes count as zero width, and a link cut by the
  edge or a wrap is closed (and opened again on the next line). Under tmux
  this needs tmux 3.4+ with `set -as terminal-features 'xterm*:hyperlinks'`.

- The FLEET page can send images to a session. In the FLEET chat and in
  the session view, paste a screenshot, drop images on the chat, or tap the
  attach button (on a phone it offers the photo library and screenshots).
  Up to 5 PNG, JPEG, WebP or GIF images show as thumbnails with a remove
  button before the send. The page uploads each one to the new
  `POST /fleet/upload` (fleet auth, 10 MB cap, type sniffed from the bytes,
  a random name in `~/.claude/fleet/uploads/`, mode 0600), then types the
  message with one `Image: <path>` per image after the text, so Claude Code
  or grok reads the image from that path. Uploads older than 7 days are
  removed at server start and on each upload.

- The FLEET view shows an animated ship when FLEET is live and no card
  needs you: a tall ship, a sailboat or a one-line boat (whichever fits)
  over scrolling waves, bobbing, with a fluttering flag and a passing gull,
  above "all clear, captain", FLEET's status with the session and
  done-today counts, and the last done card. Cards that are only SENT do
  not hide it: a line counts them, Enter lists them, and Esc comes back.
  The animation runs only while the ship shows. Width math now counts wide
  runes (⛵, CJK) as two columns everywhere, so a line with them no longer
  runs past the right edge.

- The FLEET view colours the selected card's summary like light markdown: a
  bold-only line is a yellow heading, `**bold**` is bold, code is cyan, URLs
  are blue and underlined, `DR-1234` and `#1234` are magenta, "(FLEET lean)"
  is green, a leading HOLD / READY / UPDATE / RESULT gets its status colour,
  and list markers are dim. The text and its wrapping do not change.

- The FLEET view offers Other on every card with options, as the page does:
  `o` opens a box for Andy's own answer, and Enter sends it to FLEET as
  `Andy decides on <card id>: <text>`. It is a plain line, so the card does
  not lock or count it as answered.

- The server remembers which FLEET cards were answered. `/fleet/say` takes
  `optionKey`, `cardHash` and `correction` for a card answer and refuses a
  second one (`already_answered`), a card that closed (`card_gone`) or changed
  (`card_changed`). `/fleet/state` serves `cardHashes` and `answered`, kept in
  `fleet-answered.json`. `POST /fleet/card/dismiss` clears an unconfirmed
  answer. The page reads its Sent strip from this store, so every device
  agrees, and the Chat button no longer counts as an answer.

- The session list has a FLEET view. `F` opens the decision cards from the
  local service: 1-9 picks an option, Enter sends it after an optional
  comment, `c` corrects an answer, `x` dismisses an unconfirmed one. The list
  header shows a `FLEET 1 approve · 2 decide` badge while FLEET is running
  and cards wait. The TUI strips terminal escapes from all FLEET text.

- The FLEET view attaches to a card's session. `a` opens the tmux session
  the card names, or the one live session that works on the card's ticket,
  and the view comes back when you detach. It works over ssh when FLEET runs
  on a remote host. Only a session in the server's own session list can be
  opened. The footer shows `a attach` when a card has one session.

- The FLEET view and badge find FLEET on a remote host. When this host's
  service has no live FLEET, the TUI asks every `servers.yaml` host at once
  and uses the one that runs FLEET; the badge reads `FLEET@<host>`. Two live
  FLEETs show `FLEET ?` and a warning, and nothing is sent.

- The FLEET page's Working section opens with a capacity strip: one tile
  per model family (Fable, Opus + Sonnet, Haiku, Grok, then any other
  model). A tile shows the busy sessions against FLEET's cap with a bar,
  and the idle, shell, waiting and total counts. One free slot is amber;
  at or over the cap is red. A family with no cap shows only its busy
  count. A tile still filters the list, and "Show all" clears the filter.
  fleet-state.py stamps the caps (`CAPS`) into state.json as `caps`; the
  server serves the valid entries in /fleet/state.

- The FLEET page's Dependencies heading shows the age of the graph
  ("generated 12 min ago"), with the time in a tooltip. It turns amber after
  2 h. The server sends the age as `deps.generatedAt`: FLEET's `depsAt`
  from state.json, or `writtenAt` for an older state. fleet-state.py moves
  `depsAt` only when `deps` changes or FLEET passes `--deps-fresh`.

- The FLEET page's Fleet view has a Dependencies section. It draws the
  waits-for graph that FLEET writes to state.json (`deps`) as a left-to-right
  chart. The graph shows the people, PRs, events and tickets that sessions
  wait for. Session nodes show their live status and model and open the
  session. A node that two or more wait on is highlighted. The server drops
  edges to ended sessions.

- The FLEET page's empty Decide view now shows how many live sessions are
  busy and how many are idle (plus shell sessions, when there are any) under
  "Nothing needs you now."

- The live session table now shows AGE and SEEN as two columns. AGE is time
  since the session started. SEEN is time since last activity (what AGE
  used to show). Created sort marks AGE. Updated sort marks SEEN.

- The resume picker now searches Grok user prompts. It reads the first few
  turns from `chat_history.jsonl` (same cap as Claude) so typing a query
  matches a Grok session. The → overlay shows those prompts too. A session
  with no history file still lists, with empty prompts.

- Parked account snapshots now rotate their OAuth tokens in place (Claude
  Code's token endpoint, no `claude` binary). `account switch` installs the
  rotated blob so Claude Code starts with a fresh access token. The usage
  poller rotates an expired parked snapshot instead of sitting on
  `needs refresh`. A dead refresh token (`invalid_grant`) is `auth expired`.
  Do not rotate a snapshot whose identity now matches the live account: that
  grant is already in the Keychain.

- Grok rows now show a STATUS of `idle` / `busy` / `waiting`, derived from
  the session's `events.jsonl` tail (not a field Grok publishes). `waiting`
  is only an open `ask_user_question` (`waiting:input`); a tool permission
  prompt such as `run_terminal_command` is `busy`. A missing or unreadable
  log still renders as `-`.
- The `s`/`S` sort dialog gains a `g`/`G` toggle for group-first sort: when on,
  sessions rank by their assigned group (Shift-1..9) first, ungrouped sessions
  last, then by the normal sort mode within each group. Off by default; the
  choice persists in `~/.config/claude-sessions/group-sort`, and a small
  `group↑` badge appears in the header while it is active.
- The resume picker (`r`, and `GET /resumable`) now memoizes its two expensive
  per-file reads — the transcript head scan and the full-file line count — in
  `~/.claude/.resumable-cache.json`, keyed by (path, mtime, size). Every open
  used to redo both from scratch for every candidate it walked; a warm open now
  re-reads no transcript contents at all. On a 3356-transcript corpus that is
  692 head scans and 361ms cold against 0 and 17ms warm, and it survives a
  restart, so a fresh TUI launch benefits too. Rejected files are cached as
  well as accepted ones — most of what the collector opens is rejected on its
  contents, so caching only the rows would have bought almost nothing. Any edit
  or replacement of a transcript moves its mtime or size and is a miss by
  construction; entries are dropped once their file disappears or ages past the
  same 30-day cutoff the collector uses. Every filter, the per-session-id
  dedupe (including the fall back to an older valid copy), the mtime-desc
  ordering and the stop-at-the-cap laziness are unchanged.

- Local TUI kill (`actKill`): when the post-kill worktree removal fails (git
  refuses a dirty/untracked tree), offers to resurrect the session that was
  just killed right back into the same worktree checkout, then attaches — the
  same `ResumeSessionInWorktree` primitive the `r` resume picker uses.
- `account remove NAME` deletes one parked account snapshot — the credential
  blob (both platforms' file names, so a machine that has held either loses
  both) and the identity file beside it. It never touches the live login, and
  the rescue slot is unremovable by construction, since the only listing it
  validates against filters that name out. Removing the snapshot that stands
  for the account you are logged into is allowed but never quiet: it costs you
  the ability to switch back until `account save` recaptures it, so a terminal
  is asked and a pipeline has to pass `-y`. Local only — no endpoint, no TUI
  binding.
- `account switch` warns when Claude Code sessions are still running. Those
  processes hold the outgoing account's token and write a refreshed one back to
  the live credential store whenever it ages out, so one of them can overwrite
  the credential the switch just installed — or, when its own refresh token has
  been superseded and the server answers `invalid_grant`, make Claude Code zero
  the stored credential outright and log the host out of both accounts. Nothing
  can prevent that from here, so the switch says so and proceeds: it never
  refuses and never prompts, because the command is quite likely being typed
  inside one of the sessions it is warning about. `POST /account/switch`
  carries the same text in a new `warnings` field on the success response, and
  the Ctrl+W picker prints it.
- Inspector: press `i` to compose a line of text and send it as literal
  keystrokes (`tmux send-keys -l`) into the selected session's tmux pane,
  local or remote. Disabled with a "no tmux pane" hint when the session has
  none; a failed send keeps the buffer so it can be corrected and resent.
- Inspector: opening preview on a session resizes that session's tmux window
  to match the inspector's viewport, so its output wraps to your terminal's
  width instead of the width whoever last attached happened to have. Local or
  remote. The window is un-pinned again when you leave preview — including
  when you quit the TUI outright with the inspector still open, and before an
  Enter-to-attach hands you the real session.
- `GET /sessions` now carries an `api` object — `{"schema": 2, "capabilities":
  […]}` — so a client can tell an old host from a misconfigured one without
  probing endpoints. Until now nothing in any answer distinguished a server
  that enforced the `session_id` and `request_id` preconditions from one that
  silently ignored them, and every new endpoint would otherwise need its own
  "was that 404 an old server or a bad request?" dance. `schema` is bumped only
  when the payload changes in a way an older client cannot read past; adding an
  optional field is not that. `capabilities` is a flat list of action names a
  client gates its UI on. The object is emitted unconditionally and never
  omitted when empty: its **absence** is the signal that the host predates the
  handshake, which a client reads as schema 1 with the phase-B action set — so
  an old server stays healthy and simply shows an "update this host" hint where
  a name it needs is missing. The list lives in one function (`capabilities()`)
  which hands out a fresh slice per call, and clients must treat the names as
  permanent: append, never rename or reorder. A name is added by the same change
  that lands the route serving it — never ahead of one — so a name present here
  is a promise this build can keep.
- `GET /sessions/{pid}/preview` accepts `?offset=N` — the "preview-range"
  capability — so a client can page back through pane scrollback or transcript
  history instead of only ever reading the tail. `offset` counts rendered lines
  to skip from the newest end, the same unit whichever source answers, and it
  composes with `lines`/`bytes` rather than replacing them: those still size and
  cap the page. Absent or zero is byte for byte the request every client sent
  before paging existed — an unpaged capture sends the argv it always sent and
  never asks tmux for the pane geometry a page-back needs — so nothing that does
  not page pays for paging.

  Every answer is a 200, the one past the start of history included: an
  exhausted page is an empty body with the source header unchanged, never a 404
  and never a 500, so a client learns history has run out without having to read
  it out of an error. Paging is exact for a paused or finished session; a pane
  that is still printing shifts its own history under a plain offset, so a page
  taken mid-flow can repeat or skip lines.

  Each response carries `X-Claude-Sessions-Preview-Lines`, the number of lines
  in the body as the server itself counts them. A client pages by adding the
  number of lines it **received**, not the number it asked for — a page comes
  back short when `bytes` trims it or history runs out — so this is the number
  the next `offset` is built from, and it saves every client reimplementing "a
  trailing newline is not a line" and keeping that in step with the server
  forever. It is always sent, `0` included: its absence means the host predates
  the header, not that the page was empty.
- `GET /sessions/{pid}/attach` upgrades to a WebSocket carrying a live
  terminal, advertised as the `attach` capability. Every session already lives
  in tmux, so a faithful remote terminal is cheap in concept: the server
  allocates a PTY, runs `tmux attach-session` in it, and pumps bytes. Binary
  frames are raw PTY bytes in both directions; client→server text frames are
  JSON control, today only `{"resize":{"cols":C,"rows":R}}`, which becomes a
  `TIOCSWINSZ` on the master and so resizes the tmux client itself. An optional
  `?cols=&rows=` opens the PTY at the phone's own size, so the first frame it
  ever sees is not a standard 80x24 that resizes a moment later — which, with
  tmux sizing a window to its most recent client, the desktop user would watch
  happen too.

  `?readonly=1` runs the tmux client with `-r`, **and** drops every input frame
  server-side. The flag alone would put the enforcement inside the process a
  compromised or buggy client asked for; the drop is what actually holds, and
  it is proven by a test that starts the tmux client read-write while the
  connection stays readonly, so nothing but the server stands between a
  readonly socket and a live shell.

  Refusals happen before the upgrade, so nothing is started and no socket is
  accepted unless the PID still holds the `session_id` the client named
  (`session_mismatch` / `not_live`, the same precondition kill and migrate use)
  and that session has a pane (`no_pane`). They answer with the action-contract
  `{ok, error, code}` envelope but not with its HTTP 200 — a 200 in reply to an
  upgrade request is a protocol lie, and a WebSocket client is told the status
  and not the body — so a refused precondition is `409`, an over-cap session is
  `429` with `attach_busy`, and the body carries the precise code for anything
  that can read it. At most two terminals may be attached to one session at a
  time.

  A client hanging up closes the PTY and reaps the attach process, and nothing
  else: tmux detaches, and the session, its pane process and its scrollback all
  outlive the connection — the whole reason for attaching to tmux rather than
  to the process. A connection nobody has typed into for 30 minutes is closed
  with `1001 idle timeout`. Idleness counts client→server frames only, on
  purpose: tmux redraws its status line every `status-interval` seconds whether
  anybody is there or not, so a timer that terminal output could reset would
  never fire.

  The attach client's environment is built rather than inherited: `TERM` is
  forced (launchd starts this server with none, and tmux refuses to attach
  without one — and the PTY is read by the phone's emulator, never by the
  server's own terminal), `LANG` is forced to UTF-8 unless what was inherited
  already is, with a non-UTF-8 `LC_ALL`/`LC_CTYPE` dropped so it cannot undo
  that, and `TMUX`/`TMUX_PANE` are dropped so a server started from inside tmux
  does not produce a client that refuses to nest.
- Group assignments and the disabled bit are now **per-host shared state**,
  advertised as the `flags` capability. They live together in one file,
  `~/.config/claude-sessions/session-flags.json`, keyed by session id:
  `{"<session_id>": {"group": 3, "disabled": true}}`. `GET /sessions` carries
  both per row, and `POST /sessions/{pid}/flags {session_id, group?,
  disabled?}` sets them — action-contract envelope, `session_id` mandatory
  (there is no legacy caller to keep working, and a flag write with no
  precondition would act on whoever holds that PID now).

  The point is that both screens see the same badges. A group set on the phone
  shows up in the desktop's next poll, and one set in the TUI is visible to
  every client of that host — where before, groups were a client-machine-local
  file nobody else could read, so two desktops watching the same host disagreed
  and a phone saw nothing at all. Which host owns a flag follows the session,
  not the viewer: the TUI writes its own rows directly and sends a remote row's
  change to that row's host, exactly as `-`/`+` already did for disabled.

  `group: 0` clears an assignment; a field absent from the request body means
  "leave that flag alone", so a client changing one flag never overwrites the
  other from a stale view. An explicit `null` is rejected rather than read as
  either, per the tolerant-decoding rule: an absent field is an older client,
  a null one is version skew and is reported.

  Both writers on a host — the TUI and the server — take an OS file lock around
  a fresh read of the file, so neither ever writes back a copy made before the
  other's change. Unlike the two stores this replaces, a file that fails to
  parse is never overwritten: the store goes read-only, says so once on stderr,
  and leaves the bytes for a human, because a silent wipe would now lose every
  badge and disabled mark on the host at once. Entries are dropped when their
  session no longer resolves to anything live or resumable, and after 30 days
  with no sighting.
- `POST /devices/{token}/test` sends one test push to one registered device —
  the per-device form of `notify-test`, so a phone can test the push pipe from
  its own settings screen instead of needing a shell on the host. It answers
  `{"ok":true}` on delivery to Apple, `{"ok":false,"error":"..."}` carrying
  Apple's own reason string **verbatim** on failure, and `404` for a token this
  host has not registered. No request body is read.

  Two deliberate differences from the notification fan-out. A failed send is
  `200` with the `{ok,error}` envelope, not `5xx`: the send happened and its
  answer is the result, and the reason string — `BadDeviceToken`,
  `TopicDisallowed`, `ExpiredProviderToken` — is the whole point, so nothing
  rewords it. And a device Apple calls dead is *not* pruned here, unlike a real
  push: pruning would make the next test answer `404 unknown token` when the
  truth was "Apple rejected a token this host has registered", which is exactly
  how a sandbox/production mismatch reads. A diagnostic must not destroy the
  evidence it exists to produce.

  Advertised as the `test-push` capability, because that 404 already means
  "this host has no such token" — without the handshake a client could not tell
  it from an old host with no such route, and hiding the button on an old host
  is precisely what it needs the answer for.
- `POST /sessions/{pid}/kill` and `POST /sessions/{pid}/migrate` accept an
  optional `{"session_id": "…"}` precondition. A PID on its own proves nothing
  once a tmux pane has been recycled and handed that number to a different
  process, and a phone acting on a list it polled minutes ago is far more
  exposed to that than a desktop sitting on the same machine. When the id is
  supplied it is checked against the session the server itself resolves for
  that PID, then checked again from that PID's own session file immediately
  before the signal — the first list costs real I/O to build, so a pane
  recycled while it was being built would otherwise slip through. Either check
  failing refuses: nothing is terminated and nothing is spawned. Omitting the
  id, or sending an empty body (which is what `curl -X POST` with no `-d`
  does), keeps the previous behaviour, so the desktop and every scripted
  caller keep working.

  Two deliberate differences from the old responses, both on paths that
  previously said less than they knew: a kill against a PID with no live
  session now carries `code: "not_live"` alongside the same `error` text it
  always had, and a **malformed** request body is now rejected with `400`
  before anything is collected or signalled instead of being parsed as an
  empty one. The second is the point rather than a side effect — an unknown
  field, an explicit `null`, a bare `null` body, or trailing content all used to
  decode to an empty id, which this endpoint reads as "no precondition", so a client typo
  (`sessionId`, the spelling the iOS model uses) would silently turn a guarded
  kill into an unconditional one. An absent body and `{}` are still accepted
  and still mean "no precondition". Duplicate keys are not detected: Go's
  decoder applies last-one-wins without reporting it.
- `actionResult` gained an optional `code` field so a client can tell the two
  refusals apart without matching on prose: `session_mismatch` (that PID is
  live, but it is a different session now) and `not_live` (no live session
  there). Both mean "refresh, the row was stale"; neither means "retry".
  Logical failures still answer HTTP 200 in the same `{ok, error}` envelope,
  and `omitempty` keeps the new field invisible to clients that don't read it.
- `POST /sessions/new` accepts an optional `request_id` (8–128 characters of
  `[A-Za-z0-9_-]`; anything else is `400 bad request_id`) that makes spawning
  idempotent. It is the only mutating endpoint that is not naturally safe to
  repeat — a second kill finds nothing live, a second resume is refused with
  409, a second worktree remove fails validation, but a second spawn creates a
  second tmux session and a second Claude process in the same directory. A
  repeat of the same id joins a spawn that is still running and replays one
  that already succeeded, so the phone-timed-out-and-the-user-tapped-again case
  costs nothing. The id is the whole key: reusing one with a different body
  replays the first result rather than honouring the new body. Failed spawns
  are deliberately not remembered, so a retry genuinely re-runs — and to make
  that true, a spawn whose `send-keys` fails now tears down the tmux session it
  had already created, which would otherwise survive as an orphan and be
  duplicated by the retry. Bounded to 32 remembered ids for 10 minutes, in
  memory; when all 32 are still running the host answers `503` rather than
  growing past the bound, since evicting a running entry would strand its
  joiners into a second spawn. Retry that with the same id. The tmux session
  name is derived from the `request_id`, so if the post-failure cleanup itself
  fails, a retry collides with the surviving session and errors rather than
  quietly creating a second one beside it.
- `POST /sessions/{pid}/migrate` now verifies the session file it re-reads
  rather than adopting it. It always re-read the PID's file to find the
  transcript to resume, so a pane recycled between the caller's check and that
  read would have had the new occupant killed *and* its transcript resumed.
  It also confirms the old process actually died before creating the new tmux
  session — counting a `kill(pid, 0)` of `EPERM` as *alive*, since that means
  the process exists and merely cannot be signalled — both signals discarded their errors, so a failed kill read exactly
  like a successful one, and two live sessions on one transcript corrupt it.
  A migrate that cannot confirm the process is gone now fails instead.
- `claude-sessions service install|uninstall|status` runs the server as a
  supervised background service — a launchd LaunchAgent on macOS, a systemd
  `--user` unit on Linux. `install` writes the unit and loads it, so the server
  is running when the command returns; re-run it to change `--port`/`--bind` or
  after upgrading the binary, since neither supervisor restarts a service whose
  binary was replaced underneath it. On Linux it also enables linger so the
  service survives logout. `status` is scriptable: exit 0 running, 1 loaded but
  not running (or unanswerable — no console session on a Mac, no user D-Bus
  session on Linux), 3 not loaded. The unit carries an explicit `PATH`, because
  supervisors start services with a near-empty one and this binary shells out to
  `tmux`, `tailscale`, and `claude` by bare name — without it tmux detection
  silently finds nothing and `--bind tailscale` crash-loops under `KeepAlive`.
  Neither unit keeps stdout, since the server prints its bearer token there at
  startup; stderr, which carries the "listening on" and notification lines, is
  what gets logged.
- `account switch NAME [--server S]`, `account save NAME` and
  `account list [--server S]`, plus `Ctrl+W` in the live view and a new
  `POST /account/switch`, port the standalone `claude-switch` scripts into the
  binary. Same files, same formats, same paths, so either tool still works on
  any machine. `Ctrl+W` lists the accounts the selected row's host holds —
  built from data the pollers already have, so it opens without fetching —
  marks the current one, and `Enter` applies it immediately (local rows switch
  in-process, remote rows post to that host); there is no confirmation step by
  design. `account list` reuses `GET /sessions`' existing `usage` /
  `knownAccounts` / `activeSnapshotName` fields rather than adding a second
  read endpoint, and an unreachable host prints its error in place of its rows
  instead of aborting the table.
  Two properties are worth knowing. Switching to the account that is already
  active is a **true** no-op — zero files touched — because re-applying a
  snapshot would overwrite a live token that may have refreshed since capture
  with an older one. And before the live credential is overwritten it is copied
  unconditionally to a single rolling `.last-switch-rescue.<ext>` slot, and
  again under its own name when the outgoing account can be identified, so no
  switch can leave you with no copy of the account you were just on — including
  the case where that account matches no snapshot at all. Concurrent switches
  and saves on one host serialize through an advisory lock on
  `~/.claude/.account-switch.lock`; a live Claude Code process rewriting the
  credential mid-switch remains an accepted, documented residual window.

### Changed

- FLEET gets its events as one message. Blocked, question, ClickUp and idle
  events that wait are joined into one line (`[claude-sessions event] blocked
  … | question … | ticket … | idle …`), at most one every 60 s, instead of one
  message per loop. One kind alone reads as before.
  `~/.config/claude-sessions/event-batch.json` `{"seconds": 60}` (10 to 600)
  sets the window. `batchSeconds` in `idle-events.json` is still accepted but
  has no effect. The `*-events status` commands show the window.
- Idle events back off their reminders. A session that stays on the same
  last message is reminded 4 h after the report, then the gap doubles (8 h,
  16 h) up to 24 h, so reminders land at about 4 h, 12 h, 28 h, 52 h, …
  instead of every 4 h. The line says the real time since the first
  delivery, `idle (reminder, 12h same message)`. The count lives in the
  state file's `sent` entries (`reminders`, `firstAt`); a new message starts
  it again, and an older state file reads as no reminders yet.
- The FLEET view no longer moves the list when the selection changes. Each
  card is one list line; the selected card shows in full in a details panel
  under a rule, which starts on the same row for every card. A long list
  scrolls around the selection, PgUp/PgDn scroll the panel, and the confirm
  panel opens in the panel area with the list left in place.
- The `/fleet` page header is one row on a phone; a tap on the quota
  values shows the rest.
- STATUS now shows `waiting` with no reason suffix. A blocked session used
  to render as `waiting:permission prompt` or `waiting:input`. The color
  and sort rank are unchanged.

### Fixed

- Previews no longer pile up on a slow host: a preview of a session without a
  tmux pane reads only the end of its transcript, and overlapping requests for
  the same preview share one read (about 150 full reads of one transcript had
  been running at once).
- A server restart continues from saved cost totals instead of re-reading every
  live transcript before its first answer.
- Two overlapping refreshes could take a growing transcript for a truncated one
  and re-read all of it.

- An overloaded host no longer flips to unreachable on one slow refresh:
  `GET /sessions` answers with its last good list (up to 60 s old) when a new
  collection takes over 2 s or fails. The systemd unit also sets
  `CPUWeight=1000` in the slice tmux's pane scopes use (`Slice=-.slice`), so
  the server gets CPU ahead of the sessions it lists; re-run `claude-sessions service install` to pick it up.

- Fleet view (TUI): a failed poll no longer replaces the cards with "FLEET host
  … is not reachable". The cards, the scroll and an open panel stay, and the
  header says the host is not reachable and how old the cards are.

- Ctrl+W tells FLEET about an account switch only when the switch was on the
  machine FLEET runs on. A switch on any other host sends nothing, and its
  toast no longer mentions FLEET.

- Ticket and conversation summaries cost far less. The `claude -p` call
  runs with `--safe-mode --strict-mcp-config --no-session-persistence`: no
  CLAUDE.md, hooks, skills, plugins or MCP context ($0.005 instead of $0.079
  on a one-line input) and no transcript left under `~/.claude/projects`.
  Every summary goes through one entry point that remembers its last 512
  answers by backend, instruction and input for 24 h, so the hourly ticket
  refresh runs only `cu fetch` unless the ticket text changed. After a
  failure the summarizer pauses instead of retrying every 15 s: an input
  that keeps failing waits 15 s, 1 min, 5 min, 15 min, then 30 min on its
  own while other inputs still run; failures of two or more distinct
  inputs pause the whole backend on the same schedule, and a failed run
  that reports `You've hit your … limit` pauses it 30 min at once. A
  timeout pauses at most 5 min. A ticket that could not be summarized
  keeps its raw-text fallback until the pause ends, without a new
  `cu fetch`.
- A TUI row that fills the whole width no longer loses its last character.
  The screen renderer wrote erase-line after it, and with autowrap off the
  cursor sat on that last cell.
- The `/fleet` page no longer shows a success toast after a card answer is
  sent. The card moving to the Sent strip is the signal. Errors, an
  unconfirmed delivery and the busy-FLEET notice still show a toast.
- The `/fleet` page scrolls to the next open decision card after a send
  is confirmed. It stays where it is when no open card is left.
- A Grok row sitting on `ask_user_question` no longer shows STATUS `busy`.
  Grok auto-allows the tool (`permission_resolved`, `wait_ms:0`) and then
  waits for the answer; that allow is not the answer. STATUS is
  `waiting:input` until `tool_completed`. A deny or cancel still ends the
  wait, because the question never ran.
- Auto-save of `latest` now includes Grok sessions. Restore resumes them
  with `grok --resume` in that session's cwd. A host with only Grok rows
  no longer leaves `latest` frozen.
- `--bind tailscale` no longer exits 1 on the first empty lookup.
  The macOS app CLI needs a TERM, and launchd agents have none.
  Without it the CLI prints CLIError 3 and the LaunchAgent crash-loops,
  so auto-`latest` snapshots freeze. The lookup now sets `TERM=dumb`
  and retries until an IPv4 exists.
- A carried-forward account usage bar (numbers stay on screen with no age
  bound once a fetch fails, marked `stale`) no longer shows every reset-time
  trailer as "<1m" once its actual reset window has passed — that read as
  "resets any second now" when the numbers were really just old, sometimes for
  hours. The trailer is blank instead once a bucket's `ResetsAt` is unset or
  already past, the same "better a blank than a misleading countdown" rule the
  Codex usage line already applied to an unset reset time.
- The resume picker no longer reports a busy host as unreachable.
  `GET /resumable` head-scanned and line-counted *every* transcript inside the
  30-day window and then discarded all but the newest 100 — on a host with
  5363 transcripts (157MB) that is a >50x waste and took 5.8–6s, past the
  picker's 5s per-host timeout, so a perfectly healthy host whose `/sessions`
  answered in 0.3s read as down. The collector now splits into a cheap
  stat-only pass (glob, mtime cutoff, live ids) and an expensive pass that
  walks the survivors newest-first and stops the moment the cap is full, so it
  parses only as many files as it takes to fill the 100-entry cap, not every
  match — the exact count depends on how many recent transcripts get rejected
  by content filters (sidechain/agent transcripts, no cwd, scratch cwds); on a
  3348-transcript corpus this cut head scans from 3348 to 686 and full-file
  line counts from 608 to 100, taking the endpoint from 2.58s to 0.39s. Every
  filter, the per-session-id dedupe, and the mtime-desc ordering are
  unchanged — including the subtle case where a session id's newest
  transcript fails a content filter and an older, valid copy of it is what
  gets listed.
- Account rate limits are now attributed to the account the *token* belongs to,
  not to whatever `~/.claude.json` happened to say. Every usage fetch is paired
  with a profile lookup on the same token, and the verified email wins over the
  file read. This closes a read-order race — the token was read at one instant
  and the email at another, so a switch in between labelled one account's
  numbers with another's — and it makes the clobber above *visible*: a header
  suddenly showing an unexpected address is the credential store and the
  identity cache having drifted apart. The probe is a strict upgrade, never a
  precondition: it only runs after the numbers arrive, and any failure to reach
  it falls back to exactly the behaviour before this change.
- A credential snapshot whose token provably belongs to a different account
  than its `.<name>.account.json` claims now reads as `wrong identity` instead
  of putting that other account's bars on screen under this one's email. It is
  its own tag rather than `bad snapshot` (the file is perfectly readable) and
  never `auth expired` (the credential works — it is the name on it that is
  wrong); the fix is `account save <name>` while logged into that account.
  Carry-forward is unchanged, so this account's own last verified reading still
  shows, marked stale.
- `account switch` validates the snapshot before installing it. A credential
  with no refresh token, or one whose refresh token has already expired, is
  refused outright — installing it is a switch that logs the host out as soon
  as the access token ages out, which is exactly the failure that reads as "the
  switch worked and then everything broke". An expired *access* token is still
  fine and is not probed. When the access token is still valid, the profile
  endpoint is asked whose it is and a disagreement with the identity file is
  refused too — the same misattribution reported above, caught before it
  becomes the live credential. That probe is advisory: validation works offline,
  and an unreachable endpoint leaves the two file-only checks as the decision.
- `account save NAME` refuses to file the live credential under a name that
  already stands for a different account, which would misattribute the
  snapshot and make the next switch to that name install the wrong login.
  Refreshing a snapshot of the same account after a relogin — the documented
  use — is untouched, and a first save of an unclaimed name is never refused.
  `--force` reassigns deliberately, and still clears the pending-switch marker,
  so `save` remains the one complete recovery step.
- `--bind tailscale` now finds the CLI when it is not on `PATH`. The macOS GUI
  builds ship it inside the app bundle and install no symlink, so a Mac fully
  authenticated to a tailnet had nothing named `tailscale` to run and reported
  "no Tailscale IPv4 found — is tailscaled running and authenticated?", which
  is the wrong thing to go and check. `/Applications/Tailscale.app` and the two
  common install prefixes are tried after `PATH`, and the two causes now get
  different messages: one names the missing command and how to fix it, the
  other names the binary it actually ran and quotes what it printed. Under
  `service install` this was a permanent restart loop rather than a single
  confusing line.
- `--bind tailscale` validates that the CLI actually returned an address. The
  macOS bundled CLI exits 0 and prints "The Tailscale GUI failed to start" on
  stdout when it has no GUI session to talk to — which is what a launchd agent
  gets — and that sentence was being used as the bind address, failing with a
  DNS lookup of it. Note this means `--bind tailscale` cannot work from a
  LaunchAgent on a Mac whose only CLI is the app bundle; pass the address.

### Changed

- The Grok extra-usage bar now uses a $10,000 cap when auto-topup is on and
  `maxAmountPerMonth` is missing. A set max still wins. An on-demand cap still
  wins first. This is display only; it does not write a billing rule.

- `GET /usage` no longer calls Anthropic. It used to fetch the live account's
  and every known account's rate-limit percentages on a remote caller's
  behalf, single-flighted and briefly cached — which stopped the endpoint from
  polling forever, but not from multiplying requests: the same account is
  routinely held as a credential snapshot on two or more machines, so every
  client polling every configured remote spent that account's shared
  per-token budget again on top of whatever the machine actually using it
  already spent locally. The endpoint now reports account identity only
  (names, emails, which one is live) and never fetches numbers — only a
  client running directly against an account, whether this machine's own TUI
  or one SSHed onto the account's host and run there, ever spends its budget.
  The header's remote account bars disappear as a result (a remote host's
  heading still shows which account it's logged into); the Ctrl+W switch
  picker and `account list` are unaffected, since they only ever needed the
  identity half. Two smaller consequences: the live account's email in the
  response is now always the file read (`~/.claude.json`), never the
  token-verified one, since verifying it needs the very fetch this removes —
  so a credential clobber on a remote host is now only visible from that
  host's own client, not from `/usage`. And `usage.info` /
  `knownAccounts[].info` in the wire response are always `null` for a remote
  host now (the field shape is unchanged, only the values), which affects any
  non-Go client reading this endpoint directly, not just this TUI.
- Account usage bars (both the live account and every known account) no
  longer drop to a bare "rate limited" placeholder once an outage outlasts 15
  minutes. Carried-forward numbers used to be dropped past that bound on the
  theory that stale percentages mislead more than they inform; in practice an
  account near its weekly cap can stay throttled far longer than that, and
  the placeholder threw away perfectly readable (if aging) bars for no
  numbers at all. There is no age bound now — a carried reading shows for as
  long as an account stays down, still marked `stale` so it's never mistaken
  for current, with its original fetch time preserved. The same removal
  applies to the on-disk seed a cold TUI start reads before its first poll
  lands; that seed is now always marked `stale` too, since without the old
  age bound it would otherwise be indistinguishable from a live reading for
  as long as the account stayed unreachable.
- Known-account fetches (`account list`, the Ctrl+W picker, the header's
  known-account bars) go one account at a time now instead of all at once, and
  an account that failed to fetch this pass (a genuine failure, or a
  synthesized backoff answer) is retried first next pass — a chronically
  throttled account no longer settles at the back of the queue behind every
  healthy one.
- The consecutive-429 backoff wait (live account and every known account) is
  now persisted to disk, not just held in memory. A TUI restart mid-wait used
  to lose it entirely and fire a real request on its very first pass, against
  an endpoint that had just said not to; a restart now loads the wait it left
  off with and honors it. The wait's ceiling — how long a 429's own
  `Retry-After` may extend it — is also raised from 15 minutes to 1 hour: a
  live throttle was observed asking for ~31.6 minutes, which the old ceiling
  was silently truncating. A loaded deadline further out than the ceiling is
  clamped, and the corrected value is written back to disk so a crash loop
  can't keep re-clamping the same bogus far-future timestamp forever without
  ever actually fixing it.
- Switching accounts (`account switch`, Ctrl+W) no longer loses either
  account's cached usage numbers or backoff wait. Live-account and
  known-account numbers used to be cached in separate files split by role, so
  a switch reset both sides' state: the incoming account started its numbers
  over as if never seen, and the outgoing account's backoff streak vanished
  the moment it reappeared as a known account. Both now read and write one
  cache entry per account (numbers and backoff together), keyed by
  claude-switch snapshot name rather than by role, so switching just changes
  which slot is being asked for — a known account's existing carried numbers
  and armed wait show up immediately on the live side the moment it becomes
  live, and vice versa. Writes go through the same atomic temp-file-then-rename
  helper account switching already used, since one account's file can now
  legitimately have two writers (the live and known-account pollers both touch
  it across a switch). A loaded entry whose claimed account doesn't match
  who's actually live — a stale file, or a snapshot name reassigned to a
  different account — has neither its numbers nor its backoff trusted; a live
  account that has never been `account save`d, or whose identity is
  momentarily unreadable, falls back to the in-memory-only backoff behavior
  every account had before this change, so it loses nothing either — and that
  fallback state survives switching to and from other accounts without being
  overwritten.
- `-s` prints the bearer token only when stdout is a terminal. Redirected or
  piped output gets the path to the token file instead, so `claude-sessions -s
  > server.log` no longer copies a secret that lives `0600` on disk into
  whatever mode the shell creates. The rest of the banner is unchanged.
- Push notifications to a paired iPhone when a session becomes blocked on you.
  The server polls a new cheap collection path (identity and status only, no
  transcript scanning) and runs an explicit wait-generation state machine, so an
  alert fires only after a session has been waiting for two consecutive polls —
  a prompt answered at the keyboard within a couple of seconds never reaches the
  phone. Each host signs its own ES256 provider tokens and talks to Apple
  directly; there is no relay and no third-party service. Configure via
  `~/.config/claude-sessions/apns.yaml`; without it the server behaves exactly as
  before and logs one line saying notifications are off.
- `claude-sessions pair` prints a terminal QR for the iOS client. It encodes the
  host, port, and a five-minute single-use code — never the bearer token, which
  the app fetches once by exchanging the code. The code is cleared when `pair`
  exits, so a photographed QR stops working almost immediately.
- `claude-sessions notify-test` sends a test push to every registered device and
  prints Apple's reason string per failure, so a silently broken watchdog is
  visible rather than indistinguishable from a quiet week.
- New authed routes `POST /devices`, `DELETE /devices/{token}`, `POST /pair/arm`,
  and `POST /pair/disarm`, plus `POST /pair/exchange` — the only unauthenticated
  route, and inert unless `pair` is running with a live code.
- Killing the last session running in a git worktree now offers to remove that
  worktree. Available from the TUI (local and remote rows), and from
  `claude-sessions kill` via a second prompt or `--remove-worktree`. Removal
  runs plain `git worktree remove` from the main checkout — no `--force`, so a
  dirty or untracked-file worktree is kept and git's refusal is shown. The
  branch is never touched. Remote kills carry the decision in the kill response
  and remove through the new authed `POST /worktree/remove`, which validates the
  path and refuses a worktree that has since gained a live session.
- Remote image paste: pressing Ctrl+V while attached to a remote session pastes
  the image from the local clipboard into the remote Claude prompt as a file
  path. A tmux binding on the server host relays the request through the server
  (`/paste-request`, `/paste-wait`, `/paste`); the attached client reads its own
  clipboard (`pngpaste`/`osascript` on macOS, `wl-paste`/`xclip` on Linux) and
  pushes the PNG. With no client attached or an empty clipboard, the keystroke
  passes through as a native Ctrl+V. The binding is installed only on Linux
  servers (macOS keeps native local paste).
- Local and remote host headings now show the raw 1-, 5-, and 15-minute load
  averages (`LOAD 1.24 0.96 0.72`) alongside the aggregate CPU/MEM figures.
  Unavailable load renders atomically as dashes (`LOAD -- -- --`).
- Account rate-limit usage bars (5-hour + weekly, like `/usage`) in the TUI
  header, refreshed every 2 minutes in the background. Hidden when
  credentials or the endpoint are unavailable.

## [v1.1.0] - 2026-05-28

### Added

- `enable: false` field in `servers.yaml` — hides an entry from the TUI,
  remote polling, and lookups without removing it from the config. Defaults
  to `true`, so existing configs are unaffected.
- One-liner installer: `curl -fsSL https://raw.githubusercontent.com/rainder/claude-sessions/main/install.sh | bash`.
  Auto-detects OS/arch, downloads the release binary, verifies SHA256.
  Honors `VERSION=` and `INSTALL_DIR=` env vars.
- `(loading...)` placeholder for a remote section before its first fetch
  completes, so users can see which servers are still pending.

### Changed

- Remote fetches now stream asynchronously. The render loop reads from a
  background `RemoteHub` snapshot instead of calling `FetchAllRemote()`
  synchronously every tick, so a slow/unreachable host can no longer freeze
  keystrokes or auto-refresh. Each server's row populates as soon as that
  host replies; prior data is preserved across cycles so a flaky host's row
  doesn't blink to blank.
- Per-host HTTP timeout bumped from 2s to 5s. Made tolerable by the async
  fetcher above.
- `CollectLocal` now issues a single `ps -A -o pid=,ppid=,%cpu=` call
  instead of one `ps -p` per session per tick. Drops N+1 process spawns to
  1 per refresh, regardless of session count.

## [v1.0.0] - 2026-05-27

Initial release. Single static binary; cross-compiled for darwin/arm64,
linux/amd64, linux/arm64.

### Live TUI client

- Auto-refreshing table (2s wall-clock tick via `unix.Select`; works even under
  continuous input)
- Arrow-key navigation with selection persistence across refreshes
- Full vs. minimal view modes (`m` to toggle, persisted at
  `~/.config/claude-sessions/view-mode`)
- Help modal (`?`), redraw (`r`), quit (`q` / Ctrl-C / Ctrl-D)
- Status glyphs in minimal view: ● busy (red), $ shell (cyan), ! waiting
  (yellow), · idle (dim)
- Path squashing in full view:
  `~/Developer/trecs-brain/src/dir` → `~/D/tb/s/dir`

### Actions on the selected session

- `k` — kill (tmux-aware: kills the tmux session when the pid is in a pane)
- `a` — attach (or offer to migrate to tmux first)
- `p` — preview: pixel-perfect tmux pane capture, or filtered JSONL transcript
  tail for non-tmux sessions
- `n` — spawn new tmux+claude session with a cwd picker built from live
  sessions plus project history

### Server mode (`-s`)

- HTTP+JSON server with bearer-token auth (token auto-generated on first
  start, persisted at `~/.config/claude-sessions/server-token` mode 0600)
- Configurable bind interface — default `127.0.0.1`, with `--bind tailscale`
  to auto-detect the host's Tailscale IPv4 and `--bind <addr>` for any
  explicit address
- Endpoints: `GET /sessions`, `GET /sessions/<pid>/preview`,
  `GET /sessions/<pid>/tmux-info`, `POST /sessions/<pid>/kill`,
  `POST /sessions/<pid>/migrate`, `POST /sessions/new`

### Multi-host client

- YAML server list at `~/.config/claude-sessions/servers.yaml`
- Parallel polling (2s per-host timeout) with goroutines
- Per-host sections in the table; unreachable hosts shown inline
- Remote actions (kill / attach via ssh / preview / migrate / new) dispatch
  transparently when a remote row is selected
- `ssh_user` / `ssh_host` config fields for per-host SSH overrides

### Scriptable subcommands

`list`, `kill`, `migrate`, `new`, `attach`, `preview`, `tmux-info` — all
non-interactive, usable from shell pipelines.

### Build / install / deploy

- `make build` cross-compiles all three target binaries into `./bin/`
- `make install` copies the host-arch binary to `~/.local/bin/claude-sessions`
- `make deploy-linux-{amd64,arm64} HOST=...` for remote deploys via ssh/scp
- Personal shortcuts go in `Makefile.local` (gitignored, auto-included)

### Notable implementation details (for future contributors)

- Single stdin consumer: cooked-mode prompts (`bufio.Scanner`) and raw-mode
  polling never race
- `term.MakeRaw` zeros OPOST; we restore it after every transition so `\n`
  still translates to `\r\n` in alt-screen
- Tmux pane detection checks the pid itself before walking parents (covers
  `tmux new-session "claude ..."` where claude *is* the pane process)
- `unix.Select` instead of `os.Stdin.SetReadDeadline` because stdin
  inherited at process start isn't registered with Go's netpoller
