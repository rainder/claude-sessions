package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// enableOutputProcessing re-enables OPOST | ONLCR after term.MakeRaw, which
// turns them off. Without this, '\n' moves the cursor down but not back to
// column 0, breaking every multi-line render.
func enableOutputProcessing(fd int) {
	t, err := unix.IoctlGetTermios(fd, ioctlGetTermios)
	if err != nil {
		return
	}
	t.Oflag |= unix.OPOST | unix.ONLCR
	_ = unix.IoctlSetTermios(fd, ioctlSetTermios, t)
}

// marqueeInterval is the frame period for scrolling overflowing DIR cells.
// Currently unused: marquee animation is disabled (see the render closure in
// RunTUI) and trimmed cells render statically at step 0.
const marqueeInterval = 300 * time.Millisecond

// Key constants for arrow keys and Esc, shared with the inputDecoder in
// tui_events.go (which returns them alongside its own KeyEnter/KeyHome/… set).
const (
	KeyUp    = "\x00up"
	KeyDown  = "\x00down"
	KeyLeft  = "\x00left"
	KeyRight = "\x00right"
	KeyEsc   = "\x00esc"
)

// readModalEvents waits for key input or one of the modal's allowed wake
// sources. The caller owns the persistent decoder so split escape sequences and
// lone Esc flushes survive successive modal redraws. Mouse-only input remains
// ignored; it cannot dismiss or redraw a modal without a wake source.
func readModalEvents(dec *inputDecoder, wakes []wakeFD) ([]string, wakeKind) {
	for {
		events, woke := pollEvents(dec, 0, wakes)
		var keys []string
		for _, ev := range events {
			if ev.kind == eventKey {
				keys = append(keys, ev.key)
			}
		}
		if len(keys) > 0 || woke != wakeNone {
			return keys, woke
		}
	}
}

// inspectorPaneRowMultiplier oversizes the previewed tmux pane's height
// relative to the inspector's own viewport: the pane is resized to
// inspectorPaneRowMultiplier x innerRows while inspectorViewState's own
// viewportRows stays at innerRows, so the extra rows the live app renders
// into become scrollable history inside the inspector (PgUp/PgDn) that would
// otherwise not exist for a pane running an alt-screen full-redraw app —
// capture-pane on such a pane returns only the current WxH grid, never real
// tmux scrollback, so a 1x pane leaves nothing to scroll into.
const inspectorPaneRowMultiplier = 4

// inspectorPaneSettleDelay is how long shrinkInspectorPaneToContent waits
// after the oversize resize before capturing the pane to measure it: the
// live app needs a moment to receive SIGWINCH and redraw at the new size, and
// capturing too early would read its old, smaller frame as "blank" and shrink
// the pane right back down. A too-early or otherwise failed probe is
// harmless (capInspectorPaneRows refuses to shrink on a blank capture), so
// this is a best-effort settle time, not a correctness requirement.
const inspectorPaneSettleDelay = 80 * time.Millisecond

// inspectorChromeRows is the number of *fixed* rows RenderInspector reserves
// around the scrolling body (title, metadata, separator, footer). A loaded
// ticket summary costs inspectorSummaryExtraRows on top of it, so the viewport
// height is the terminal height minus both, and must match the body arithmetic
// in RenderInspector.
const inspectorChromeRows = 4

// RunTUI is the live view: alt-screen, raw mode, mouse reporting, and a single
// event loop owning two screens — the session list and the fullscreen
// inspector. Returns nil on clean quit (q / Ctrl-C / Ctrl-D), or an error if
// setup failed.
func RunTUI(interval time.Duration) error {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return fmt.Errorf("stdin is not a terminal")
	}
	oldState, err := term.MakeRaw(fd)
	if err != nil {
		return fmt.Errorf("set raw mode: %w", err)
	}
	defer term.Restore(fd, oldState)
	// Re-enable output processing so '\n' still translates to '\r\n'.
	enableOutputProcessing(fd)

	// Enable mouse reporting, then alt-screen, hide cursor, disable line-wrap.
	// All restored on return (reverse of the setup order). Mouse reporting is
	// what stops a drag from selecting text; v turns it off (select mode).
	writeMouseMode(os.Stdout, mouseMode.wanted())
	fmt.Print("\033[?1049h\033[?25l\033[?7l")
	defer func() {
		writeMouseMode(os.Stdout, false)
		fmt.Print("\033[?7h\033[?25h\033[?1049l")
	}()

	viewMode := LoadViewMode()
	sortMode := LoadSortMode()
	groupSortOn := LoadGroupSort()
	// flagsStore holds this host's shared per-session flags — group assignment
	// and disabled state both (session_flags.go), host-owned and visible to
	// every client polling this host. groupFilterState (zero value = no filter) is
	// runtime-only — never persisted. pendingHide arms the inverse-filter
	// binding: 'h' sets it and the next keystroke resolves it (see
	// groupFilterTransition). textFilter is the '/'-driven free-text filter
	// (also runtime-only); its effective query composes with groupFilterState
	// (AND). groups is a per-settle snapshot of the store's assignments,
	// reused for badge rendering and the filter predicate. hideDisabled is the
	// 'd' toggle (also runtime-only) that composes (AND) with the group
	// filter and text query.
	// The store's one-time migration notice is taken rather than printed: this
	// runs on the alternate screen, so a stderr line here is painted over by
	// the very first repaint. It becomes the opening toast instead (below).
	flagsStore, migrationNotice := LoadFlagsStoreWithNotice()
	var groupFilterState groupFilter
	var pendingHide bool
	var textFilter textFilterState
	var hideDisabled bool
	var groups map[string]int
	var local []Session
	var remotes []RemoteResult
	var targets []selectionTarget
	// killJobs tracks kills started by actKill that are still running in the
	// background (see kill_async.go). Declared here (ahead of makeCtx) so
	// makeCtx's killInFlight closure can read it directly.
	var killJobs []*killJob
	// killedLocal holds local sessions whose kill job succeeded but which a
	// LocalHub snapshot may still list: the collect runs off this loop, so a
	// snapshot taken before the process died can land after the job did.
	// Those rows are dropped at once and kept out of later snapshots until
	// one no longer lists them, and killInFlight keeps refusing a second
	// Ctrl+X on them (it would reattest a dead pid and toast a false
	// "kill failed").
	killedLocal := map[killedKey]bool{}
	dropKilledLocal := func(rows []Session, prune bool) []Session {
		return filterKilledLocal(rows, killedLocal, prune)
	}

	// Remote fetches run in a background goroutine so the render loop never
	// blocks on a slow/unreachable host (the per-host HTTP timeout is 5s,
	// which would otherwise freeze the UI for that long every tick). Each
	// host's row populates as its reply arrives — locals paint immediately
	// and remotes stream in independently.
	hub, err := NewRemoteHub(interval)
	if err != nil {
		return fmt.Errorf("init remote hub: %w", err)
	}
	defer hub.Shutdown()

	// This host's rows are collected off the input loop too (local_hub.go):
	// collectClientLocal can block on a hung service or a cold cost scan, and
	// on this loop that froze every key until it returned. The first frame
	// still comes from one synchronous collect below, so it is never empty.
	localHub, err := NewLocalHub(collectClientLocal, interval)
	if err != nil {
		return fmt.Errorf("init local hub: %w", err)
	}
	defer localHub.Shutdown()

	// Account usage bars: same non-blocking pattern as the remote hub. The first
	// paint happens with no bar; it appears once the initial fetch lands (no wake
	// pipe — the next tick repaints anyway). Both snapshots arrive account-paired
	// at fetch time (the Anthropic email is re-read each fetch, so a mid-run
	// relogin re-attributes the bar; the Codex email rides in its payload), so
	// each bar can be deduped/labeled against remotes on a different account.
	usageHub := NewUsageHub()
	defer usageHub.Shutdown()

	codexUsageHub := NewCodexUsageHub()
	defer codexUsageHub.Shutdown()

	grokUsageHub := NewGrokUsageHub()
	defer grokUsageHub.Shutdown()
	// This host's Vertex spend: the local service's cache file, never a fetch.
	localVertex := &vertexCacheReader{}
	// Whether this host's Claude Code bills through Vertex/Bedrock: a free
	// settings.json read, polled off the render path.
	claudeProviderHub := NewClaudeProviderHub()
	defer claudeProviderHub.Shutdown()

	// Every account this machine holds a claude-switch credential snapshot for,
	// polled the same way but read-only from the snapshot files — the live
	// credential is never touched, so the account actually logged in here keeps
	// working exactly as before.
	knownAccountsHub := NewKnownAccountsHub()
	defer knownAccountsHub.Shutdown()

	knownGrokAccountsHub := NewKnownGrokAccountsHub()
	defer knownGrokAccountsHub.Shutdown()

	// Each remote host's accounts come from its own /usage endpoint rather than
	// riding /sessions. That endpoint never calls Anthropic at all any more — it
	// reports identity only (names and emails, for the Ctrl+W switch picker and
	// the header's account label), never percentages, so a remote host never
	// spends another machine's account budget on this client's behalf. The
	// `ignore` list this closure still builds is accepted but no longer acted on
	// server-side; kept for a future scoped-fetch endpoint that would want it.
	remoteUsageHub := NewRemoteUsageHub(func() []string {
		return localFreshAccountEmails(
			usageHub.Snapshot(),
			derefKnownAccounts(knownAccountsHub.Snapshot()),
		)
	})
	defer remoteUsageHub.Shutdown()

	// FLEET badge: polled on the hub's own goroutine (fleetLocal.State holds a
	// lock across a network call); the render path reads only Snapshot.
	fleetSrc := &fleetLocal{remotes: fleetRemoteServers}
	fleetSrc.spool = newFleetSpool(fleetSrc, fleetSpoolDir())
	go fleetSrc.spool.run()
	fleetBadgeHub := NewFleetBadgeHub(fleetSrc.State, fleetBadgeInterval)
	defer fleetBadgeHub.Shutdown()

	hostUsageHub := NewHostUsageHub(interval)
	defer hostUsageHub.Shutdown()
	localName := shortHostname()

	// Resize handling: a SIGWINCH-driven wake pipe lets a blocked pollEvents
	// return so we redraw at the new size. One goroutine translates the signal
	// to a pipe write and never touches stdin (single-consumer invariant).
	rw, err := newResizeWake()
	if err != nil {
		return fmt.Errorf("init resize wake: %w", err)
	}
	defer rw.Close()
	resizeSignals := make(chan os.Signal, 1)
	signal.Notify(resizeSignals, syscall.SIGWINCH)
	stopResize := make(chan struct{})
	go func() {
		for {
			select {
			case <-stopResize:
				return
			case <-resizeSignals:
				rw.Signal()
			}
		}
	}()
	// Teardown order: stop signal delivery, unblock the goroutine, then (via
	// the earlier defer, which runs last) close the pipe.
	defer func() {
		signal.Stop(resizeSignals)
		close(stopResize)
	}()

	decoder := newInputDecoder()
	state := newTUIState()
	screen := newScreenRenderer(os.Stdout)

	// Remember the size this terminal runs at, so a detached tmux session created
	// later by something *without* a terminal — the headless server's spawn,
	// migrate and resume handlers — has a better guess than tmux's 80x24 default.
	// Offered every frame; the recorder debounces and drops non-positive values.
	sizeRecorder := newTUISizeRecorder()

	// inspectorHub polls the previewed session while the inspector screen is
	// open; nil on the session list. Shut down on exit if still open.
	var inspectorHub *InspectorHub
	// resizeSeq runs pin/shrink/revert off this loop so a slow remote host
	// cannot stall entering or leaving preview. Attach and the quit-path
	// defer still wait so revert lands before a real attach or process exit.
	var resizeSeq inspectorResizeSeq
	// ticketSummarySec fetches the DR-XXXX summary for the inspected session, the
	// same cache-backed fetch the 'i' info dialog runs; nil when the open session
	// carries no ticket id (and on the session list). Its result is drawn above
	// the inspector body only once it has landed — nothing is reserved for it
	// while it is still in flight.
	var ticketSummarySec *asyncSection

	// resizeInspected fires a best-effort tmux resize (or, with revert=true,
	// an un-pin) for sess, dispatching local vs. remote exactly like
	// sendKeysToInspected below. Errors are never surfaced: this is a display
	// enhancement, not something that can block entering or leaving preview —
	// preview content renders via capture-pane regardless of the pane's
	// current size (see docs/superpowers/specs/
	// 2026-08-03-preview-resize-design.md).
	//
	// A **revert** whose fresh resolve fails falls back to sess.Tmux, the pane
	// address the snapshot was built with. Without it, a session that exits
	// while it is being previewed takes its resolveLivePIDLocal entry with it,
	// the revert silently returns, and a hand-managed tmux window that outlives
	// the claude process stays pinned to window-size=manual forever — the one
	// failure mode this whole feature exists to avoid. A stale address here can
	// only un-pin a window that is already gone or has been reused, which is
	// why the same fallback would be wrong for send-keys (it types text) and is
	// deliberately not taken on the **entry** resize: a wrong pane resized is a
	// fresh pin on a stranger's window, and there is no stuck state for an
	// entry resize to recover in the first place.
	resizeInspected := func(sess Session, cols, rows int, revert bool) {
		if sess.Host == "" {
			live, err := resolveLivePIDLocal(sess.PID, sess.SessionID)
			if err != nil {
				if revert {
					_ = revertTmuxTarget(sess)
				}
				return
			}
			_ = resizeSession(live, cols, rows, revert)
			return
		}
		_, _ = resizeRemote(sess.Host, sess.PID, sess.SessionID, cols, rows, revert)
	}

	// shrinkInspectorPaneToContent follows the entry oversize resize
	// (inspectorPaneRowMultiplier) with a measure-and-shrink pass: on a
	// terminal much taller than the previewed session's actual content, an
	// unconditional 4x pane leaves a block of blank space below the fold. It
	// waits inspectorPaneSettleDelay for the live app to redraw at the new
	// size, captures the pane exactly like the inspector hub itself does
	// (defaultInspectorFetch — local LoadPreview or remote fetchRemotePreview,
	// whichever sess.Host selects), and, when capInspectorPaneRows finds real
	// content shorter than `big`, issues a second resize down to it. A failed
	// or too-early probe just leaves the pane at its full oversized height —
	// best-effort, same as every other resize call here.
	shrinkInspectorPaneToContent := func(sess Session, cols, big, floor int, gen uint64) {
		time.Sleep(inspectorPaneSettleDelay)
		if !resizeSeq.current(gen) {
			return
		}
		res, err := defaultInspectorFetch(sessionSelectionTarget(sess), PreviewLimits{MaxLines: big, MaxBytes: 512 << 10})
		if err != nil {
			return
		}
		if !resizeSeq.current(gen) {
			return
		}
		if rows, ok := capInspectorPaneRows(res.Content, big, floor); ok {
			resizeInspected(sess, cols, rows, false)
		}
	}

	defer func() {
		// Drop any in-flight pin/shrink, join queued work, then revert if
		// the inspector is still open (quit skipped closeInspector). A hard
		// process kill (SIGKILL) still bypasses this — accepted, see the
		// design spec's known limitations.
		resizeSeq.begin()
		resizeSeq.wait()
		if inspectorHub != nil {
			resizeInspected(state.inspector.snapshot.Session, 0, 0, true)
			inspectorHub.Shutdown()
		}
		ticketSummarySec.close() // nil-safe
	}()

	// toast is a transient one-liner (the sort mode after pressing 's') pinned
	// to the terminal's bottom row until toastUntil; the main loop caps its
	// wait at the deadline so the line vanishes on time.
	var toast string
	var toastUntil time.Time
	if migrationNotice != "" {
		// The legacy stores were just merged. Held far longer than an action
		// toast: it is said exactly once on this machine, ever, and it asks the
		// user to go re-set the groups the merge could not carry over.
		toast = migrationNotice
		toastUntil = time.Now().Add(20 * time.Second)
	}

	// prefetchTicketSummaries warms ticketCache for every DR-XXXX id visible
	// in the current local+remote rows, so openInspector's own fetch below
	// almost always hits a warm cache instead of starting a fresh cu+claude
	// round trip the moment the user opens preview. All the dedup/freshness/
	// concurrency-cap bookkeeping lives in prefetchTicketSummary
	// (info_ticket.go) — this just enumerates what's currently visible.
	prefetchTicketSummaries := func() {
		seen := make(map[string]bool)
		prefetch := func(s Session) {
			if id := detectTicketID(s.CWD, s.Name, s.WorktreeName); id != "" && !seen[id] {
				seen[id] = true
				prefetchTicketSummary(id)
			}
		}
		for _, s := range local {
			prefetch(s)
		}
		for _, r := range remotes {
			for _, s := range r.Sessions {
				prefetch(s)
			}
		}
	}

	// settleRows sorts the latest local and remote snapshots, then reconciles
	// selection. It chases a pending post-spawn landing until its tmux pane
	// appears, otherwise falling back if a vanished selected row needs replacing.
	// neighborFallback controls that fallback's shape: true passes the previous
	// target list through so a row that vanished because the underlying data
	// changed (a kill landing, a toggle moving it out of the current filter)
	// lands on its nearest surviving neighbor rather than snapping to the top.
	// false passes nil, keeping the original snap-to-first behavior — used by
	// the view-filter call sites (text filter typing, group digit filter,
	// hide-disabled toggle) where the user is deliberately narrowing what's
	// shown, not losing a row to a background event; a "neighbor" computed
	// against yesterday's filtered view has no relation to today's.
	settleRows := func(neighborFallback bool) {
		// Overlay this host's shared flags onto local sessions before sorting —
		// the sort orders disabled rows last. Remote sessions already carry
		// authoritative flags from the wire (each remote host's own FlagsStore,
		// applied server-side in GET /sessions), so no client-side overlay is
		// needed for them; the badge map below is then built from the rows
		// themselves, whichever host each one's flags came from.
		flagsStore.Overlay(local)
		SortSessions(local, sortMode, groupSortOn)
		// Snapshot() returns the hub's shared slices; sort remotes on copies so
		// we never race the hub goroutine that owns them.
		snap := hub.Snapshot()
		remotes = sortRemotes(snap, sortMode, groupSortOn)
		// The account fields ride their own poll now, not /sessions, so overlay
		// them here — before anything reads `remotes`, whether that is the header's
		// rate-limit bars, a host heading's account label, or the Ctrl+W picker.
		remotes = overlayRemoteUsage(remotes, remoteUsageHub.Snapshot())
		remotes = overlayRemoteCachedUsage(remotes, remoteUsageHub.CachedSnapshot())
		// Badges and the group filter read one map keyed by session id, built
		// from the rows now that every row carries its own host's assignment.
		// Keeping long-lived entries alive under plain viewing is the store's
		// job, handled by Overlay's opportunistic hourly touch — here for local
		// rows, and on each remote host for its own.
		groups = groupsOfRows(local, remotes)
		// Targets mirror exactly what the frame renders: filtered by the active
		// group and text query so a filtered-out selection falls back via
		// validateTargetSel.
		gv := groupView{groups: groups, filter: groupFilterState, query: textFilter.effectiveQuery(), hideDisabled: hideDisabled, groupSort: groupSortOn}
		prevTargets := targets
		targets = buildSelectionTargets(
			filterSessionRows(local, gv),
			filterRemoteResults(remotes, gv),
		)
		if !neighborFallback {
			prevTargets = nil
		}
		state.settleSelection(prevTargets, targets)
		prefetchTicketSummaries()
	}

	// refresh asks the local hub for a fresh collect and settles the rows we
	// already have. It never collects on this loop: the new local rows land on
	// a wakeLocal, which settles again (with neighbor fallback, so a killed
	// row's selection lands on its neighbor then). Settling now still shows a
	// flag write (group, disable) at once, since settleRows overlays the
	// in-memory flagsStore, and picks up a new sort mode. When kickRemote is
	// true the remote hub is also asked to refetch ASAP (after actions).
	refresh := func(kickRemote bool) {
		localHub.Refresh()
		if kickRemote {
			hub.Refresh()
		}
		settleRows(true)
	}

	// markInspectorEndedIfGone flags the inspector as ended when the session it
	// is watching has dropped out of the freshly-refreshed target list, so the
	// view stops reading as live even before the hub's own next poll notices.
	// The render overlay keeps the last content on screen.
	markInspectorEndedIfGone := func() {
		if inspectorHub == nil {
			return
		}
		if findSelectionTarget(targets, state.inspector.targetID) == nil {
			state.inspectorTargetGone = true
		}
	}

	// applyLocal takes the local hub's latest snapshot (a copy this loop owns)
	// and settles, used when wakeLocal fires.
	applyLocal := func() {
		local = dropKilledLocal(localHub.Snapshot(), true)
		settleRows(true)
		markInspectorEndedIfGone()
	}

	// render paints the active screen. On the session list it builds the table
	// frame, keeps the selected row visible, reserves the bottom row for a footer
	// or active toast, and crops to the terminal viewport (recording hit regions
	// for mouse routing). On the inspector it applies the latest hub snapshot,
	// sizes the viewport, and lets RenderInspector draw + report its controls.
	//
	// Wrap is disabled (?7l): clipLine/cropTableFrame cut each line to the
	// terminal width so an overflowing line can't smear the last column.
	// Marquee animation stays disabled (step 0).
	render := func() {
		cols, rows, err := term.GetSize(fd)
		if err != nil {
			cols, rows = 0, 0
		}
		sizeRecorder.record(cols, rows)

		if state.mode == screenInspector {
			if inspectorHub != nil {
				state.inspector.applySnapshot(inspectorHub.Snapshot())
			}
			if state.inspectorTargetGone {
				// Overlay a terminal "ended" verdict that survives snapshot
				// re-application; content (Lines) is untouched.
				state.inspector.snapshot.Ended = true
				state.inspector.snapshot.Loading = false
				state.inspector.snapshot.Stale = false
			}
			// One derivation feeds both the viewport size and the drawn block —
			// two would be free to drift, and the body arithmetic is what keeps
			// scrolling and the footer row in agreement.
			summaryLines, summaryTrimmed := inspectorTicketSummaryLines(ticketSummarySec.snapshot(), cols, state.inspector.summaryExpanded)
			summaryLines = inspectorSummaryFit(summaryLines, rows)
			extra := inspectorSummaryExtraRows(summaryLines)
			state.inspector.composeView = nil
			if state.inspector.composing {
				// Laid out here, through the pointer, so the editor keeps
				// the width Up/Down wrap at and its scroll.
				state.inspector.composeView = inspectorComposeLines(&state.inspector.compose, cols, rows, extra)
				extra += inspectorComposeExtraRows(true, state.inspector.composeView)
			}
			state.inspector.resize(rows - inspectorChromeRows - extra)
			var buf strings.Builder
			state.hits = RenderInspector(&buf, state.inspector, summaryLines, summaryTrimmed, cols, rows)
			_ = screen.Draw(buf.String(), cols, rows)
			return
		}

		var localProvider claudeProviderInfo
		if p := claudeProviderHub.Snapshot(); p != nil {
			localProvider = *p
		}
		frame := BuildTableFrame(viewMode, LocalHost{
			Name:      localName,
			Sessions:  local,
			HostUsage: hostUsageHub.Snapshot(),
		}, remotes, state.sel, &LocalUsage{
			Claude:                usageHub.Snapshot(),
			Codex:                 codexUsageHub.Snapshot(),
			Grok:                  grokUsageHub.Snapshot(),
			KnownAccounts:         derefKnownAccounts(knownAccountsHub.Snapshot()),
			KnownGrokAccounts:     derefKnownGrokAccounts(knownGrokAccountsHub.Snapshot()),
			Vertex:                localVertex.get(time.Now()),
			ClaudeProvider:        localProvider.Provider,
			ClaudeProviderProject: localProvider.Project,
		}, cols, 0, sortMode, groupView{groups: groups, filter: groupFilterState, query: textFilter.effectiveQuery(), hideDisabled: hideDisabled, groupSort: groupSortOn, fleetBadge: fleetBadgeText(fleetBadgeHub.Snapshot())})
		toastActive := rows > 0 && time.Now().Before(toastUntil)
		viewRows := rows
		if rows > 0 {
			viewRows--
		}
		if viewRows < 0 {
			viewRows = 0
		}
		// Free-scroll model: wheel moves listOffset and the selection may leave
		// the viewport; resolveListOffset only re-anchors the view to the
		// selection when a selection change requested it, otherwise it just
		// clamps the current offset.
		state.resolveListOffset(frame, viewRows)

		var out string
		if cols <= 0 {
			// Unknown width: cropTableFrame has no cols<=0 guard, so render
			// uncropped like clipLines does for an unknown terminal size.
			state.hits = nil
			out = strings.Join(frame.lines, "\n")
		} else {
			visible := cropTableFrame(frame, state.listOffset, viewRows, cols)
			state.hits = visible.hits
			out = visible.text
		}
		if rows > 0 {
			// While '/'-input mode is active, the edit prompt replaces the footer
			// hint (and any toast) so the user sees the query they're typing.
			bottom := sessionBottomRow(toast, toastActive, mouseMode.selectHint())
			if textFilter.editing {
				bottom = textFilterPrompt(textFilter.buffer, cols)
			}
			out = withBottomRow(out, rows, bottom)
		}
		_ = screen.Draw(out, cols, rows)
	}

	// Modal screens only listen for resize wakes. Remote and inspector wakes
	// remain owned by the main loop so background data never changes a modal.
	modalWakes := []wakeFD{{fd: rw.FD(), kind: wakeResize}}
	// pauseHubs/resumeHubs are every poller but the FLEET badge. The F view
	// keeps the badge paused for its whole life, so an attach from inside it
	// must not resume the badge when the attach returns.
	pauseHubs := func() {
		hub.Pause()
		localHub.Pause()
		usageHub.Pause()
		codexUsageHub.Pause()
		grokUsageHub.Pause()
		knownAccountsHub.Pause()
		knownGrokAccountsHub.Pause()
		claudeProviderHub.Pause()
		remoteUsageHub.Pause()
		hostUsageHub.Pause()
	}
	resumeHubs := func() {
		hub.Resume()
		localHub.Resume()
		usageHub.Resume()
		codexUsageHub.Resume()
		grokUsageHub.Resume()
		knownAccountsHub.Resume()
		knownGrokAccountsHub.Resume()
		claudeProviderHub.Resume()
		remoteUsageHub.Resume()
		hostUsageHub.Resume()
	}
	makeCtx := func() *actCtx {
		return &actCtx{
			fd:         fd,
			oldState:   oldState,
			targets:    targets,
			sel:        state.sel,
			modalWakes: modalWakes,
			flags:      flagsStore,
			// One fresh discovery and a short POST, run inside the Ctrl+W
			// action after a switch landed; never on the render path.
			notifyFleet: fleetAccountEventVia(fleetSrc),
			// Straight from the pollers' latest snapshots (and, for a remote row,
			// the last /sessions poll this loop already has in `remotes`), so
			// Ctrl+W opens instantly and never fetches.
			accounts: func(host string) accountSnapshot {
				if host == "" {
					known := knownAccountsHub.Snapshot()
					return accountSnapshot{
						Usage:      usageHub.Snapshot(),
						Known:      derefKnownAccounts(known),
						ActiveName: activeSnapshotNameOf(known),
					}
				}
				for _, r := range remotes {
					if r.Name == host {
						return accountSnapshotOf(r)
					}
				}
				return accountSnapshot{}
			},
			pause: func() {
				pauseHubs()
				fleetBadgeHub.Pause()
			},
			resume: func() {
				resumeHubs()
				fleetBadgeHub.Resume()
			},
			// killInFlight reports whether a background kill is already
			// running for this PID, so actKill can refuse a second Ctrl+X on
			// the same row instead of starting a duplicate job — the row
			// stays in the list until the first job lands, so without this a
			// second confirm can race a still-live localReattest and then
			// re-attempt worktree removal, spuriously popping the resurrect
			// prompt over a worktree the first job already cleaned up.
			killInFlight: func(host string, pid int) bool {
				if host == "" {
					for k := range killedLocal {
						if k.pid == pid {
							return true
						}
					}
				}
				for _, j := range killJobs {
					if j.session.Host != host || j.session.PID != pid {
						continue
					}
					if _, done := j.snapshot(); !done {
						return true
					}
				}
				return false
			},
		}
	}

	// finishDoneKillJobs drains any killJobs that have completed, applies
	// their result (a toast, or — on a dirty worktree — the interactive
	// resurrect prompt via finishKillJob) and reports whether the session
	// list needs a refresh.
	finishDoneKillJobs := func() bool {
		remaining, done := partitionKillJobs(killJobs)
		killJobs = remaining
		if len(done) == 0 {
			return false
		}
		// finishKillJob may switch to cooked mode (the resurrect prompt) and
		// print over rows screenRenderer still thinks are the last painted
		// frame; invalidate so the next render() repaints in full instead of
		// diffing against a now-stale model.
		screen.Invalidate()
		for _, res := range done {
			if res.err == nil && res.session.Host == "" {
				killedLocal[killedKey{pid: res.session.PID, sessionID: res.session.SessionID}] = true
			}
			if msg := finishKillJob(makeCtx(), res); msg != "" {
				toast = msg
				toastUntil = time.Now().Add(4 * time.Second)
			}
		}
		local = dropKilledLocal(local, false)
		return true
	}

	// registerKillJob tracks a job actKill just started, and shows a sticky
	// "killing…" toast in its place — it self-heals from finishDoneKillJobs'
	// own toast the moment the job lands, so 60s is just a safety cap for a
	// job that never wakes the loop (e.g. its pipe failed to create).
	registerKillJob := func(ctx *actCtx) {
		if ctx.killJob == nil {
			return
		}
		killJobs = append(killJobs, ctx.killJob)
		label, _ := ctx.killJob.session.DisplayName()
		toast = "killing " + label + "…"
		toastUntil = time.Now().Add(60 * time.Second)
	}

	// openInspector enters the fullscreen inspector for the selected session.
	// Empty-host placeholder rows have no session and are ignored. The hub is
	// built from a private copy of the target so a later list refresh can't
	// mutate what it polls.
	openInspector := func() {
		target := findSelectionTarget(targets, state.sel)
		if target == nil || target.session == nil {
			return
		}
		sess := *target.session
		tcopy := selectionTarget{id: target.id, host: target.host, session: &sess}
		ih, err := NewInspectorHub(tcopy, interval)
		if err != nil {
			return
		}
		inspectorHub = ih
		// Start the ticket fetch only once the hub is up: a failed NewInspectorHub
		// returns above with no inspector open and no closeInspector to reap it.
		// closeInspector always runs before the list can reopen, so there is
		// nothing live here — close anyway rather than rely on that invariant.
		// This is usually a cache hit, not a fresh fetch: prefetchTicketSummaries
		// (settleRows, above) already warms ticketCache for every visible
		// DR-XXXX id while the session sits on the list, so by the time the
		// user opens preview startAsyncSection's fetch typically just reads
		// back what's already there instead of starting a new cu+claude round
		// trip.
		ticketSummarySec.close() // nil-safe
		ticketSummarySec = nil
		if ticketID := detectTicketID(sess.CWD, sess.Name, sess.WorktreeName); ticketID != "" {
			ticketSummarySec = startAsyncSection("ticket", func(ctx context.Context) (PreviewResult, error) {
				return fetchTicketSummaryCached(ctx, ticketID)
			})
		}
		state.mode = screenInspector
		state.inspector = newInspectorViewState(target.id)
		state.inspectorTargetGone = false
		screen.Invalidate()
		render()
		if cols, rows, err := term.GetSize(fd); err == nil && cols > 0 {
			// Best-effort only: the ticket-summary block usually hasn't loaded
			// yet at this point — prefetchTicketSummaries (settleRows, above)
			// warms ticketCache while the session is still on the list, but a
			// ticket that only just became visible, or whose prefetch is still
			// queued behind ticketPrefetchConcurrency, still lands here cold —
			// so this can still slightly under-reserve rows on first open, the
			// accepted one-shot tradeoff documented in the design spec.
			// Queued, not run on this loop: a slow remote resize used to stall
			// both entering preview and the left-key leave that followed it.
			// resizeSeq keeps pin-then-revert in order, and closeInspector's
			// begin() drops a pin that has not started yet.
			if innerRows := rows - inspectorChromeRows; innerRows > 0 {
				big := innerRows * inspectorPaneRowMultiplier
				gen := resizeSeq.begin()
				ih := inspectorHub
				resizeSeq.run(func() {
					if !resizeSeq.current(gen) {
						return
					}
					resizeInspected(sess, cols, big, false)
					if !resizeSeq.current(gen) {
						return
					}
					shrinkInspectorPaneToContent(sess, cols, big, innerRows, gen)
					if resizeSeq.current(gen) && ih != nil {
						ih.Refresh()
					}
				})
			}
		}
	}

	// closeInspector tears the hub down (which closes its wake fd — so nil the
	// reference before the next pollEvents rebuilds the wakes slice), resets the
	// inspector state, and returns to a freshly-refreshed session list.
	closeInspector := func() {
		resizeSeq.begin()
		if inspectorHub != nil {
			sess := state.inspector.snapshot.Session
			resizeSeq.run(func() {
				resizeInspected(sess, 0, 0, true)
			})
			inspectorHub.Shutdown()
			inspectorHub = nil
		}
		ticketSummarySec.close() // nil-safe; same reason the hub reference is dropped
		ticketSummarySec = nil
		state.mode = screenSessions
		state.inspector = inspectorViewState{}
		state.inspectorTargetGone = false
		refresh(false)
		screen.Invalidate()
		render()
	}

	// sendKeysToInspected sends text into the currently-inspected session's
	// tmux pane, dispatching local vs. remote exactly like every other action
	// in this loop (target.Host != ""). Local goes through a fresh
	// resolveLivePIDLocal (send_keys.go) so the pane address is current, not
	// whatever this Session snapshot last polled; remote goes through the
	// authed POST /sessions/{pid}/send-keys endpoint (server.go).
	sendKeysToInspected := func(sess Session, text string) (bool, string) {
		if sess.Host == "" {
			live, err := resolveLivePIDLocal(sess.PID, sess.SessionID)
			if err != nil {
				return false, err.Error()
			}
			if err := sendKeys(live, text); err != nil {
				return false, err.Error()
			}
			return true, ""
		}
		r, err := sendKeysRemote(sess.Host, sess.PID, sess.SessionID, text)
		if err != nil {
			return false, err.Error()
		}
		if !r.OK {
			return false, r.Error
		}
		return true, ""
	}

	// The one synchronous collect: the first frame shows this host's rows
	// rather than an empty list. Every later collect runs on localHub. If it
	// failed, kick the hub so the rows arrive without waiting a full interval.
	if sessions, err := collectClientLocal(); err == nil {
		local = sessions
	} else {
		localHub.Refresh()
	}
	localHub.Start()
	settleRows(true)
	render()

	// Wall-clock fallback tick. Both hubs tick on their own and every landing
	// (wakeLocal, wakeRemote) settles, repaints and pushes nextTick out, so
	// this fires only when neither has landed for a whole interval (e.g. the
	// local collect keeps failing): it re-settles what we have (the remote
	// account overlay has no wake of its own) and repaints the ages. It
	// collects nothing and kicks no hub, so there is one collect per interval.
	nextTick := time.Now().Add(interval)
	tick := func() {
		settleRows(true)
		render()
		nextTick = time.Now().Add(interval)
	}

	for {
		timeout := time.Until(nextTick)
		// While a toast (session-list screen) or a compose-send status
		// (inspector screen) is showing, wake at its deadline so the message
		// clears on time. toastTick marks a wait capped for that reason: its
		// expiry repaints only, leaving the wall-clock cadence untouched.
		statusUntil := toastUntil
		if state.mode == screenInspector {
			statusUntil = state.inspector.composeStatusUntil
		}
		toastTick := false
		if until := time.Until(statusUntil); until > 0 && until < timeout {
			timeout = until
			toastTick = true
		}
		if timeout <= 0 {
			tick()
			continue
		}

		// Rebuild the wakes slice each iteration: the inspector hub comes and
		// goes, and its fd must never be polled after Shutdown closed it.
		wakes := []wakeFD{
			{fd: hub.WakeFD(), kind: wakeRemote},
			{fd: localHub.WakeFD(), kind: wakeLocal},
			{fd: rw.FD(), kind: wakeResize},
		}
		if inspectorHub != nil {
			wakes = append(wakes, wakeFD{fd: inspectorHub.WakeFD(), kind: wakeInspector})
		}
		// No nil guard: pane() and wake() are both nil-receiver-safe and wake()
		// reports fd -1 when there is nothing to wait on, which pollEvents skips.
		wakes = append(wakes, ticketSummarySec.pane().wake())
		for _, job := range killJobs {
			wakes = append(wakes, job.wake())
		}
		events, woke := pollEvents(decoder, timeout, wakes)

		// Checked unconditionally rather than gated on woke&wakeKill: a job
		// whose wake pipe failed to create never sets that bit (see
		// startKillJob), and finishDoneKillJobs is a cheap no-op when
		// killJobs is empty. Applying a finished job may run the interactive
		// resurrect prompt (finishKillJob), which owns the raw/cooked handoff
		// itself; either way the list needs a refresh to drop the now-dead
		// session.
		if finishDoneKillJobs() {
			refresh(true)
		}

		if len(events) == 0 {
			switch {
			case woke == wakeNone:
				// Timed out. A toast deadline that expired before the wall
				// clock repaints only (render drops the expired toast);
				// otherwise the wall-clock tick fired.
				if toastTick && time.Now().Before(nextTick) {
					render()
					continue
				}
				tick()
			case woke&(wakeLocal|wakeRemote) != 0:
				// Local and/or remote data landed: settle the list from the
				// latest snapshots and re-render. No collect here: a remote
				// landing used to re-collect locals on this loop each time.
				// This also resets the wall clock so the hubs' tickers and
				// this loop don't double-render every cycle and drift.
				if woke&wakeLocal != 0 {
					applyLocal()
				} else {
					settleRows(true)
					markInspectorEndedIfGone()
				}
				render()
				nextTick = time.Now().Add(interval)
			default:
				// Resize, inspector update and/or a landed ticket summary
				// (wakePreview) only: redraw at the current size (render re-reads
				// it) without disturbing the wall clock.
				render()
			}
			continue
		}

		if woke&(wakeLocal|wakeRemote) != 0 {
			// Stdin and a data landing fired together: settle first so key
			// handlers see the latest snapshot (e.g. nav uses the fresh list).
			// The keys' own render below repaints it.
			if woke&wakeLocal != 0 {
				applyLocal()
			} else {
				settleRows(true)
				markInspectorEndedIfGone()
			}
		}
		inBatch := fleetKeyBatch(events)
		for _, ev := range events {
			if state.mode == screenInspector {
				quit, absorb := handleInspectorEvent(ev, inBatch, state, &inspectorHub, closeInspector, render, func() {
					// Revert must land before the real attach, or the window
					// stays pinned at the previewer's size for the whole
					// interactive session (see preview-resize design spec).
					resizeSeq.wait()
					screen.Invalidate()
					actAttach(makeCtx())
					refresh(true)
				}, func() {
					screen.Invalidate()
					ctx := makeCtx()
					actKill(ctx)
					registerKillJob(ctx)
					refresh(true)
				}, sendKeysToInspected)
				if quit {
					return nil
				}
				if absorb {
					// A batch's trailing bytes after the key that just
					// cancelled (or submitted) compose mode belong to the
					// compose box, not this screen's hotkeys — drop them
					// rather than let e.g. a trailing Ctrl+X fall through
					// to kill. See handleInspectorEvent's doc comment.
					break
				}
				continue
			}
			if ev.kind == eventMouse {
				switch state.handleListMouse(ev.mouse, time.Now()) {
				case commandOpenInspector:
					// Any pending 'h' arm dies here: the inspector consumes keys of
					// its own, and a stale arm would flip the next digit into hide mode.
					pendingHide = false
					openInspector()
				case commandRender:
					render()
				}
				continue
			}
			k := ev.key
			// Free-text filter ('/') runs through a pure transition ahead of every
			// other key handler: while input mode is active it captures all keys
			// (hotkeys suspended); otherwise only '/' is consumed, entering input
			// mode preloaded with the committed query. Any consumed key re-filters
			// and re-renders. Entering input mode also cancels a pending 'h' arm so a
			// stale arm can't leak into the next digit.
			if next, consumed := textFilterTransition(textFilter, k); consumed {
				if next.editing && !textFilter.editing {
					pendingHide = false
				}
				textFilter = next
				settleRows(false)
				state.requestSelectionAnchor()
				render()
				continue
			}
			// Select mode (mouse_mode.go): v toggles mouse reporting so a drag
			// selects text; Esc ends it. Like '/', it cancels a pending 'h' arm.
			if mouseMode.selectKey(os.Stdout, k) {
				pendingHide = false
				render()
				continue
			}
			if sessionKeyCommand(k) == commandOpenInspector {
				pendingHide = false
				openInspector()
				continue
			}
			// Group view filter (digits, the 'h' arm, and armed hide toggles) runs
			// through a pure transition so the state machine stays table-testable. A
			// consumed key updates the filter and never falls through; a non-filter
			// key reports consumed=false with the arm cleared, so it drops into the
			// normal switch below (which is how kill/quit still fire while armed).
			if nextFilter, nextArmed, consumed := groupFilterTransition(groupFilterState, pendingHide, k); consumed {
				pendingHide = nextArmed
				if nextFilter != groupFilterState {
					groupFilterState = nextFilter
					settleRows(false)
					state.requestSelectionAnchor()
					render()
				}
				continue
			} else {
				pendingHide = nextArmed
			}
			switch k {
			case "q", "Q", "\x03", "\x04":
				return nil
			case KeyEnter:
				resizeSeq.wait()
				screen.Invalidate()
				actAttach(makeCtx())
				refresh(true)
				render()
			case KeyUp:
				state.navigate(targets, -1)
				render()
			case KeyDown:
				state.navigate(targets, 1)
				render()
			case KeyPageUp:
				state.page(targets, -1)
				render()
			case KeyPageDown:
				state.page(targets, 1)
				render()
			case KeyHome, "g":
				if len(targets) > 0 {
					state.selectID(targets[0].id)
				}
				render()
			case KeyEnd, "G":
				if len(targets) > 0 {
					state.selectID(targets[len(targets)-1].id)
				}
				render()
			case KeyEsc:
				// Esc clears a committed '/' filter; with none it does nothing
				// (select mode took its Esc above).
				if next, changed := textFilterClear(textFilter); changed {
					textFilter = next
					settleRows(false)
					state.requestSelectionAnchor()
					render()
				}
			case "\t":
				state.selectID(firstIdleTarget(targets))
				render()
			case "\x18": // Ctrl+X
				screen.Invalidate()
				ctx := makeCtx()
				actKill(ctx)
				registerKillJob(ctx)
				refresh(true)
				render()
			case "i", "I":
				screen.Invalidate()
				actInfo(makeCtx())
				screen.Invalidate()
				render()
			case "a", "A":
				resizeSeq.wait()
				screen.Invalidate()
				actAttach(makeCtx())
				refresh(true)
				render()
			case "-", "+":
				screen.Invalidate()
				if actToggleDisabled(makeCtx()) {
					// The store write is authoritative; refresh(true) re-overlays
					// it onto local (via settleRows) and kicks an immediate remote
					// refetch so a remote toggle shows up promptly — the same
					// convention actKill/actAttach already follow, including the
					// same brief eventual-consistency window if a poll was already
					// in flight when the write landed.
					refresh(true)
					state.requestSelectionAnchor()
					render()
				}
			case "\x17": // Ctrl+W: switch the selected row's host to another account
				screen.Invalidate()
				out := actSwitchAccount(makeCtx())
				if out.Switched {
					// The local account pollers still describe the *previous*
					// account for up to two minutes; kick both so this machine's
					// header email and picker marker catch up with the toast.
					usageHub.Kick()
					knownAccountsHub.Kick()
					grokUsageHub.Kick()
					knownGrokAccountsHub.Kick()
					claudeProviderHub.Kick()
					// A remote switch needs no kick to be *correct* — every host
					// re-resolves which account is live on each /usage call, with no
					// cache to go stale — but refresh anyway so the picker's and
					// header's remote labels catch up immediately instead of lagging
					// a tick behind.
					remoteUsageHub.Refresh()
					refresh(true)
				}
				if out.Toast != "" {
					// A switch warning or FLEET not told is amber and stays
					// twice as long; a failure has already shown its panel.
					toast, toastUntil = out.Toast, time.Now().Add(4*time.Second)
					if out.Warn {
						toast, toastUntil = colorize(fleetSGRAmber, out.Toast), time.Now().Add(8*time.Second)
					}
				}
				render()
			case "d", "D":
				hideDisabled = !hideDisabled
				settleRows(false)
				state.requestSelectionAnchor()
				render()
			case "!", "@", "#", "$", "%", "^", "&", "*", "(", ")":
				// Shift+0..9 assign the selected session's group (single membership;
				// same group again ungroups). Sessions with no SessionID are ignored.
				// The group is written on the host that owns the session, so a
				// remote row goes over HTTP — hence the same refresh(true) kick
				// the disable toggle uses, rather than a bare settleRows().
				if group := shiftDigitGroup(k); group != 0 {
					screen.Invalidate()
					if actSetGroup(makeCtx(), group) {
						refresh(true)
						state.requestSelectionAnchor()
						render()
					}
				}
			case "n", "N":
				screen.Invalidate()
				ctx := makeCtx()
				actNew(ctx)
				// Record the spawned session's landing target before refreshing so
				// settleSelection can chase it across refreshes: new local metadata
				// lags and the first remote snapshot is stale, so a one-shot lookup
				// here would miss. Only a real spawn (non-empty tmux) sets pending;
				// a cancelled or failed new-session leaves any prior intent intact.
				if ctx.spawnedTmux != "" {
					state.pending = &pendingSpawn{host: ctx.spawnedHost, tmux: ctx.spawnedTmux}
				}
				if ctx.spawnedBackground {
					toast = ctx.spawnedToast()
					toastUntil = time.Now().Add(4 * time.Second)
				}
				refresh(true)
				render()
			case "m", "M":
				switch viewMode {
				case "1":
					viewMode = "3"
				case "3":
					viewMode = "2"
				default:
					viewMode = "1"
				}
				SaveViewMode(viewMode)
				render()
			case "s", "S":
				screen.Invalidate()
				if picked, gs, ok := pickSortMode(sortMode, groupSortOn, modalWakes); ok && (picked != sortMode || gs != groupSortOn) {
					sortMode = picked
					groupSortOn = gs
					SaveSortMode(sortMode)
					SaveGroupSort(groupSortOn)
					toast = "sort: " + sortDesc(sortMode)
					if groupSortOn {
						toast += " · group first"
					}
					toastUntil = time.Now().Add(4 * time.Second)
					refresh(false)
				}
				screen.Invalidate()
				render()
			case "f", "F":
				screen.Invalidate()
				// The badge's poll shares fleetLocal's lock with the view's
				// jobs; paused, it never holds that lock ahead of a send.
				fleetBadgeHub.Pause()
				runFleetView(fleetSrc, modalWakes, func(host string) *accountUsageLine {
					// The main screen's own readings, no call of its own. The
					// hubs keep polling while the view is open; `remotes` does
					// not move, so the hosts are read again here.
					var local AccountUsage
					if au := usageHub.Snapshot(); au != nil {
						local = *au
					}
					var provider claudeProviderInfo
					if p := claudeProviderHub.Snapshot(); p != nil {
						provider = *p
					}
					hosts := sortRemotes(hub.Snapshot(), sortMode, groupSortOn)
					hosts = overlayRemoteUsage(hosts, remoteUsageHub.Snapshot())
					hosts = overlayRemoteCachedUsage(hosts, remoteUsageHub.CachedSnapshot())
					return fleetHostUsageLine(host, provider, local, derefKnownAccounts(knownAccountsHub.Snapshot()), hosts, time.Now())
				}, func(srv *ServerConfig, tmux string) error {
					ctx := makeCtx()
					ctx.pause, ctx.resume = pauseHubs, resumeHubs
					return runFleetAttach(ctx, srv, tmux)
				})
				fleetBadgeHub.Resume()
				screen.Invalidate()
				render()
			case "r", "R":
				screen.Invalidate()
				ctx := makeCtx()
				actResume(ctx)
				// Chase the resumed session's tmux pane across refreshes, same as
				// the new-session landing (only a real spawn sets spawnedTmux).
				if ctx.spawnedTmux != "" {
					state.pending = &pendingSpawn{host: ctx.spawnedHost, tmux: ctx.spawnedTmux}
				}
				refresh(true)
				render()
			case "?":
				screen.Invalidate()
				helpDecoder := newInputDecoder()
				for {
					cols, rows, err := term.GetSize(fd)
					if err != nil {
						cols, rows = 0, 0
					}
					_ = screen.Draw(renderHelp(sortMode, groupSortOn), cols, rows)
					keys, _ := readModalEvents(helpDecoder, modalWakes)
					if len(keys) > 0 {
						break
					}
				}
				screen.Invalidate()
				render()
			}
		}
	}
}

// handleInspectorEvent dispatches one decoded event while the inspector screen
// is active. It returns quit=true when the app should exit (Ctrl-C/Ctrl-D
// outside compose mode; composing takes Ctrl-C as close-and-clear and
// ignores Ctrl-D, so neither quits with a draft open). inBatch is true when ev came
// in one read with other keys (a paste, fleetKeyBatch): an Enter there is a
// new line in the compose box and never submits, so a paste with newlines
// lands whole. absorbBatch is true exactly when this event ended compose
// mode (a successful submit or a cancel): the caller must then drop any
// remaining events already queued from the same input read (i.e. the rest
// of the current Feed()/decode batch — not necessarily the rest of a paste:
// a remote send can block on sendText for up to remoteRequest's ~30s
// timeout, and any key typed during that wait arrives in a later, separate
// read after compose mode has already ended, so it is NOT covered by this
// and dispatches as a normal hotkey instead of being discarded). A submit
// only comes from a read with one key, so this matters for a cancel: an Esc
// (or Ctrl-C) mid-batch must not let the batch's trailing bytes fall through
// to this screen's normal hotkeys (e.g. Ctrl+X triggering kill). Back commands close the
// inspector; refresh/follow touch the hub or viewport; scrolling keys and the
// wheel mutate the view and repaint. hubPtr is the loop's inspectorHub
// variable so a Refresh reaches the live hub. Enter attaches to the session
// (mirroring the session-list Enter binding) and closes the inspector — but
// only outside compose mode, where Enter instead submits the compose buffer.
// Ctrl+X opens the kill confirmation (mirroring the session-list Ctrl+X
// binding) and closes the inspector. 'i' and a click on the footer's Compose
// control both arm compose mode via state.armCompose(), which no-ops with a
// dim "no tmux pane" hint when the session has no pane to send into. sendText
// performs the actual send (local vs. remote is the caller's concern, not
// this function's) and is only ever invoked with a non-empty compose buffer.
func handleInspectorEvent(ev inputEvent, inBatch bool, state *tuiState, hubPtr **InspectorHub, closeInspector, render, attach, kill func(), sendText func(Session, string) (bool, string)) (quit, absorbBatch bool) {
	if ev.kind == eventMouse {
		switch state.handleInspectorMouse(ev.mouse) {
		case commandBack:
			closeInspector()
		case commandRefreshInspector:
			if *hubPtr != nil {
				(*hubPtr).Refresh()
			}
		case commandFollowInspector:
			state.inspector.followBottom()
			render()
		case commandComposeInspector:
			state.armCompose()
			render()
		case commandRender:
			render()
		}
		return false, false
	}

	if state.inspector.composing {
		if ev.key == "\x04" {
			// Ctrl-D quits everywhere else; here it would drop a draft.
			return false, false
		}
		submit, cancel := state.handleInspectorCompose(ev.key, inBatch)
		switch {
		case cancel:
			render()
			return false, true
		case submit:
			text := state.inspector.compose.Text()
			sess := state.inspector.snapshot.Session
			state.inspector.composeStatus = "sending…"
			render()
			ok, msg := sendText(sess, text)
			state.inspector.composeStatusUntil = time.Now().Add(4 * time.Second)
			if ok {
				state.setComposeDraft(false)
				state.inspector.composing = false
				state.inspector.compose.Clear()
				state.inspector.composeStatus = "sent"
			} else {
				state.inspector.composeStatus = msg
			}
			render()
			return false, !state.inspector.composing
		default:
			render()
			return false, false
		}
	}

	// Select mode (mouse_mode.go) takes v, and Esc while it is on, before
	// Esc's back binding: the first Esc turns the mouse back on.
	if mouseMode.selectKey(os.Stdout, ev.key) {
		render()
		return false, false
	}

	if ev.key == KeyEnter {
		closeInspector()
		attach()
		return false, false
	}

	if ev.key == "i" {
		state.armCompose()
		render()
		return false, false
	}

	switch inspectorKeyCommand(ev.key) {
	case commandQuit:
		return true, false
	case commandBack:
		closeInspector()
		return false, false
	}

	switch state.handleInspectorKey(ev.key) {
	case commandBack:
		closeInspector()
	case commandKillInspector:
		kill()
		closeInspector()
	case commandRefreshInspector:
		if *hubPtr != nil {
			(*hubPtr).Refresh()
		}
	case commandFollowInspector:
		state.inspector.followBottom()
		render()
	case commandRender:
		render()
	}
	return false, false
}

// sortRemotes returns a copy of the hub snapshot with each section's sessions
// sorted per mode. The snapshot's Session slices are shared with the hub
// goroutine, so the sort runs on fresh copies to avoid a data race.
// sortModeOrder is the row order of the 's' sort picker (sort_picker.go).
var sortModeOrder = []string{"dir", "status", "created", "created-asc", "updated", "updated-asc"}

// sortDesc is the human-readable label for a sort mode: the toast after a
// change, and every row of the sort picker — where its width also sizes the
// dialog box.
func sortDesc(mode string) string {
	switch mode {
	case "status":
		return "status (waiting → idle → busy)"
	case "created":
		return "created ▼ (newest first)"
	case "created-asc":
		return "created ▲ (oldest first)"
	case "updated":
		return "updated ▼ (recently active first)"
	case "updated-asc":
		return "updated ▲ (least recently active first)"
	default:
		return "dir ▲ (cwd a→z)"
	}
}

func sortRemotes(remotes []RemoteResult, mode string, groupSort bool) []RemoteResult {
	out := make([]RemoteResult, len(remotes))
	for i, r := range remotes {
		sorted := append([]Session(nil), r.Sessions...)
		SortSessions(sorted, mode, groupSort)
		r.Sessions = sorted
		out[i] = r
	}
	return out
}

// groupFilterMode selects how a groupFilter's mask is read: no filter, show
// only the masked groups, or hide the masked groups. filterNone must stay the
// zero value so a bare groupFilter{} (and groupView{}) means "show everything".
type groupFilterMode uint8

const (
	filterNone groupFilterMode = iota
	filterOnly
	filterHide
)

// groupFilter is the runtime-only view filter (never persisted). filterOnly
// makes a session visible iff its group's bit is set in mask (a single bit
// today; ungrouped rows are hidden). filterHide makes a session visible iff it
// is ungrouped or its bit is NOT set (ungrouped rows always survive). Bits
// 1..9 map to groups 1..9.
type groupFilter struct {
	mode groupFilterMode
	mask uint16
}

// groupMaskHas reports whether group's bit (1..9) is set in mask.
func groupMaskHas(mask uint16, group int) bool {
	if group < 1 || group > 9 {
		return false
	}
	return mask&(1<<uint(group)) != 0
}

// isDigit1to9 reports whether k is a single '1'..'9' keystroke.
func isDigit1to9(k string) bool {
	return len(k) == 1 && k[0] >= '1' && k[0] <= '9'
}

// groupFilterTransition computes the next filter state after key k, given the
// current filter and whether an 'h' arm is pending. consumed reports whether k
// was a filter binding; when false the caller cancels any arm (nextArmed is
// always false then) and processes k through the normal key switch. Keeping it
// a pure function makes the digit / hide / arm state machine table-testable.
//
// Bindings: 1..9 select only-mode for that single group (same digit again, or
// 0, clears; pressing while hide is active switches to only); h/H arms a
// pending state whose next 1..9 toggles that group's bit in hide mode (removing
// the last bit clears; switching from only starts a fresh mask). An armed
// non-digit cancels the arm and is reinterpreted unarmed, so 'h' re-arms and
// any other key falls through.
func groupFilterTransition(cur groupFilter, armed bool, k string) (next groupFilter, nextArmed, consumed bool) {
	if armed && isDigit1to9(k) {
		n := int(k[0] - '0')
		mask := uint16(0)
		if cur.mode == filterHide {
			mask = cur.mask
		}
		mask ^= 1 << uint(n)
		if mask == 0 {
			return groupFilter{}, false, true
		}
		return groupFilter{mode: filterHide, mask: mask}, false, true
	}
	// Not an armed digit: any pending arm is cancelled, then k is read as an
	// unarmed keystroke.
	if k == "0" {
		return groupFilter{}, false, true
	}
	if isDigit1to9(k) {
		n := int(k[0] - '0')
		bit := uint16(1) << uint(n)
		if cur.mode == filterOnly && cur.mask == bit {
			return groupFilter{}, false, true // same digit again clears
		}
		return groupFilter{mode: filterOnly, mask: bit}, false, true
	}
	if k == "h" || k == "H" {
		return cur, true, true // arm; the filter is unchanged until the next key
	}
	return cur, false, false
}

// shiftDigitGroup maps a US-layout Shift+1..9 keystroke to its group number
// (1..9), Shift+0 to groupPriority, or 0 for any other key.
func shiftDigitGroup(key string) int {
	const shifted = "!@#$%^&*("
	if len(key) != 1 {
		return 0
	}
	if key[0] == ')' {
		return groupPriority
	}
	if i := strings.IndexByte(shifted, key[0]); i >= 0 {
		return i + 1
	}
	return 0
}

// textFilterState is the runtime-only free-text filter driven by '/': a
// committed query that narrows the visible rows, plus a transient buffer holding
// the query being typed while input mode is active. Never persisted.
type textFilterState struct {
	editing   bool   // true while '/'-input mode is active
	buffer    string // the query being edited (meaningful only while editing)
	committed string // the active committed query ("" = no text filter)
}

// effectiveQuery is the query currently narrowing the rows: the live edit buffer
// while editing (so rows narrow incrementally as the user types), otherwise the
// committed query.
func (t textFilterState) effectiveQuery() string {
	if t.editing {
		return t.buffer
	}
	return t.committed
}

// textFilterTransition applies key k to the text-filter state and reports
// whether it was consumed. When not editing, only '/' is consumed: it enters
// input mode preloaded with the committed query for editing; every other key
// reports consumed=false so the caller runs its normal key handling. While
// editing, every key is consumed (all hotkeys are suspended) except Ctrl+C /
// Ctrl+D, which pass through so the hard-quit stays live: text input (ASCII
// printable, and multi-byte input appended as-is) extends the buffer, Backspace
// (DEL/BS) deletes the last rune, Ctrl+U clears the buffer, Enter commits it
// (an empty buffer clears the filter), and Esc cancels and clears the query.
// Any other key (a suspended hotkey or navigation key) is swallowed unchanged.
// Pure so the state machine is table-testable.
func textFilterTransition(cur textFilterState, k string) (next textFilterState, consumed bool) {
	if !cur.editing {
		if k == "/" {
			return textFilterState{editing: true, buffer: cur.committed, committed: cur.committed}, true
		}
		return cur, false
	}
	switch {
	case k == "\x03" || k == "\x04":
		// The universal hard-quit stays live mid-edit: report not-consumed so the
		// caller's normal key switch handles Ctrl+C / Ctrl+D.
		return cur, false
	case k == KeyEnter:
		return textFilterState{committed: cur.buffer}, true
	case k == KeyEsc:
		return textFilterState{}, true
	case k == "\x7f" || k == "\x08": // DEL / Backspace
		return textFilterState{editing: true, buffer: trimLastRune(cur.buffer), committed: cur.committed}, true
	case k == "\x15": // Ctrl+U clears the line
		return textFilterState{editing: true, buffer: "", committed: cur.committed}, true
	case isTextInput(k):
		return textFilterState{editing: true, buffer: cur.buffer + k, committed: cur.committed}, true
	default:
		return cur, true
	}
}

// textFilterClear is Esc on the session list outside '/'-input mode: it
// drops a committed query, and changed is false when there is none (Esc then
// does nothing).
func textFilterClear(cur textFilterState) (next textFilterState, changed bool) {
	if cur.editing || cur.committed == "" {
		return cur, false
	}
	return textFilterState{}, true
}

// isTextInput reports whether decoded key k is literal text to append to the
// filter buffer rather than a control or navigation key. Control bytes (< 0x20)
// and DEL (0x7f) are rejected, which also excludes the "\x00…" navigation
// sentinels (KeyUp, KeyEnter, KeyEsc, …); printable ASCII and multi-byte input
// (which the decoder emits as high bytes) pass.
func isTextInput(k string) bool {
	if k == "" {
		return false
	}
	b := k[0]
	return b >= 0x20 && b != 0x7f
}

// trimLastRune drops the final UTF-8 rune of s (a no-op on the empty string), so
// Backspace deletes a whole rune rather than a stray byte.
func trimLastRune(s string) string {
	if s == "" {
		return s
	}
	_, size := utf8.DecodeLastRuneInString(s)
	return s[:len(s)-size]
}

// textFilterPrompt is the bottom row shown while '/'-input mode is active: the
// query buffer after a leading '/', capped by a block cursor. It replaces the
// footer hint line so the user sees exactly what they are typing. A buffer too
// long for the terminal keeps its tail (where the cursor is), dropping leading
// runes, so typing never pushes the cursor off-screen.
func textFilterPrompt(buffer string, cols int) string {
	if cols > 2 { // leading '/' + cursor block
		if runes := []rune(buffer); len(runes) > cols-2 {
			buffer = string(runes[len(runes)-(cols-2):])
		}
	}
	return "/" + buffer + "▌"
}

// groupsOfRows collects the sessionID→group map the render path and the group
// filter read, from every session currently in view (local + all remotes).
// Each row's group is its owning host's: local rows were just overlaid from
// this host's FlagsStore, remote rows carry theirs from the wire. Blank IDs
// and ungrouped sessions are skipped, so the map's zero value keeps meaning
// "no badge".
func groupsOfRows(local []Session, remotes []RemoteResult) map[string]int {
	groups := make(map[string]int, len(local))
	add := func(s Session) {
		if s.SessionID != "" && s.Group != 0 {
			groups[s.SessionID] = s.Group
		}
	}
	for _, s := range local {
		add(s)
	}
	for _, r := range remotes {
		for _, s := range r.Sessions {
			add(s)
		}
	}
	return groups
}

func sessionFooter() string {
	return dim("-/+ disable/enable  ·  d hide disabled  ·  1-9 only  ·  h1-9 hide  ·  ⇧0-9 group  ·  / search  ·  v select  ·  ? help")
}

// sessionBottomRow is the toast, else the select-mode hint (selectHint, ""
// when select mode is off), else the key help.
func sessionBottomRow(toast string, toastActive bool, selectHint string) string {
	if toastActive {
		return bold(toast)
	}
	if selectHint != "" {
		return colorize(fleetSGRAmber, selectHint)
	}
	return sessionFooter()
}

// renderHelp builds help-screen content. RunTUI owns terminal positioning and
// sends this content through screenRenderer.
func renderHelp(sortMode string, groupSortOn bool) string {
	var b strings.Builder
	fmt.Fprintln(&b, bold("claude-sessions  ·  help"))
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "  "+bold("NAVIGATION"))
	fmt.Fprintln(&b, "    ↑ / ↓        move selection")
	fmt.Fprintln(&b, "    PgUp / PgDn  move selection a page")
	fmt.Fprintln(&b, "    Home / End   first / last row (also g / G)")
	fmt.Fprintln(&b, "    Tab          jump to topmost idle (or shell) session")
	fmt.Fprintln(&b, "    mouse click  select row · double-click opens")
	fmt.Fprintln(&b, "    mouse wheel  scroll list or inspector")
	fmt.Fprintln(&b, "    v            select mode: mouse off, so a drag selects text (v or Esc: mouse on)")
	fmt.Fprintln(&b, "    Option+drag  select text while the mouse is on (iTerm2)")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "  "+bold("ACTIONS")+"  (on selected row)")
	fmt.Fprintln(&b, "    n            new tmux session (↑/↓ cwd · ←/→ command · p prompt in background)")
	fmt.Fprintln(&b, "    r            resume a past session (searchable · local + remote)")
	fmt.Fprintln(&b, "    - / +        disable / enable session")
	fmt.Fprintln(&b, "    Shift-0..9   assign session to group ⓪..⑨ (⓪ = top priority · same group again ungroups)")
	fmt.Fprintln(&b, "    Ctrl-X       kill the session (tmux-aware)")
	fmt.Fprintln(&b, "    Enter / a    attach (or migrate to tmux first)")
	fmt.Fprintln(&b, "    → / p        open full-screen inspector")
	fmt.Fprintln(&b, "    i            show session info (ticket + conversation summary)")
	fmt.Fprintln(&b, "    Ctrl-W       switch that host's Claude account (⏎ applies · esc cancels)")
	fmt.Fprintln(&b, "    f / F        FLEET decision cards (1-9 pick · r FLEET's pick · o other · a attach")
	fmt.Fprintln(&b, "                 · i/→ session chat · f FLEET chat · k clarify · t raw text · s earlier sent · Esc back)")
	fmt.Fprintln(&b, "                 ? in the Fleet view lists all keys; links are Cmd+click")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "  "+bold("INSPECTOR"))
	fmt.Fprintln(&b, "    Home / End   oldest output / resume live follow (also g / G)")
	fmt.Fprintln(&b, "    PgUp / PgDn  scroll inspector by page (Space: page down)")
	fmt.Fprintln(&b, "    r            refresh now")
	fmt.Fprintln(&b, "    i            compose: type into the session (Esc keeps the draft · Ctrl-C clears)")
	fmt.Fprintln(&b, "    Enter        attach")
	fmt.Fprintln(&b, "    Ctrl-X       kill the session (tmux-aware)")
	fmt.Fprintln(&b, "    v            select mode (mouse off; v or Esc: mouse on)")
	fmt.Fprintln(&b, "    Esc / q / p / ←  return from inspector")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "  "+bold("VIEW"))
	fmt.Fprintln(&b, "    m            cycle mode (full → intermediate → minimal)  ·  persisted")
	fmt.Fprintln(&b, "    1..9         show only group (same digit or 0 shows all)")
	fmt.Fprintln(&b, "    h then 1..9  hide group(s) (repeat to add/remove · last one shows all)")
	fmt.Fprintln(&b, "    d            hide/show disabled sessions")
	fmt.Fprintln(&b, "    /            filter rows by text (type to narrow · Enter commits · Esc clears)")
	fmt.Fprintln(&b, "    Esc          clear a committed / filter")
	fmt.Fprintln(&b, "    s / S        open sort-by dialog (↑/↓ select · g group first · ⏎ confirm · esc cancel)")
	groupSortLabel := "off"
	if groupSortOn {
		groupSortLabel = "on"
	}
	fmt.Fprintln(&b, "                 current sort: "+sortMode+"  ·  group first: "+groupSortLabel)
	fmt.Fprintln(&b, "    q / Ctrl-C   quit")
	fmt.Fprintln(&b, "    ?            this help")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "  "+bold("SUBCOMMANDS")+"  (from the shell)")
	fmt.Fprintln(&b, "    claude-sessions kill PID [-y]")
	fmt.Fprintln(&b, "    claude-sessions migrate PID [-y]")
	fmt.Fprintln(&b, "    claude-sessions new --dir PATH [--name NAME] [--command PRESET] [--server SERVER] [PROMPT...]")
	fmt.Fprintln(&b, "    claude-sessions preview PID")
	fmt.Fprintln(&b, "    claude-sessions tmux-info PID")
	fmt.Fprintln(&b, "    claude-sessions attach PID")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, dim("press any key to return"))
	return b.String()
}

// killedKey names a local session whose kill succeeded (see killedLocal in
// RunTUI). The session id guards against a recycled pid.
type killedKey struct {
	pid       int
	sessionID string
}

// filterKilledLocal drops rows whose session is in killed. With prune, it
// also forgets every killed entry rows no longer list: a fresh snapshot
// without the row means the collect saw the process gone.
func filterKilledLocal(rows []Session, killed map[killedKey]bool, prune bool) []Session {
	if len(killed) == 0 {
		return rows
	}
	seen := map[killedKey]bool{}
	out := rows[:0:0]
	for _, s := range rows {
		k := killedKey{pid: s.PID, sessionID: s.SessionID}
		if killed[k] {
			seen[k] = true
			continue
		}
		out = append(out, s)
	}
	if prune {
		for k := range killed {
			if !seen[k] {
				delete(killed, k)
			}
		}
	}
	return out
}
