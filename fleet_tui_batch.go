package main

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// A on the Fleet view's card list: send FLEET's pick (the lean option R
// sends) on every open card at once, after one confirm panel. The set is
// what R would accept on each card; the job sends the cards one by one
// through the same send path as R, spaced past the server's /fleet/say gap.

// fleetBatchGap is the wait between two sends of one batch: the server's
// /fleet/say refuses a send within fleetSayGap (200 ms) of the last one and
// does not hold card answers for later, so it must stay above fleetSayGap.
const fleetBatchGap = 300 * time.Millisecond

// fleetBatchItem is one card of the batch: the request R would make for it,
// snapshotted when the panel opened, and the names the panel and the result
// toast show (already sanitized view fields).
type fleetBatchItem struct {
	Name   string // the card's ticket, else its title
	Option string // the option's label
	Req    fleetSayRequest
}

// fleetBatchSkip is an open, unanswered card whose lean cannot be sent.
type fleetBatchSkip struct {
	Name, Reason string
}

// fleetBatchPanel is the open A confirm panel.
type fleetBatchPanel struct {
	items    []fleetBatchItem
	skipped  []fleetBatchSkip
	source   string // the opening state's Source; the items' requests carry it too
	openedAt time.Time
	scroll   int
	// seenAll is set once a frame has drawn the last item's line with the
	// title: Enter sends nothing Andy has not had on screen.
	seenAll bool
}

// fleetBatchResult is what the batch job hands back: the items it was given
// and one result per item it tried, in order. A send that stops the batch
// is the last result; the items after it were not tried.
type fleetBatchResult struct {
	Items   []fleetBatchItem
	Results []fleetSendResult
}

// fleetCardName is how the batch panel and toast name a card, on one line.
func fleetCardName(c fleetCardView) string {
	if t := fleetOneLine(c.Ticket); t != "" {
		return t
	}
	return fleetOneLine(c.Title)
}

// fleetLeanSkipReason is the batch panel's short reason why card c's lean
// cannot be sent, "" when it can (fleetLeanRefusal's cases, shorter).
func fleetLeanSkipReason(c fleetCardView) string {
	if c.Lean == "" {
		return "no FLEET pick"
	}
	n := 0
	for _, o := range c.Options {
		if o.Key == c.Lean {
			n++
		}
	}
	switch {
	case n == 0:
		return "pick names no option"
	case n > 1:
		return "pick names two options"
	}
	_, msg := fleetLeanRefusal(c)
	switch {
	case msg == "":
		return ""
	case strings.HasPrefix(msg, "FLEET's pick has nothing"):
		return "pick has nothing to send"
	}
	return "pick is past option 9"
}

// leanBatch is what A would send: every open card in list order that R would
// answer (unanswered, not locked, pickRefusal passes, a card hash, a lean that
// resolves to one sendable option), each with R's request, and the open
// unanswered cards whose lean does not resolve. Answered, locked and
// hash-less cards are left out of both.
func (st *fleetViewState) leanBatch() (items []fleetBatchItem, skipped []fleetBatchSkip) {
	if st.err != "" {
		return nil, nil
	}
	for i := range st.items {
		it := &st.items[i]
		if !fleetItemOpen(*it) {
			continue
		}
		if _, _, blocked := st.pickRefusal(it); blocked {
			continue
		}
		name := fleetCardName(it.Card)
		opt, msg := fleetLeanRefusal(it.Card)
		if msg != "" {
			skipped = append(skipped, fleetBatchSkip{Name: name, Reason: fleetLeanSkipReason(it.Card)})
			continue
		}
		items = append(items, fleetBatchItem{
			Name:   name,
			Option: fleetOneLine(it.Card.Options[opt].Label),
			Req:    fleetOptionRequest(*it, opt, st.view.CardHashes[it.Card.ID], st.view.Source, "", false),
		})
	}
	return items, skipped
}

// batchPickable reports whether A would open its panel with a card to send,
// which is when the key help offers it.
func (st *fleetViewState) batchPickable() bool {
	if !st.loaded || len(st.view.Ambiguous) > 0 || !st.view.Fleet.Alive ||
		st.panel != nil || st.batch != nil || st.clarify != nil || st.shipOn() {
		return false
	}
	items, _ := st.leanBatch()
	return len(items) > 0
}

// openBatch is A: open the confirm panel over the cards leanBatch finds, or
// say there is nothing to send.
func (st *fleetViewState) openBatch(now time.Time) fleetCmd {
	if st.err != "" || !st.loaded || len(st.view.Ambiguous) > 0 || !st.view.Fleet.Alive || st.sending {
		return fleetCmdNone
	}
	items, skipped := st.leanBatch()
	if len(items) == 0 {
		msg := "no FLEET picks to send"
		if len(skipped) > 0 {
			msg += fmt.Sprintf(" · %d skipped", len(skipped))
		}
		st.setToast(msg, fleetToastInfo, now)
		return fleetCmdRender
	}
	st.batch = &fleetBatchPanel{items: items, skipped: skipped, source: st.view.Source, openedAt: now}
	return fleetCmdRender
}

// handleBatchKey is handleKey while the A panel is open. Enter has the
// option panel's arming: nothing for fleetArmDelay after the panel opened,
// and never in a paste. It also sends nothing until a frame has drawn every
// card line (seenAll): a panel too short for them is scrolled first.
func (st *fleetViewState) handleBatchKey(k string, inBatch bool, now time.Time) fleetCmd {
	b := st.batch
	switch k {
	case KeyEsc, "q", "Q", "\x03":
		st.batch = nil
		return fleetCmdRender
	case KeyPageUp:
		b.scroll = max(b.scroll-st.pageStep(), 0)
		return fleetCmdRender
	case KeyPageDown:
		b.scroll += st.pageStep()
		return fleetCmdRender
	case KeyEnter:
		if inBatch || now.Before(b.openedAt.Add(fleetArmDelay)) {
			return fleetCmdNone
		}
		if !b.seenAll {
			st.setToast(fmt.Sprintf("scroll to see all %d cards (PgDn)", len(b.items)), fleetToastWarn, now)
			return fleetCmdRender
		}
		st.batchSend = b.items
		st.batch = nil
		st.sending = true
		st.setToast(fmt.Sprintf("sending %d answers…", len(b.items)), fleetToastInfo, now)
		return fleetCmdSendBatch
	}
	return fleetCmdNone
}

// fleetBatchJob sends items in order through send (fleetSendVia: a state
// re-read and the Stale check per card, pinned to the request's Source),
// sleeping fleetBatchGap between two sends. It stops after a send that says
// the rest would fail or must not go: FLEET moved, the card re-check failed,
// the result is unknown, the token was rejected, the text was typed but not
// submitted (FLEET's box now holds it), or the server refused for a reason
// that is about FLEET, not the card (fleetBatchStopCodes). A card-level
// refusal (card changed or gone, already answered, ...) is reported and the
// rest continue.
func fleetBatchJob(items []fleetBatchItem, send func(fleetSayRequest) fleetSendResult, sleep func(time.Duration)) fleetBatchResult {
	out := fleetBatchResult{Items: items}
	for i, it := range items {
		if i > 0 {
			sleep(fleetBatchGap)
		}
		r := send(it.Req)
		out.Results = append(out.Results, r)
		if fleetBatchStops(r) {
			break
		}
	}
	return out
}

func fleetBatchStops(r fleetSendResult) bool {
	return r.Moved || r.CheckErr != nil || r.Out.Unclear || r.Out.Status == 401 ||
		fleetBatchStopCodes[r.Out.Result.Code]
}

// fleetBatchStopCodes are the /fleet/say refusals that would refuse the next
// card too: FLEET's pane, FLEET itself, or the send gate.
var fleetBatchStopCodes = map[string]bool{
	"not_submitted": true,
	"dialog":        true,
	"input_busy":    true,
	"pane_mode":     true,
	"no_pane":       true,
	"busy":          true,
	"send_failed":   true,
	"not_live":      true,
	"ambiguous":     true,
	"rate_limited":  true,
}

// fleetBatchReason is a failed batch send's reason in the result toast.
func fleetBatchReason(r fleetSendResult) string {
	switch {
	case r.CheckErr != nil:
		return "could not re-check the card"
	case r.Stale:
		return "card changed"
	case r.Moved:
		return errFleetMoved.Error()
	}
	msg, _, _ := fleetSendToast(r.Out)
	if msg == fleetToastChanged {
		return "card changed"
	}
	return msg
}

// applyBatch takes a finished batch job: each answer that reached FLEET locks
// its card as a single send's does, an unknown result locks its card as
// unclear, and the toast says "sent N of M" with the first failure. It always
// asks for a fresh state.
func (st *fleetViewState) applyBatch(r fleetBatchResult, now time.Time) (refetch bool) {
	st.sending = false
	selID, _ := st.selectedIdentity()
	sent, failure := 0, ""
	for i, res := range r.Results {
		id := r.Items[i].Req.CardID
		ok := res.CheckErr == nil && !res.Stale && !res.Moved && !res.Out.Unclear &&
			res.Out.Status/100 == 2 && res.Out.Result.OK
		if ok {
			sent++
			if id == selID {
				st.nextAfter = id
			}
		} else if failure == "" {
			failure = r.Items[i].Name + ": " + fleetBatchReason(res)
		}
		if res.CheckErr != nil || res.Stale || res.Moved {
			continue
		}
		if res.Out.Unclear {
			st.unclear = id
			continue
		}
		// The server records an OK and a not_submitted answer before it replies.
		if res.Out.Result.OK || res.Out.Result.Code == "not_submitted" {
			if st.batchSent == nil {
				st.batchSent = map[string]bool{}
			}
			st.batchSent[id] = true
		}
	}
	msg := fmt.Sprintf("sent %d of %d", sent, len(r.Items))
	kind := fleetToastInfo
	if failure != "" || sent < len(r.Items) {
		kind = fleetToastWarn
	}
	if failure != "" {
		msg += " · " + failure
	}
	if left := len(r.Items) - len(r.Results); left > 0 {
		msg += fmt.Sprintf(" · %d not tried", left)
	}
	st.setToast(msg, kind, now)
	return true
}

// batchCloseReason is why a new state closes the open A panel, "" when it
// stays: FLEET gone, ambiguous or on another host, or a card it lists no
// longer asked with its hash or answered since (the option panel's rule).
// The panel never closes under a running job, whose own re-checks decide.
func (st *fleetViewState) batchCloseReason(v fleetStateView, err error) string {
	b := st.batch
	if b == nil || st.sending {
		return ""
	}
	switch {
	case err != nil || len(v.Ambiguous) > 0 || !v.Fleet.Alive:
		return "FLEET is not answering — FLEET's picks cancelled"
	case v.Source != b.source:
		return errFleetMoved.Error()
	}
	for _, it := range b.items {
		id := it.Req.CardID
		if !fleetCardStillAsked(v, id, it.Req.CardHash) {
			return "a card changed — press A again"
		}
		if _, answered := v.Answered[id]; answered {
			return "a card was answered — press A again"
		}
	}
	return ""
}

// fleetBatchPanelLines is the A confirm panel in h rows (h < 0: all of it):
// the title pinned on the first row, the key line on the last, and between
// them one line per card then the skipped cards, which scroll (PgUp/PgDn,
// b.scroll). It sets b.seenAll once the window has shown the last card line;
// with no room for the title, a line and the key line it never does.
func fleetBatchPanelLines(b *fleetBatchPanel, h int, now time.Time) []string {
	n := len(b.items)
	noun := "cards"
	if n == 1 {
		noun = "card"
	}
	title := bold(fmt.Sprintf("Send FLEET's pick on %d %s?", n, noun))
	var lines []string
	for _, it := range b.items {
		lines = append(lines, "  "+it.Name+" → "+it.Option)
	}
	if len(b.skipped) > 0 {
		lines = append(lines, "", "Skipped:")
		for _, s := range b.skipped {
			lines = append(lines, dim("  "+s.Name+" — "+s.Reason))
		}
	}
	keys := "Enter send all"
	if arm := b.openedAt.Add(fleetArmDelay); now.Before(arm) {
		tenths := math.Ceil(float64(arm.Sub(now)) / float64(100*time.Millisecond))
		keys += fmt.Sprintf(" (ready in %.1f s)", tenths/10)
	}
	keyLine := dim(keys + " · Esc/q cancel")
	switch {
	case h < 0:
		b.seenAll = true
		return append(append([]string{title}, lines...), "", keyLine)
	case h <= 0:
		return nil
	case h == 1:
		return []string{keyLine}
	case h == 2:
		return []string{title, keyLine}
	}
	win := h - 2 // between the title and the key line
	spacer := win >= 4 && len(lines) < win
	if spacer {
		win-- // a blank line above the key line when everything fits anyway
	}
	body, scroll, end := fleetPanelWindowSpan(lines, win, b.scroll)
	b.scroll = scroll
	if end >= n {
		b.seenAll = true
	}
	out := append([]string{title}, body...)
	if spacer {
		out = append(out, "")
	}
	return append(out, keyLine)
}
