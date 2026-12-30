package main

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// The Fleet view's state machine: keys, selection, the confirm panel and send
// results. No terminal I/O here; the modal loop draws this state and runs the
// commands it returns.

// fleetArmDelay is how long Enter is ignored after the confirm panel opens
// (the page's SHEET_ARM_MS), so one stray key cannot send.
const fleetArmDelay = 400 * time.Millisecond

// fleetLeanPickDelay is how long a card must have been drawn on the list
// screen before R answers it; at least fleetArmDelay so a double-tap of R,
// whose first send moves the selection on, cannot answer the next card.
const fleetLeanPickDelay = 400 * time.Millisecond

// fleetDrawnCard is the card the list screen's details panel shows: its id,
// its CardHashes entry, and when that exact pair was first drawn. at is zero
// when the last frame drew no such card.
type fleetDrawnCard struct {
	id, hash string
	at       time.Time
}

const fleetPageStep = 10 // lines per PgUp/PgDn before the panel height is known

// fleetCmd is what the modal loop does after a key.
type fleetCmd int

const (
	fleetCmdNone      fleetCmd = iota
	fleetCmdRender             // redraw
	fleetCmdClose              // back to the session list
	fleetCmdSend               // start fleetSendJob with st.send
	fleetCmdSendBatch          // start the A job (fleetBatchVia) with st.batchSend
	fleetCmdDismiss            // dismiss st.dismissID
	fleetCmdAttach             // attach to st.attach, then refetch
	fleetCmdRawText            // show the selected card's raw text (fleetRawLines)
	fleetCmdTicket             // show the selected card's ticket summary (showTicketDialog)

	// Clarify (fleet_tui_clarify.go). The loop starts a job for each; ask
	// takes st.clarifyReq, the rest use st.clarify.
	fleetCmdClarifyGet     // read the open card's chat
	fleetCmdClarifyAsk     // send st.clarifyReq as a question
	fleetCmdClarifyDraft   // ask the fork for a draft answer
	fleetCmdClarifyDiscard // drop the draft

	// The chat with FLEET (fleet_tui_chat.go).
	fleetCmdChatGet  // read the open chat now
	fleetCmdChatSend // send st.chatSend; the loop takes it
)

type fleetToastKind int

const (
	fleetToastInfo fleetToastKind = iota // 3 s
	fleetToastWarn                       // yellow, 6 s
	fleetToastErr                        // red, 6 s
)

const (
	fleetToastSent      = "sent"
	fleetToastChanged   = "the card changed"
	fleetToastAnswered  = "already answered on another device"
	fleetToastUnclear   = "delivery not confirmed — check FLEET's chat"
	fleetToastTokenBad  = "service token rejected"
	fleetErrNoService   = "no FLEET service answered on this host — start it with: claude-sessions service restart"
	fleetToastStillSend = "the answer is still sending — wait for the result"
	fleetToastStillDism = "the dismiss is still running — wait for the result"
)

// fleetPanel is the open confirm panel: one option of one card, or (other)
// Andy's own answer about the card.
type fleetPanel struct {
	item       fleetItem
	opt        int
	other      bool   // the Other answer: comment is the whole answer and opt means nothing
	dismiss    bool   // X: an Other answer fixed to fleetDismissCardText; the box takes no keys
	hash       string // cardHashes value when the panel opened
	source     string // the opening state's Source: the send is pinned to it
	comment    string
	openedAt   time.Time
	correction bool // fixed when the panel opens: the card already had an answer
}

type fleetViewState struct {
	view          fleetStateView
	usage         *accountUsageLine // the header's weekly usage bar; nil: none
	loaded        bool
	err           string      // non-empty: the one line shown instead of the cards
	missed        string      // non-empty: the last poll failed, and the header says so over the cards of readAt
	readAt        time.Time   // when view was applied
	all           []fleetItem // every card fleetItems lists; lookups that must see a hidden card use it
	items         []fleetItem // the cards the list shows (fleetVisibleItems of all); selection indexes it
	sentOpen      bool        // s: the SENT section lists every card, not only the newest; memory only
	sel           int
	scroll        int    // details panel scroll, in lines; 0 on a new selection
	listTop       int    // first list line in the list window (renderFleetView keeps it)
	panelRows     int    // the details panel's height at the last render; 0 before one
	unlocked      string // card id a 'c' unlocked for one answer
	panel         *fleetPanel
	batch         *fleetBatchPanel // the open A panel (fleet_tui_batch.go)
	sending       bool             // a send or an A batch job runs
	dismissing    bool
	send          *fleetSayRequest     // set with fleetCmdSend; the loop takes it
	sendLabel     string               // the option label of the answer sending, for the result toast; "" for Other
	batchSend     []fleetBatchItem     // set with fleetCmdSendBatch; the loop takes it
	dismissID     string               // set with fleetCmdDismiss
	dismissSource string               // the applied state's Source when x was pressed
	attach        *fleetAttachRequest  // set with fleetCmdAttach; the loop takes it
	clarify       *fleetClarifyMode    // the open Clarify side chat; nil in the list
	clarifyReq    *fleetClarifyRequest // set with fleetCmdClarifyAsk; the loop takes it
	chat          *fleetChatMode       // the open chat with FLEET (f) or a card's session (i, →); nil in the list
	chatDraft     textEditor           // the chat's composer; kept while the chat is closed
	chatSend      *fleetSayRequest     // set with fleetCmdChatSend; the loop takes it
	chatSending   bool                 // a chat send job runs (FLEET or a session)
	nextAfter     string               // card id just sent; the next applyState selects the next open card
	justSent      string               // card id our own answer reached; locked until a state shows it answered or gone
	batchSent     map[string]bool      // card ids an A batch's answers reached; each locked as justSent is
	unclear       string               // card id whose send result is unknown; locked until the next applied state
	unclearBatch  map[string]bool      // card ids of an A batch whose result is unknown; as unclear
	drawn         fleetDrawnCard       // renderFleetView keeps it; R waits fleetLeanPickDelay on it
	help          *fleetHelpMode       // the open key help (?, fleet_tui_help.go); nil when closed
	clarifyDrafts map[string]string    // Clarify input kept by Esc, by card id; memory only

	// The session chat (i or →, fleet_tui_chat.go).
	sessionDrafts map[string]*textEditor  // the session chats' composers, by fleetChatTarget.key; memory only
	sessionSend   *fleetSessionSayRequest // set with fleetCmdChatSend for a session chat; the loop takes it
	chatTold      map[string]bool         // card ids FLEET was sent the session chat notice for, once per run

	toast      string
	toastKind  fleetToastKind
	toastUntil time.Time

	// hit is where the last render put the list and the panel on screen, for
	// the mouse. applyState clears it, since a new state can move every row.
	hit fleetHitMap

	// The ship screen (fleet_ship.go), shown while no card needs Andy.
	frame    int  // animation frame; the loop advances it every fleetShipFrame while the ship shows
	listMode bool // Enter on the ship screen: show the SENT cards as the normal list
}

// fleetSendResult is what a send job hands back to the loop.
type fleetSendResult struct {
	CardID   string
	CheckErr error // the pre-send state fetch failed; nothing was sent
	Stale    bool  // card gone or its hash moved; nothing was sent
	Moved    bool  // FLEET is on another host than the panel's state; nothing was sent
	Out      fleetSayOutcome
}

// fleetCardStillAsked reports whether v still holds the decision card id with
// the hash an answer was prepared against (the page's sheetValid).
func fleetCardStillAsked(v fleetStateView, cardID, hash string) bool {
	if cardID == "" {
		return false
	}
	for _, c := range v.Cards {
		if c.ID != cardID {
			continue
		}
		if !fleetPushKind(c.Kind) {
			return false
		}
		h, ok := v.CardHashes[cardID]
		return ok && h == hash
	}
	return false
}

// fleetSendToast maps a say outcome to the toast the view shows, and whether
// the state should be fetched again now. Only fixed copy and text the client
// already stripped of escapes reach the toast.
func fleetSendToast(o fleetSayOutcome) (msg string, kind fleetToastKind, refetch bool) {
	switch {
	case o.Unclear:
		return fleetToastUnclear, fleetToastWarn, false
	case o.Status == 401:
		return fleetToastTokenBad, fleetToastErr, false
	case o.Status/100 == 2:
		r := o.Result
		if r.OK {
			if r.Held {
				return fleetHeldToast(r.Code), fleetToastInfo, true
			}
			if r.Queued {
				return "FLEET is busy — it reads your answer next", fleetToastInfo, true
			}
			return fleetToastSent, fleetToastInfo, true
		}
		switch r.Code {
		case "not_submitted":
			return "typed but not submitted — check FLEET's pane", fleetToastWarn, true
		case "already_answered":
			return fleetToastAnswered, fleetToastErr, true
		case "card_gone", "card_changed":
			return fleetToastChanged, fleetToastErr, true
		}
		if r.Error != "" {
			return r.Error, fleetToastErr, false
		}
		if r.Code != "" {
			return r.Code, fleetToastErr, false
		}
		return fmt.Sprintf("HTTP %d", o.Status), fleetToastErr, false
	case o.Status == 400:
		if o.Result.Error != "" {
			return o.Result.Error, fleetToastErr, false
		}
		return o.Body, fleetToastErr, false
	}
	if o.Body != "" {
		return o.Body, fleetToastErr, false
	}
	return fmt.Sprintf("HTTP %d", o.Status), fleetToastErr, false
}

// fleetHeldToast is the toast of a queued send: with the server, or, when it
// did not answer yet, with this TUI's spool.
func fleetHeldToast(code string) string {
	if code == fleetCodeSpooled {
		return "queued here — the server is slow; it goes out by itself"
	}
	return "queued — typed as soon as the input is free"
}

// fleetSendJob is the send to a server that knows no request ids (else
// fleetSpool.say). It re-reads the state, refuses locally when the card is gone or
// changed, and only then posts the answer. A request with no card id is a
// plain line: it has no card to check, so it is posted at once. Runs off the
// UI goroutine.
func fleetSendJob(c *fleetClient, req fleetSayRequest) fleetSendResult {
	r := fleetSendResult{CardID: req.CardID}
	if req.CardID == "" {
		r.Out = c.Say(req)
		return r
	}
	v, err := c.GetState()
	if err != nil {
		r.CheckErr = err
		return r
	}
	if !fleetCardStillAsked(v, req.CardID, req.CardHash) {
		r.Stale = true
		return r
	}
	// Answered elsewhere since the panel opened: the server would refuse it
	// the same way, so skip the round trip and show its answer.
	if _, answered := v.Answered[req.CardID]; answered && !req.Correction {
		r.Out = fleetSayOutcome{Status: http.StatusOK, Result: fleetSayResult{Code: "already_answered"}}
		return r
	}
	r.Out = c.Say(req)
	return r
}

func fleetToastDuration(kind fleetToastKind) time.Duration {
	if kind == fleetToastInfo {
		return 3 * time.Second
	}
	return 6 * time.Second
}

// setToast shows msg as one line until its kind's time runs out.
func (st *fleetViewState) setToast(msg string, kind fleetToastKind, now time.Time) {
	st.toast = strings.Join(strings.Fields(msg), " ")
	st.toastKind = kind
	st.toastUntil = now.Add(fleetToastDuration(kind))
}

// fleetItemOpen is a card that can take a first answer.
func fleetItemOpen(it fleetItem) bool { return it.Card.ID != "" && it.Answer == nil }

// fleetItemIndex is the index of the item with card id, -1 when none.
func fleetItemIndex(items []fleetItem, id string) int {
	if id == "" {
		return -1
	}
	for i, it := range items {
		if it.Card.ID == id {
			return i
		}
	}
	return -1
}

// fleetSentToggle is the lineItems value of the SENT section's last row,
// "+N earlier · s show" or "s hide earlier": a click on it does what s does.
const fleetSentToggle = -2

// fleetNewestSent is the index in items of the SENT card answered last: the
// one whose latest attempt has the newest time. A time that does not parse
// is older than any that does; on a tie the later card in state.json order
// wins (FLEET appends new cards). -1 when no item is SENT.
func fleetNewestSent(items []fleetItem) int {
	best := -1
	var bestAt time.Time
	for i, it := range items {
		if it.Section != fleetSecSent {
			continue
		}
		var at time.Time
		if it.Answer != nil {
			at, _ = time.Parse(time.RFC3339, it.Answer.latest().At)
		}
		if best < 0 || !at.Before(bestAt) {
			best, bestAt = i, at
		}
	}
	return best
}

// fleetSentCount is how many items are SENT.
func fleetSentCount(items []fleetItem) int {
	n := 0
	for _, it := range items {
		if it.Section == fleetSecSent {
			n++
		}
	}
	return n
}

// fleetVisibleItems is the part of all the card list shows: every card when
// open, else every card outside SENT and only the newest SENT one
// (fleetNewestSent), in all's order.
func fleetVisibleItems(all []fleetItem, open bool) []fleetItem {
	newest := fleetNewestSent(all)
	if open || newest < 0 {
		return all
	}
	out := make([]fleetItem, 0, len(all))
	for i, it := range all {
		if it.Section != fleetSecSent || i == newest {
			out = append(out, it)
		}
	}
	return out
}

// sentExpanded reports whether the list shows every SENT card: s opened
// them, or the list is the SENT list opened from the ship screen, which is
// there to show them all.
func (st *fleetViewState) sentExpanded() bool { return st.sentOpen || st.listMode }

// sentHidden is how many SENT cards the list leaves out.
func (st *fleetViewState) sentHidden() int {
	return fleetSentCount(st.all) - fleetSentCount(st.items)
}

// sentToggleable reports whether the list draws the SENT section's toggle
// row, which is when s and a click on that row act and the key help offers
// s: the card list shows (not the ship, an error or the ambiguous line), it
// is not the SENT list from the ship, and SENT holds more than one card.
func (st *fleetViewState) sentToggleable() bool {
	return st.err == "" && st.loaded && len(st.view.Ambiguous) == 0 && !st.listMode && !st.shipOn() &&
		fleetSentCount(st.all) > 1
}

// toggleSent is s: show or hide the earlier SENT cards.
func (st *fleetViewState) toggleSent() fleetCmd {
	if !st.sentToggleable() {
		return fleetCmdNone
	}
	st.sentOpen = !st.sentOpen
	st.refilter()
	return fleetCmdRender
}

// refilter rebuilds items from all after the expanded state changed (s, or
// the SENT list opened or left from the ship). The selection keeps its card
// while that card shows; a card now hidden hands it to the newest SENT card.
func (st *fleetViewState) refilter() {
	id := ""
	if st.sel >= 0 && st.sel < len(st.items) {
		id = st.items[st.sel].Card.ID
	}
	st.items = fleetVisibleItems(st.all, st.sentExpanded())
	st.selectVisible(id, st.sel)
	// The rows on screen show the old list until the next render: a later
	// mouse event in the same read must not hit them.
	st.hit = fleetHitMap{}
}

// selectVisible puts the selection on card id in items. A card still in all
// but hidden moves it to the newest SENT card shown; any other miss keeps
// index fallback, clamped. The details panel goes back to its top when the
// selected card changes.
func (st *fleetViewState) selectVisible(id string, fallback int) {
	if i := fleetItemIndex(st.items, id); i >= 0 {
		st.sel = i
		return
	}
	if fleetItemIndex(st.all, id) >= 0 {
		st.sel, st.scroll = max(fleetNewestSent(st.items), 0), 0
		return
	}
	st.sel = fallback
	if id != "" {
		st.scroll = 0
	}
	st.sel = min(st.sel, len(st.items)-1)
	st.sel = max(st.sel, 0)
}

// keepsCards reports whether a failed poll leaves the screen as it is: a
// state is on it, and err is not a rejected token, which no retry mends.
func (st *fleetViewState) keepsCards(err error) bool {
	return st.loaded && st.err == "" && len(st.view.Ambiguous) == 0 && !errors.Is(err, errFleetUnauthorized)
}

// applyState takes one /fleet/state result.
func (st *fleetViewState) applyState(v fleetStateView, err error, now time.Time) {
	if err != nil && st.keepsCards(err) {
		// A poll that got no answer says nothing about the cards: they stay,
		// with the scroll and any open panel, and the header tells their age.
		// The server checks a card again before it types an answer, so an old
		// card is safe.
		st.missed = "service not answering"
		var down *fleetHostDownError
		if errors.As(err, &down) {
			st.missed = "not reachable"
		}
		return
	}
	st.loaded, st.missed = true, ""
	if msg := st.batchCloseReason(v, err); msg != "" {
		st.batch = nil
		st.setToast(msg, fleetToastWarn, now)
	}
	if err != nil {
		var down *fleetHostDownError
		switch {
		case errors.Is(err, errFleetUnauthorized):
			st.err = fleetToastTokenBad
		case errors.As(err, &down):
			st.err = down.Error() // the host is a fleetHostName
		default:
			st.err = fleetErrNoService
		}
		return
	}
	// The rows on screen show the old list until the next render.
	st.hit = fleetHitMap{}
	// A send whose result was unclear may or may not have reached FLEET:
	// this state decides, whatever it shows.
	st.unclear, st.unclearBatch = "", nil
	old := st.items
	oldSel := st.sel
	// The ship's body (no card, or only SENT ones and the list not opened),
	// whatever chat sits over it: shipOn without the overlay checks.
	wasShip := len(old) == 0 || (!st.listMode && fleetOnlySent(old))
	st.err, st.view, st.all, st.readAt = "", v, fleetItems(v), now
	if len(st.all) == 0 || !fleetOnlySent(st.all) {
		// An open or unconfirmed card shows the list anyway; with no card
		// at all there is nothing to list. Either way the next all-sent
		// state starts on the ship again.
		st.listMode = false
	}
	st.items = fleetVisibleItems(st.all, st.sentExpanded())

	// Keep the selection on its card; an id-less card keeps its index, and
	// a card the collapsed SENT section now hides hands it to the newest.
	selID := ""
	if oldSel >= 0 && oldSel < len(old) {
		selID = old[oldSel].Card.ID
	}
	st.selectVisible(selID, oldSel)

	// After a send, move on to the next open card, in the order the list
	// had before the answered card moved to SENT, but only while the
	// selection is still on the sent card: a user who moved to another card
	// since keeps it.
	if st.nextAfter != "" && st.nextAfter == selID {
		next := -1
		for j := fleetItemIndex(old, st.nextAfter) + 1; j > 0 && j < len(old) && next < 0; j++ {
			if i := fleetItemIndex(st.items, old[j].Card.ID); i >= 0 && fleetItemOpen(st.items[i]) {
				next = i
			}
		}
		if next < 0 {
			for i, it := range st.items {
				if fleetItemOpen(it) {
					next = i
					break
				}
			}
		}
		if next >= 0 && next != st.sel {
			st.sel, st.scroll = next, 0
		}
	}
	st.nextAfter = ""
	// Leaving the ship for a list with a card that needs Andy starts at the
	// top, where that card is, not on the SENT card the ship left selected.
	if wasShip && len(st.items) > 0 && !fleetOnlySent(st.items) {
		st.sel, st.scroll = 0, 0
	}
	if st.sel >= len(st.items) {
		st.sel = len(st.items) - 1
	}
	if st.sel < 0 {
		st.sel = 0
	}
	// The locks and Clarify follow their card in all: a SENT card the list
	// hides is still there.
	if st.unlocked != "" {
		if i := fleetItemIndex(st.all, st.unlocked); i < 0 || st.all[i].Answer == nil {
			st.unlocked = ""
		}
	}

	// Our own answer ends its lock once a state shows it recorded, or the
	// card gone. A poll read before the answer landed keeps the lock.
	ownSent := st.justSent
	if st.justSent != "" {
		if i := fleetItemIndex(st.all, st.justSent); i < 0 || st.all[i].Answer != nil {
			st.justSent = ""
		}
	}

	if c := st.clarify; c != nil {
		if i := fleetItemIndex(st.all, c.item.Card.ID); i < 0 {
			st.clarify = nil
			st.setToast("card is gone", fleetToastWarn, now)
		} else if v.Source != c.source {
			st.clarify = nil
			st.setToast(errFleetMoved.Error(), fleetToastWarn, now)
		} else {
			c.item = st.all[i]
		}
	}

	if c := st.chat; c != nil && v.Source != c.source {
		st.chat = nil
		st.setToast(errFleetMoved.Error(), fleetToastWarn, now)
	}

	if p := st.panel; p != nil {
		id := p.item.Card.ID
		if !fleetCardStillAsked(v, id, p.hash) {
			st.panel = nil
			st.setToast(fleetToastChanged, fleetToastErr, now)
		} else if _, answered := v.Answered[id]; answered && !p.correction && !p.other {
			// The panel opened on an unanswered card and an answer landed
			// since: sending now would be a second answer. When that answer
			// is our own, "another device" would be wrong. An Other answer
			// skips the server's second-answer guard, so it may follow one.
			st.panel = nil
			if id != ownSent && !st.batchSent[id] {
				st.setToast(fleetToastAnswered, fleetToastErr, now)
			}
		}
	}
	for id := range st.batchSent {
		if i := fleetItemIndex(st.all, id); i < 0 || st.all[i].Answer != nil {
			delete(st.batchSent, id)
		}
	}
}

// isUnclear reports whether our last send to card id (single or A batch)
// has an unknown result that no state has decided yet.
func (st *fleetViewState) isUnclear(id string) bool {
	return id != "" && (id == st.unclear || st.unclearBatch[id])
}

// sentLocked reports whether our own answer to card id reached FLEET (a single
// send or an A batch) and no state has shown it recorded yet.
func (st *fleetViewState) sentLocked(id string) bool {
	return id != "" && (id == st.justSent || st.batchSent[id])
}

// pageStep is PgUp/PgDn's scroll in the details panel: its height less the
// two more lines, so a page skips no line; fleetPageStep before a render.
func (st *fleetViewState) pageStep() int {
	if st.panelRows <= 0 {
		return fleetPageStep
	}
	return max(st.panelRows-2, 1)
}

// selectedIdentity is the selected card's id and its CardHashes entry in the
// applied state, both "" when nothing is selected.
func (st *fleetViewState) selectedIdentity() (id, hash string) {
	if st.sel < 0 || st.sel >= len(st.items) {
		return "", ""
	}
	id = st.items[st.sel].Card.ID
	return id, st.view.CardHashes[id]
}

// noteDrawn records what this frame drew: list true is the card list with
// the details panel, anything else (Clarify, ship, confirm panel, error,
// loading, ambiguous) clears the record. A plain field write, called from
// renderFleetView.
func (st *fleetViewState) noteDrawn(list bool, now time.Time) {
	id, hash := st.selectedIdentity()
	if !list || id == "" {
		st.drawn = fleetDrawnCard{}
		return
	}
	if st.drawn.at.IsZero() || st.drawn.id != id || st.drawn.hash != hash {
		st.drawn = fleetDrawnCard{id: id, hash: hash, at: now}
	}
}

// drawnLongEnough reports whether the selected card is the one the screen
// shows, unchanged, for at least fleetLeanPickDelay.
func (st *fleetViewState) drawnLongEnough(now time.Time) bool {
	id, hash := st.selectedIdentity()
	d := st.drawn
	return !d.at.IsZero() && id != "" && d.id == id && d.hash == hash && !now.Before(d.at.Add(fleetLeanPickDelay))
}

// selected is the selected item, nil when the list is empty or not shown.
func (st *fleetViewState) selected() *fleetItem {
	if st.err != "" || st.sel < 0 || st.sel >= len(st.items) {
		return nil
	}
	return &st.items[st.sel]
}

// handleKey applies one key. inBatch is true while the key arrived in the
// same read as others (a paste), which never presses Enter on the panel.
func (st *fleetViewState) handleKey(k string, inBatch bool, now time.Time) fleetCmd {
	if st.help != nil {
		return st.handleHelpKey(k)
	}
	if st.chat != nil {
		return st.handleChatKey(k, inBatch, now)
	}
	if st.clarify != nil {
		return st.handleClarifyKey(k, inBatch, now)
	}
	if st.panel != nil {
		return st.handlePanelKey(k, inBatch, now)
	}
	if st.batch != nil {
		return st.handleBatchKey(k, inBatch, now)
	}
	if st.shipOn() {
		if cmd, ok := st.handleShipKey(k); ok {
			return cmd
		}
	}
	switch k {
	case KeyUp:
		if st.sel > 0 {
			st.sel--
		}
		st.scroll = 0
		return fleetCmdRender
	case KeyDown:
		if st.sel < len(st.items)-1 {
			st.sel++
		}
		st.scroll = 0
		return fleetCmdRender
	case KeyPageUp:
		st.scroll -= st.pageStep()
		if st.scroll < 0 {
			st.scroll = 0
		}
		return fleetCmdRender
	case KeyPageDown:
		st.scroll += st.pageStep()
		return fleetCmdRender
	case KeyEsc, "q", "Q", "\x03":
		if st.sending {
			st.setToast(fleetToastStillSend, fleetToastWarn, now)
			return fleetCmdRender
		}
		if st.unlocked != "" {
			st.unlocked = ""
			return fleetCmdRender
		}
		if st.listMode {
			// The SENT list opened from the ship screen: one level back.
			st.listMode = false
			st.refilter()
			return fleetCmdRender
		}
		return fleetCmdClose
	case "c":
		if !st.canCorrect() {
			return fleetCmdNone
		}
		st.unlocked = st.selected().Card.ID
		st.setToast("pick the correction (1-9)", fleetToastInfo, now)
		return fleetCmdRender
	case "a":
		// A paste that holds an "a" must not hand the terminal away.
		if inBatch {
			return fleetCmdNone
		}
		// The attach hands the terminal away until Andy detaches; a send or
		// dismiss result would land unseen behind it.
		if st.sending || st.dismissing {
			msg := fleetToastStillSend
			if !st.sending {
				msg = fleetToastStillDism
			}
			st.setToast(msg, fleetToastWarn, now)
			return fleetCmdRender
		}
		it := st.selected()
		if it == nil {
			return fleetCmdNone
		}
		pick := fleetCardSession(it.Card, st.view.Sessions)
		// Card.Ticket is the sanitized copy, safe to draw.
		if msg := fleetCardPickRefusal(pick, it.Card.Ticket); msg != "" {
			st.setToast(msg, fleetToastWarn, now)
			return fleetCmdRender
		}
		st.attach = &fleetAttachRequest{Tmux: pick.Tmux, Source: st.view.Source}
		return fleetCmdAttach
	case "x":
		if !st.canDismiss() {
			return fleetCmdNone
		}
		st.dismissID, st.dismissSource = st.selected().Card.ID, st.view.Source
		st.dismissing = true
		return fleetCmdDismiss
	case "o":
		return st.openOther(now)
	case "X":
		return st.openDismissCard(inBatch, now)
	case "k":
		return st.openClarify(now)
	case "f":
		return st.openChat(now)
	case "i", KeyRight:
		return st.openSessionChat(inBatch, now)
	case "?":
		return st.openHelp(inBatch)
	case "R":
		return st.pickLean(inBatch, now)
	case "A":
		return st.openBatch(now)
	case "s":
		// The ship screen took s above; a panel, the A panel, a chat,
		// Clarify and the help own input before this switch.
		if inBatch {
			return fleetCmdNone
		}
		return st.toggleSent()
	case "t":
		// The ship screen shows no card, so there is no card text to show.
		if inBatch || st.shipOn() || st.selected() == nil {
			return fleetCmdNone
		}
		return fleetCmdRawText
	case "T":
		return st.openTicket(inBatch, now)
	}
	it := st.selected()
	if it == nil {
		return fleetCmdNone
	}
	opt, ok := fleetOptionIndex(k, len(it.Card.Options))
	if !ok {
		return fleetCmdNone
	}
	if msg, kind, blocked := st.pickRefusal(it); blocked {
		if msg == "" {
			return fleetCmdNone
		}
		st.setToast(msg, kind, now)
		return fleetCmdRender
	}
	if it.Card.Options[opt].Send == "" {
		return fleetCmdNone
	}
	st.panel = &fleetPanel{
		item:       *it,
		opt:        opt,
		hash:       st.view.CardHashes[it.Card.ID],
		source:     st.view.Source,
		openedAt:   now,
		correction: it.Answer != nil,
	}
	return fleetCmdRender
}

// fleetTicketIDRe is a ticket id T may pass to cu: a value starting with
// "-" would be read as a flag.
var fleetTicketIDRe = regexp.MustCompile(`^[A-Z][A-Z0-9]*-[0-9]{1,9}$`)

// fleetTitleTicketRe finds a plain ticket id inside a card title.
var fleetTitleTicketRe = regexp.MustCompile(`\b[A-Z][A-Z0-9]*-[0-9]{1,9}\b`)

// fleetTicketPickMax caps the ids T offers: digits 1-9 pick one.
const fleetTicketPickMax = 9

// fleetCardTicketIDs are the tickets T offers for c, each once in first-seen
// order, at most fleetTicketPickMax: its raw ticket when set, then every plain
// id in its title, then in its summary. FLEET writes ids into the title
// ("DR-9090: ..."), seldom the field. A raw ticket that is not a plain id
// gives nil: it never falls back to the text.
func fleetCardTicketIDs(c fleetCardView) []string {
	var ids []string
	seen := map[string]bool{}
	add := func(id string) {
		if !seen[id] && len(ids) < fleetTicketPickMax {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if raw := strings.TrimSpace(c.rawTicket); raw != "" {
		if !fleetTicketIDRe.MatchString(raw) {
			return nil
		}
		add(raw)
	}
	for _, text := range []string{c.Title, c.Summary} {
		for _, id := range fleetTitleTicketRe.FindAllString(text, -1) {
			add(id)
		}
	}
	return ids
}

// openTicket is T on the card list: the selected card's ticket summary box,
// after a picker when the card names several tickets. Not in a paste or on
// the ship screen (no card there). A card with no ticket id toasts why.
func (st *fleetViewState) openTicket(inBatch bool, now time.Time) fleetCmd {
	it := st.selected()
	if inBatch || st.shipOn() || it == nil {
		return fleetCmdNone
	}
	if len(fleetCardTicketIDs(it.Card)) == 0 {
		msg := "no ticket on this card"
		if strings.TrimSpace(it.Card.rawTicket) != "" {
			msg = "ticket is not a plain id"
		}
		st.setToast(msg, fleetToastWarn, now)
		return fleetCmdNone
	}
	return fleetCmdTicket
}

// canCorrect reports whether c unlocks the selected card for a correction:
// it has an answer and no send runs. The key help offers c only then.
func (st *fleetViewState) canCorrect() bool {
	it := st.selected()
	return it != nil && it.Answer != nil && !st.sending
}

// canDismiss reports whether x dismisses the selected card's answer: its
// latest attempt is unconfirmed, no send or dismiss runs and the last poll
// answered: a dismiss names only the card, so on old cards it could clear a
// newer answer from another device. The key help offers x only then.
func (st *fleetViewState) canDismiss() bool {
	it := st.selected()
	return it != nil && st.missed == "" && !st.sending && !st.dismissing && it.Answer != nil && it.Answer.latest().Status == fleetAttemptUnconfirmed
}

// pickRefusal is why no option of it may be picked now, shared by a digit and
// R: blocked with an empty msg means the key does nothing, a msg is the toast.
func (st *fleetViewState) pickRefusal(it *fleetItem) (msg string, kind fleetToastKind, blocked bool) {
	if it.Card.ID == "" || !st.view.Fleet.Alive || st.sending {
		return "", 0, true
	}
	if st.sentLocked(it.Card.ID) {
		// The list may still show our own answer's card as open until the
		// refetch lands; a panel now would be a second answer.
		return "sent — waiting for FLEET", fleetToastInfo, true
	}
	if st.isUnclear(it.Card.ID) {
		// The last send may have landed; the refetch it asked for decides.
		return "delivery not confirmed — checking the card first", fleetToastWarn, true
	}
	if it.Answer != nil && st.unlocked != it.Card.ID {
		return "answered — press c to send a correction", fleetToastInfo, true
	}
	// Without the server's hash the send could never pass the re-check.
	if st.view.CardHashes[it.Card.ID] == "" {
		return "", 0, true
	}
	return "", 0, false
}

// fleetLeanOption is the index of the option FLEET recommends (Key ==
// card.Lean), ok false when the card has no lean, or it names no option or
// more than one (no single pick to send).
func fleetLeanOption(c fleetCardView) (int, bool) {
	if c.Lean == "" {
		return 0, false
	}
	idx, n := 0, 0
	for i, o := range c.Options {
		if o.Key == c.Lean {
			idx, n = i, n+1
		}
	}
	return idx, n == 1
}

// fleetLeanRefusal is why R cannot send card c's lean option, on top of
// pickRefusal. Only a digit 1-9 can pick an option, so neither can R past 9.
func fleetLeanRefusal(c fleetCardView) (opt int, msg string) {
	opt, ok := fleetLeanOption(c)
	switch {
	case !ok:
		return 0, "no FLEET pick on this card"
	case c.Options[opt].Send == "":
		return 0, "FLEET's pick has nothing to send"
	case opt >= 9:
		return 0, "FLEET's pick is past option 9 — answer on the page"
	}
	return opt, ""
}

// pickLean is R: send the selected unanswered card's lean option at once,
// with no confirm panel, through the same guards and the same request a digit
// pick confirmed on the panel makes. It does nothing in a paste, or unless
// the screen has shown that exact card (id and hash) for fleetLeanPickDelay.
// A correction goes through c, a digit and the panel, never R.
func (st *fleetViewState) pickLean(inBatch bool, now time.Time) fleetCmd {
	if inBatch || !st.drawnLongEnough(now) {
		return fleetCmdNone
	}
	it := st.selected()
	if it == nil {
		return fleetCmdNone
	}
	if it.Answer != nil && !st.sending {
		st.setToast("answered — press c, then a digit, to correct", fleetToastInfo, now)
		return fleetCmdRender
	}
	if msg, kind, blocked := st.pickRefusal(it); blocked {
		if msg == "" {
			return fleetCmdNone
		}
		st.setToast(msg, kind, now)
		return fleetCmdRender
	}
	opt, msg := fleetLeanRefusal(it.Card)
	if msg != "" {
		st.setToast(msg, fleetToastWarn, now)
		return fleetCmdRender
	}
	return st.sendOption(*it, opt, st.view.CardHashes[it.Card.ID], st.view.Source, "", false, now)
}

// leanPickable reports whether R would send the selected card, leaving out
// the fleetLeanPickDelay draw wait: the key help offers R during it too.
func (st *fleetViewState) leanPickable() bool {
	it := st.selected()
	if it == nil || it.Answer != nil || !st.loaded || len(st.view.Ambiguous) > 0 || !st.view.Fleet.Alive ||
		st.panel != nil || st.batch != nil || st.clarify != nil || st.shipOn() {
		return false
	}
	if _, _, blocked := st.pickRefusal(it); blocked {
		return false
	}
	_, msg := fleetLeanRefusal(it.Card)
	return msg == ""
}

// sendOption starts the answer "option opt of item": the one request a
// confirmed panel and R both build. hash and source are the ones the answer
// was prepared against; the send job re-checks the card against them.
func (st *fleetViewState) sendOption(item fleetItem, opt int, hash, source, comment string, correction bool, now time.Time) fleetCmd {
	req := fleetOptionRequest(item, opt, hash, source, comment, correction)
	st.send = &req
	st.sendLabel = item.Card.Options[opt].Label
	st.panel = nil
	st.sending = true
	st.setToast("sending…", fleetToastInfo, now)
	return fleetCmdSend
}

// fleetOptionRequest is the request that answers item with option opt: the
// one a confirmed panel, R and A all send.
func fleetOptionRequest(item fleetItem, opt int, hash, source, comment string, correction bool) fleetSayRequest {
	o := item.Card.Options[opt]
	return fleetSayRequest{
		Source:     source,
		Text:       fleetSendText(o.Send, comment),
		CardID:     item.Card.ID,
		CardHash:   hash,
		OptionKey:  o.Key,
		Correction: correction,
	}
}

// openOther opens the Other panel on the selected card: Andy's own answer,
// for a card with options when none fits. Like the page's Other button it
// stays on while the options are locked (answered, just sent, unclear): the
// server records it as the card's newest answer without the second-answer
// guard. The card hash lets a poll close the panel when the card moves, and
// the send refuse a changed card.
func (st *fleetViewState) openOther(now time.Time) fleetCmd {
	return st.openOtherOn(st.selected(), now)
}

// openOtherOn is openOther on card it, which may be a SENT card the list
// hides (Clarify's draft keeps its own card).
func (st *fleetViewState) openOtherOn(it *fleetItem, now time.Time) fleetCmd {
	if it == nil || len(it.Card.Options) == 0 || it.Card.ID == "" || !st.view.Fleet.Alive || st.sending {
		return fleetCmdNone
	}
	hash := st.view.CardHashes[it.Card.ID]
	if hash == "" {
		return fleetCmdNone
	}
	st.panel = &fleetPanel{item: *it, other: true, hash: hash, source: st.view.Source, openedAt: now}
	return fleetCmdRender
}

// fleetDismissCardLabel is the toast's label for an X answer ("sent:
// dismissed").
const fleetDismissCardLabel = "dismissed"

// openDismissCard opens the X panel: the Other panel with the fixed answer
// fleetDismissCardText, so it goes through the Other send path and the
// card moves to SENT until FLEET drops it. A paste holding an X opens
// nothing. canDismissCard is the same check, for the key help.
func (st *fleetViewState) openDismissCard(inBatch bool, now time.Time) fleetCmd {
	if inBatch {
		return fleetCmdNone
	}
	cmd := st.openOtherOn(st.selected(), now)
	if st.panel == nil {
		return cmd
	}
	st.panel.dismiss, st.panel.comment = true, fleetDismissCardText
	return fleetCmdRender
}

// canDismissCard reports whether X would open the dismiss panel on the
// selected card (openOtherOn's checks).
func (st *fleetViewState) canDismissCard() bool {
	it := st.selected()
	return it != nil && len(it.Card.Options) > 0 && it.Card.ID != "" && st.view.Fleet.Alive &&
		!st.sending && st.view.CardHashes[it.Card.ID] != ""
}

// handleOtherKey is handlePanelKey for the Other panel. A pasted newline
// becomes a space; Enter on an empty answer does nothing.
func (st *fleetViewState) handleOtherKey(k string, inBatch bool, now time.Time) fleetCmd {
	p := st.panel
	id := p.item.Card.ID
	switch k {
	case KeyEsc, "\x03":
		st.panel = nil
		return fleetCmdRender
	case KeyEnter:
		if inBatch && p.dismiss {
			return fleetCmdNone
		}
		if inBatch {
			p.comment, _ = fleetEditOther(p.comment, " ", id)
			return fleetCmdRender
		}
		if now.Before(p.openedAt.Add(fleetArmDelay)) || strings.TrimSpace(p.comment) == "" {
			return fleetCmdNone
		}
		// The server records it as the card's answer (label Other), so the
		// card moves to SENT like an option pick. other skips its
		// already-answered guard: Other may follow an earlier answer.
		st.send = &fleetSayRequest{Source: p.source, Text: fleetOtherText(id, p.comment),
			CardID: id, CardHash: p.hash, Other: true}
		st.sendLabel = fleetOtherLabel
		if p.dismiss {
			st.sendLabel = fleetDismissCardLabel
		}
		st.panel = nil
		st.sending = true
		st.setToast("sending…", fleetToastInfo, now)
		return fleetCmdSend
	}
	if p.dismiss {
		return fleetCmdNone // the answer is fixed
	}
	var edit bool
	p.comment, edit = fleetEditOther(p.comment, k, id)
	if edit {
		return fleetCmdRender
	}
	return fleetCmdNone
}

func (st *fleetViewState) handlePanelKey(k string, inBatch bool, now time.Time) fleetCmd {
	p := st.panel
	if p.other {
		return st.handleOtherKey(k, inBatch, now)
	}
	opt := p.item.Card.Options[p.opt]
	switch k {
	case KeyEsc, "\x03":
		st.panel = nil
		return fleetCmdRender
	case KeyEnter:
		if inBatch || now.Before(p.openedAt.Add(fleetArmDelay)) {
			return fleetCmdNone
		}
		return st.sendOption(p.item, p.opt, p.hash, p.source, p.comment, p.correction, now)
	}
	// The bool says the key is an edit key, not that the comment changed.
	var edit bool
	p.comment, edit = fleetEditComment(p.comment, k, opt.Send)
	if edit {
		return fleetCmdRender
	}
	return fleetCmdNone
}

// fleetMouseStep is how many panel lines one wheel event scrolls.
const fleetMouseStep = 3

// fleetHitMap is the card list's and the details panel's screen rows at the
// last render (screen row 0 is the frame's first line). on is false for every
// body but the card list (loading, an error, ambiguous, the ship screen).
type fleetHitMap struct {
	on        bool
	listY     int   // screen row of the list window's first line
	listItems []int // item index each list window line shows; -1 for a heading, fleetSentToggle for SENT's toggle row
	panelY    int   // screen row of the panel's first line
	panelH    int   // panel rows
	scrolls   bool  // the panel is the details panel, which scrolls (the confirm panel does not)
}

// listItemAt is the item index of the list line at screen row y, -1 for a
// heading, fleetSentToggle for SENT's toggle row, and ok false when y is not
// in the list window.
func (h fleetHitMap) listItemAt(y int) (item int, ok bool) {
	if !h.on || y < h.listY || y >= h.listY+len(h.listItems) {
		return -1, false
	}
	return h.listItems[y-h.listY], true
}

func (h fleetHitMap) inPanel(y int) bool {
	return h.on && y >= h.panelY && y < h.panelY+h.panelH
}

// fleetKeyBatch reports whether a read holds more than one key, which makes
// it a paste (handleKey's inBatch). Mouse events do not count: a wheel turn
// beside an Enter does not make the Enter part of a paste.
func fleetKeyBatch(events []inputEvent) bool {
	n := 0
	for _, ev := range events {
		if ev.kind == eventKey {
			n++
		}
	}
	return n > 1
}

// handleEvent applies one decoded input event: a key to handleKey, a mouse
// event to handleMouse. inBatch is fleetKeyBatch of the whole read.
func (st *fleetViewState) handleEvent(ev inputEvent, inBatch bool, now time.Time) fleetCmd {
	switch ev.kind {
	case eventKey:
		return st.handleKey(ev.key, inBatch, now)
	case eventMouse:
		return st.handleMouse(ev.mouse)
	}
	return fleetCmdNone
}

// handleMouse applies one mouse event. It only moves the selection or the
// details panel's scroll: no click sends, picks an option or confirms. The
// wheel over the details panel scrolls it fleetMouseStep lines; over the card
// list (rows and headings) it moves the selection one card, as ↑↓ do, since
// the list window always follows the selection. A left press on a card row
// selects that card; on the SENT toggle row it does what s does. While a confirm panel is open it owns input: it does not
// scroll, and the list under it must not change, so every event is ignored.
// Releases, other buttons, and every row outside the list and the panel do
// nothing, and so does every body but the card list (st.hit.on).
func (st *fleetViewState) handleMouse(m mouseEvent) fleetCmd {
	if h := st.help; h != nil {
		// The help is the whole view: the wheel scrolls it, nothing else acts.
		switch {
		case m.release:
		case m.button == mouseWheelUp:
			h.scroll = max(h.scroll-fleetMouseStep, 0)
			return fleetCmdRender
		case m.button == mouseWheelDown:
			h.scroll += fleetMouseStep
			return fleetCmdRender
		}
		return fleetCmdNone
	}
	if c := st.chat; c != nil {
		// The chat is the whole body, as Clarify's is.
		switch {
		case m.release:
		case m.button == mouseWheelUp:
			c.scroll += fleetMouseStep
			return fleetCmdRender
		case m.button == mouseWheelDown:
			c.scroll = max(c.scroll-fleetMouseStep, 0)
			return fleetCmdRender
		}
		return fleetCmdNone
	}
	if c := st.clarify; c != nil {
		// The chat is the whole body: the wheel scrolls it anywhere, as
		// PgUp/PgDn do, and nothing else does anything.
		switch {
		case m.release:
		case m.button == mouseWheelUp:
			c.scroll += fleetMouseStep
			return fleetCmdRender
		case m.button == mouseWheelDown:
			c.scroll = max(c.scroll-fleetMouseStep, 0)
			return fleetCmdRender
		}
		return fleetCmdNone
	}
	h := st.hit
	if m.release || !h.on || st.panel != nil || st.batch != nil || st.shipOn() || st.selected() == nil {
		return fleetCmdNone
	}
	switch m.button {
	case mouseWheelUp, mouseWheelDown:
		down := m.button == mouseWheelDown
		if h.inPanel(m.y) {
			if !h.scrolls {
				return fleetCmdNone
			}
			if down {
				st.scroll += fleetMouseStep
			} else {
				st.scroll = max(st.scroll-fleetMouseStep, 0)
			}
			return fleetCmdRender
		}
		if _, ok := h.listItemAt(m.y); !ok {
			return fleetCmdNone
		}
		// What ↑↓ do: one card, stopping at the ends, panel back to its top.
		if down && st.sel < len(st.items)-1 {
			st.sel++
		} else if !down && st.sel > 0 {
			st.sel--
		}
		st.scroll = 0
		return fleetCmdRender
	case mouseLeft:
		i, ok := h.listItemAt(m.y)
		if ok && i == fleetSentToggle {
			return st.toggleSent()
		}
		if !ok || i < 0 || i >= len(st.items) {
			return fleetCmdNone
		}
		if i != st.sel {
			st.sel, st.scroll = i, 0
		}
		return fleetCmdRender
	}
	return fleetCmdNone
}

// attachable reports whether the selected card resolves to exactly one live
// session (fleetCardSession), which is when the view offers a and i/→.
func (st *fleetViewState) attachable() bool {
	it := st.selected()
	return it != nil && st.panel == nil && st.batch == nil && fleetCardSession(it.Card, st.view.Sessions).Tmux != ""
}

// applyAttach takes the attach's outcome once the terminal is back.
func (st *fleetViewState) applyAttach(err error, now time.Time) {
	switch {
	case err == nil:
	case errors.Is(err, errFleetMoved):
		st.setToast(errFleetMoved.Error(), fleetToastWarn, now)
	default:
		st.setToast("attach failed: "+fleetDisplayText(err.Error()), fleetToastErr, now)
	}
}

// applySend takes a finished send job and reports whether to fetch the state
// again now.
func (st *fleetViewState) applySend(r fleetSendResult, now time.Time) (refetch bool) {
	st.sending = false
	label := st.sendLabel
	st.sendLabel = ""
	if r.CheckErr != nil {
		st.setToast("could not re-check the card: "+fleetDisplayText(r.CheckErr.Error()), fleetToastErr, now)
		return false
	}
	if r.Stale {
		st.setToast(fleetToastChanged, fleetToastErr, now)
		return true
	}
	if r.Moved {
		st.setToast(errFleetMoved.Error(), fleetToastWarn, now)
		return true
	}
	msg, kind, refetch := fleetSendToast(r.Out)
	if msg == fleetToastSent && label != "" {
		msg += ": " + label
	}
	st.setToast(msg, kind, now)
	if r.CardID == "" {
		// A plain line: no card records it, so nothing locks, moves on or
		// unlocks, and an earlier card send's locks stay as they are.
		return refetch
	}
	if r.Out.Unclear {
		// The answer may have reached FLEET: lock the card until the next
		// applied state, and fetch that now rather than at the next poll
		// (this overrides the toast table's refetch for Unclear).
		st.unclear = r.CardID
		return true
	}
	if r.Out.Result.OK {
		st.nextAfter = r.CardID
		st.unlocked = ""
	}
	// The server records an OK and a not_submitted answer before it replies.
	if r.Out.Result.OK || r.Out.Result.Code == "not_submitted" {
		st.justSent = r.CardID
	}
	return refetch
}
