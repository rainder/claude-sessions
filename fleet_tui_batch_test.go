package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// fleetBatchCard is fleetTestCard(id, kind) with its own ticket and lean.
func fleetBatchCard(id, kind, lean string) fleetCardView {
	c := fleetTestCard(id, kind)
	c.Ticket = "DR-" + id
	c.Lean = lean
	return c
}

// fleetBatchView has two sendable cards (b APPROVE, a DECIDE), two skipped
// ones (c no lean, d lean names no option) and FLEET on ws.
func fleetBatchView() fleetStateView {
	v := fleetTestView(
		fleetBatchCard("a", "needs-you", "not-yet"),
		fleetBatchCard("b", "explicit-yes", "yes"),
		fleetBatchCard("c", "needs-you", ""),
		fleetBatchCard("d", "needs-you", "maybe"),
	)
	v.Source = "http://ws:8765"
	return v
}

func fleetBatchNames(items []fleetBatchItem) []string {
	var out []string
	for _, it := range items {
		out = append(out, it.Name+"→"+it.Option)
	}
	return out
}

func TestFleetLeanBatchSet(t *testing.T) {
	now := time.Unix(1000, 0)
	tenth := fleetBatchCard("g", "needs-you", "k9")
	for i := len(tenth.Options); i < 10; i++ {
		tenth.Options = append(tenth.Options, fleetOptionView{Key: fmt.Sprintf("k%d", i), Label: "L", Send: "S"})
	}
	two := fleetBatchCard("e", "needs-you", "yes")
	two.Options[1].Key = "yes"
	noSend := fleetBatchCard("f", "needs-you", "not-yet")
	noSend.Options[1].Send = ""
	untitled := fleetBatchCard("t", "needs-you", "yes")
	untitled.Ticket, untitled.Source = "", "ticket"
	v := fleetTestView(
		fleetBatchCard("a", "needs-you", "not-yet"),
		fleetBatchCard("b", "explicit-yes", "yes"),
		fleetBatchCard("c", "needs-you", ""),
		fleetBatchCard("d", "needs-you", "maybe"),
		two, noSend, tenth,
		fleetBatchCard("h", "needs-you", "yes"), // answered
		fleetBatchCard("i", "needs-you", "yes"), // justSent
		fleetBatchCard("j", "needs-you", "yes"), // unclear
		fleetBatchCard("k", "needs-you", "yes"), // no card hash
		fleetBatchCard("l", "needs-you", "yes"), // an earlier batch reached it
		untitled,
	)
	v.Source = "http://ws:8765"
	v.Answered["h"] = fleetAnswerWith(fleetAttemptUnconfirmed)
	delete(v.CardHashes, "k")
	st := fleetTestState(v, now)
	st.justSent, st.unclear, st.batchSent = "i", "j", map[string]bool{"l": true}

	items, skipped := st.leanBatch()
	if got, want := strings.Join(fleetBatchNames(items), ","), "DR-b→Merge now,DR-a→Hold,card t→Merge now"; got != want {
		t.Fatalf("items = %q, want %q", got, want)
	}
	var reasons []string
	for _, s := range skipped {
		reasons = append(reasons, s.Name+": "+s.Reason)
	}
	want := []string{
		"DR-c: no FLEET pick",
		"DR-d: pick names no option",
		"DR-e: pick names two options",
		"DR-f: pick has nothing to send",
		"DR-g: pick is past option 9",
	}
	if strings.Join(reasons, "|") != strings.Join(want, "|") {
		t.Fatalf("skipped = %q\nwant %q", reasons, want)
	}

	// Each request is the one R makes on that card.
	for _, it := range items {
		rs := fleetTestState(v, now)
		rs.sel = fleetItemIndex(rs.items, it.Req.CardID)
		fleetDrawn(rs, now)
		if cmd := rs.handleKey("R", false, now.Add(fleetLeanPickDelay)); cmd != fleetCmdSend {
			t.Fatalf("R on %s: cmd = %v", it.Req.CardID, cmd)
		}
		if *rs.send != it.Req {
			t.Fatalf("%s: batch request %+v, R sends %+v", it.Req.CardID, it.Req, *rs.send)
		}
	}

	t.Run("FLEET not running", func(t *testing.T) {
		v := fleetBatchView()
		v.Fleet.Alive = false
		st := fleetTestState(v, now)
		if cmd := st.handleKey("A", false, now); cmd != fleetCmdNone || st.batch != nil || st.toast != "" {
			t.Fatalf("cmd = %v batch = %v toast = %q", cmd, st.batch, st.toast)
		}
	})
}

func TestFleetBatchNothingToSend(t *testing.T) {
	now := time.Unix(1000, 0)
	t.Run("skipped only", func(t *testing.T) {
		st := fleetTestState(fleetTestView(fleetBatchCard("c", "needs-you", ""), fleetBatchCard("d", "needs-you", "maybe")), now)
		if cmd := st.handleKey("A", false, now); cmd != fleetCmdRender || st.batch != nil {
			t.Fatalf("cmd = %v batch = %v", cmd, st.batch)
		}
		if st.toast != "no FLEET picks to send · 2 skipped" {
			t.Fatalf("toast = %q", st.toast)
		}
	})
	t.Run("answered only", func(t *testing.T) {
		v := fleetTestView(fleetBatchCard("a", "needs-you", "yes"), fleetBatchCard("b", "needs-you", "yes"))
		v.Answered["a"] = fleetAnswerWith(fleetAttemptUnconfirmed)
		st := fleetTestState(v, now)
		st.justSent = "b"
		if cmd := st.handleKey("A", false, now); cmd != fleetCmdRender || st.batch != nil || st.toast != "no FLEET picks to send" {
			t.Fatalf("cmd = %v batch = %v toast = %q", cmd, st.batch, st.toast)
		}
	})
}

func TestFleetBatchPanelKeys(t *testing.T) {
	now := time.Unix(1000, 0)
	open := func() *fleetViewState {
		st := fleetTestState(fleetBatchView(), now)
		if cmd := st.handleKey("A", false, now); cmd != fleetCmdRender || st.batch == nil {
			t.Fatalf("A: cmd = %v batch = %v", cmd, st.batch)
		}
		renderFleetView(st, 120, 40, now) // every card line on screen
		return st
	}

	t.Run("arm delay and paste", func(t *testing.T) {
		st := open()
		if cmd := st.handleKey(KeyEnter, false, now.Add(fleetArmDelay-time.Millisecond)); cmd != fleetCmdNone || st.batch == nil || st.sending {
			t.Fatalf("Enter before arm: cmd = %v", cmd)
		}
		if cmd := st.handleKey(KeyEnter, true, now.Add(time.Second)); cmd != fleetCmdNone || st.batch == nil || st.sending {
			t.Fatalf("Enter in a paste: cmd = %v", cmd)
		}
		// The arm keeps the loop's wait short enough to redraw the countdown.
		if d := fleetLoopTimeout(st, time.Time{}, now); d != fleetArmDelay {
			t.Fatalf("loop timeout = %v, want %v", d, fleetArmDelay)
		}
		if cmd := st.handleKey(KeyEnter, false, now.Add(fleetArmDelay)); cmd != fleetCmdSendBatch {
			t.Fatalf("Enter after arm: cmd = %v", cmd)
		}
		if st.batch != nil || !st.sending || len(st.batchSend) != 2 {
			t.Fatalf("batch = %v sending = %v batchSend = %v", st.batch, st.sending, st.batchSend)
		}
		for _, it := range st.batchSend {
			if it.Req.Source != "http://ws:8765" || it.Req.CardHash != "h-"+it.Req.CardID || it.Req.Correction {
				t.Fatalf("request %+v", it.Req)
			}
		}
	})

	for _, k := range []string{KeyEsc, "q", "\x03"} {
		t.Run(fmt.Sprintf("cancel %q", k), func(t *testing.T) {
			st := open()
			if cmd := st.handleKey(k, false, now.Add(time.Second)); cmd != fleetCmdRender || st.batch != nil || st.sending || st.batchSend != nil {
				t.Fatalf("cmd = %v batch = %v sending = %v", cmd, st.batch, st.sending)
			}
		})
	}

	t.Run("other keys do nothing", func(t *testing.T) {
		st := open()
		for _, k := range []string{"1", "R", "A", "x", "c", "o", "a", "k", KeyDown} {
			if cmd := st.handleKey(k, false, now.Add(time.Second)); cmd != fleetCmdNone || st.batch == nil || st.panel != nil || st.sending {
				t.Fatalf("%q: cmd = %v batch = %v panel = %v", k, cmd, st.batch, st.panel)
			}
		}
	})

	t.Run("mouse ignored", func(t *testing.T) {
		st := open()
		renderFleetView(st, 120, 40, now)
		sel := st.sel
		for _, m := range []mouseEvent{{button: mouseWheelDown, y: 4}, {button: mouseLeft, y: 4}, {button: mouseWheelUp, y: 30}} {
			if cmd := st.handleMouse(m); cmd != fleetCmdNone || st.sel != sel {
				t.Fatalf("%+v: cmd = %v sel = %d", m, cmd, st.sel)
			}
		}
	})

	closes := []struct {
		name, toast string
		v           func() fleetStateView
		err         error
	}{
		{"token rejected", "FLEET is not answering — FLEET's picks cancelled", fleetBatchView, errFleetUnauthorized},
		{"ambiguous", "FLEET is not answering — FLEET's picks cancelled", func() fleetStateView {
			v := fleetBatchView()
			v.Ambiguous = []string{"x", "y"}
			return v
		}, nil},
		{"not alive", "FLEET is not answering — FLEET's picks cancelled", func() fleetStateView {
			v := fleetBatchView()
			v.Fleet.Alive = false
			return v
		}, nil},
		{"source moved", errFleetMoved.Error(), func() fleetStateView {
			v := fleetBatchView()
			v.Source = "http://other:8765"
			return v
		}, nil},
		{"hash moved", "a card changed — press A again", func() fleetStateView {
			v := fleetBatchView()
			v.CardHashes["a"] = "h-a2"
			return v
		}, nil},
		{"card gone", "a card changed — press A again", func() fleetStateView {
			v := fleetBatchView()
			v.Cards = v.Cards[1:]
			return v
		}, nil},
		{"answered", "a card was answered — press A again", func() fleetStateView {
			v := fleetBatchView()
			v.Answered["b"] = fleetAnswerWith(fleetAttemptSent)
			return v
		}, nil},
	}
	for _, tc := range closes {
		t.Run("a new state closes the panel: "+tc.name, func(t *testing.T) {
			st := open()
			st.applyState(tc.v(), tc.err, now)
			if st.batch != nil || st.toast != tc.toast || st.toastKind != fleetToastWarn {
				t.Fatalf("batch = %v toast = %q kind = %v", st.batch, st.toast, st.toastKind)
			}
		})
	}

	t.Run("an unchanged state keeps the panel", func(t *testing.T) {
		st := open()
		v := fleetBatchView()
		v.Answered["c"] = fleetAnswerWith(fleetAttemptSent) // a skipped card
		st.applyState(v, nil, now)
		if st.batch == nil || st.toast != "" {
			t.Fatalf("batch = %v toast = %q", st.batch, st.toast)
		}
	})

	t.Run("a failed poll keeps the panel", func(t *testing.T) {
		st := open()
		st.applyState(fleetStateView{}, errors.New("down"), now)
		if st.batch == nil || st.toast != "" {
			t.Fatalf("batch = %v toast = %q", st.batch, st.toast)
		}
	})

	t.Run("a running job is never closed under", func(t *testing.T) {
		st := open()
		st.sending = true // what the job's own re-checks cover
		st.applyState(fleetBatchView(), errors.New("down"), now)
		if st.batch == nil {
			t.Fatal("closed while sending")
		}
	})
}

func TestFleetBatchEnterNeedsEveryCardSeen(t *testing.T) {
	now := time.Unix(1000, 0)
	at := now.Add(time.Second)
	var cards []fleetCardView
	for i := range 12 {
		cards = append(cards, fleetBatchCard(fmt.Sprintf("%02d", i), "needs-you", "yes"))
	}
	open := func() *fleetViewState {
		st := fleetTestState(fleetTestView(cards...), now)
		st.handleKey("A", false, now)
		return st
	}

	t.Run("not drawn", func(t *testing.T) {
		st := open()
		if cmd := st.handleKey(KeyEnter, false, at); cmd != fleetCmdRender || st.sending || st.batch == nil {
			t.Fatalf("cmd = %v sending = %v", cmd, st.sending)
		}
		if st.toast != "scroll to see all 12 cards (PgDn)" || st.toastKind != fleetToastWarn {
			t.Fatalf("toast = %q", st.toast)
		}
	})

	t.Run("short panel, then scrolled", func(t *testing.T) {
		st := open()
		// 12 cards in a 20-row terminal: the panel cannot show them all.
		frame := stripANSI(renderFleetView(st, 100, 20, at))
		if !strings.Contains(frame, "Send FLEET's pick on 12 cards?") {
			t.Fatalf("title not pinned:\n%s", frame)
		}
		if st.batch.seenAll {
			t.Fatal("seenAll with cards below the window")
		}
		if cmd := st.handleKey(KeyEnter, false, at); cmd == fleetCmdSendBatch {
			t.Fatal("sent cards the panel never showed")
		}
		for !st.batch.seenAll {
			if st.handleKey(KeyPageDown, false, at); st.batch.scroll > 100 {
				t.Fatal("never reached the last card")
			}
			frame = stripANSI(renderFleetView(st, 100, 20, at))
			if !strings.Contains(frame, "Send FLEET's pick on 12 cards?") {
				t.Fatalf("title scrolled away:\n%s", frame)
			}
		}
		if !strings.Contains(frame, "DR-11 → Merge now") {
			t.Fatalf("seenAll without the last card:\n%s", frame)
		}
		// Scrolling back up keeps the consent.
		st.handleKey(KeyPageUp, false, at)
		renderFleetView(st, 100, 20, at)
		if cmd := st.handleKey(KeyEnter, false, at); cmd != fleetCmdSendBatch || len(st.batchSend) != 12 {
			t.Fatalf("cmd = %v batchSend = %d", cmd, len(st.batchSend))
		}
	})

	for _, h := range []int{1, 2} {
		t.Run(fmt.Sprintf("panel of %d rows", h), func(t *testing.T) {
			st := fleetTestState(fleetTestView(cards[0]), now)
			st.handleKey("A", false, now)
			for range 3 {
				fleetBatchPanelLines(st.batch, h, at)
				st.handleKey(KeyPageDown, false, at)
			}
			if st.batch.seenAll {
				t.Fatal("seenAll with no room for a card line")
			}
			if cmd := st.handleKey(KeyEnter, false, at); cmd == fleetCmdSendBatch {
				t.Fatal("sent from a panel with no card line")
			}
		})
	}

	t.Run("title and one line", func(t *testing.T) {
		st := fleetTestState(fleetTestView(cards[0]), now)
		st.handleKey("A", false, now)
		lines := fleetBatchPanelLines(st.batch, 3, at)
		if len(lines) != 3 || !st.batch.seenAll || !strings.Contains(stripANSI(lines[1]), "DR-00 → Merge now") {
			t.Fatalf("lines = %q seenAll = %v", lines, st.batch.seenAll)
		}
	})
}

func TestFleetBatchPanelLines(t *testing.T) {
	now := time.Unix(1000, 0)
	st := fleetTestState(fleetBatchView(), now)
	st.handleKey("A", false, now)

	frame := stripANSI(renderFleetView(st, 100, 40, now))
	for _, want := range []string{
		"Send FLEET's pick on 2 cards?",
		"DR-b → Merge now",
		"DR-a → Hold",
		"Skipped:",
		"DR-c — no FLEET pick",
		"DR-d — pick names no option",
		"Enter send all (ready in 0.4 s) · Esc/q cancel",
	} {
		if !strings.Contains(frame, want) {
			t.Errorf("frame lacks %q:\n%s", want, frame)
		}
	}
	if strings.Index(frame, "DR-b → Merge now") > strings.Index(frame, "DR-a → Hold") {
		t.Error("cards not in list order")
	}
	frame = stripANSI(renderFleetView(st, 100, 40, now.Add(fleetArmDelay)))
	if !strings.Contains(frame, "Enter send all · Esc/q cancel") {
		t.Errorf("armed frame:\n%s", frame)
	}
	if st.drawn.id != "" {
		t.Error("the A panel counted as drawing a card for R")
	}

	t.Run("one card", func(t *testing.T) {
		st := fleetTestState(fleetTestView(fleetBatchCard("a", "needs-you", "yes")), now)
		st.handleKey("A", false, now)
		lines := fleetBatchPanelLines(st.batch, -1, now.Add(time.Second))
		if stripANSI(lines[0]) != "Send FLEET's pick on 1 card?" || strings.Contains(strings.Join(lines, "\n"), "Skipped") {
			t.Fatalf("lines = %q", lines)
		}
	})

	t.Run("scrolls with the key line pinned", func(t *testing.T) {
		var cards []fleetCardView
		for i := range 12 {
			cards = append(cards, fleetBatchCard(fmt.Sprintf("%02d", i), "needs-you", "yes"))
		}
		st := fleetTestState(fleetTestView(cards...), now)
		st.handleKey("A", false, now)
		at := now.Add(time.Second)
		const h = 6
		top := fleetBatchPanelLines(st.batch, h, at)
		if len(top) != h || stripANSI(top[0]) != "Send FLEET's pick on 12 cards?" ||
			stripANSI(top[h-1]) != "Enter send all · Esc/q cancel" || !strings.Contains(stripANSI(top[h-2]), "↓ more") {
			t.Fatalf("top = %q", top)
		}
		st.panelRows = h
		st.handleKey(KeyPageDown, false, at)
		st.handleKey(KeyPageDown, false, at)
		st.handleKey(KeyPageDown, false, at)
		st.handleKey(KeyPageDown, false, at)
		down := fleetBatchPanelLines(st.batch, h, at)
		if len(down) != h || stripANSI(down[0]) != "Send FLEET's pick on 12 cards?" ||
			stripANSI(down[h-1]) != "Enter send all · Esc/q cancel" || !strings.Contains(stripANSI(down[1]), "↑ more") {
			t.Fatalf("scrolled = %q", down)
		}
		if !strings.Contains(stripANSI(down[h-2]), "DR-11") {
			t.Fatalf("the last card is not reachable: %q", down)
		}
		st.handleKey(KeyPageUp, false, at)
		st.handleKey(KeyPageUp, false, at)
		st.handleKey(KeyPageUp, false, at)
		if st.batch.scroll != 0 {
			t.Fatalf("scroll = %d after PgUp", st.batch.scroll)
		}
	})
}

func fleetBatchItems(ids ...string) []fleetBatchItem {
	var out []fleetBatchItem
	for _, id := range ids {
		out = append(out, fleetBatchItem{Name: "DR-" + id, Option: "Merge now",
			Req: fleetSayRequest{Source: "http://ws:8765", Text: "Merge now", CardID: id, CardHash: "h-" + id, OptionKey: "yes"}})
	}
	return out
}

func fleetOK(id string) fleetSendResult {
	return fleetSendResult{CardID: id, Out: fleetSayOutcome{Status: 200, Result: fleetSayResult{OK: true}}}
}

func fleetBatchABC() fleetStateView {
	return fleetTestView(fleetBatchCard("a", "needs-you", "yes"), fleetBatchCard("b", "needs-you", "yes"), fleetBatchCard("c", "needs-you", "yes"))
}

// fleetBatchServer answers a SayBatch with o, giving every request the same
// per-answer result when per is set, and records each call.
type fleetBatchServer struct {
	calls [][]fleetSayRequest
	o     fleetSayBatchOutcome
	per   map[string]fleetSayResult // per card id; others OK
}

func (f *fleetBatchServer) say(reqs []fleetSayRequest) fleetSayBatchOutcome {
	f.calls = append(f.calls, reqs)
	o := f.o
	if o.Status == 0 && !o.Unclear {
		o = fleetSayBatchOutcome{fleetSayOutcome: fleetSayOutcome{Status: 200, Result: fleetSayResult{OK: true}}}
		for _, r := range reqs {
			res, ok := f.per[r.CardID]
			if !ok {
				res = fleetSayResult{OK: true}
			}
			o.Results = append(o.Results, res)
		}
	}
	return o
}

func fleetReqIDs(reqs []fleetSayRequest) string {
	var ids []string
	for _, r := range reqs {
		ids = append(ids, r.CardID)
	}
	return strings.Join(ids, ",")
}

func TestFleetBatchJob(t *testing.T) {
	start := time.Unix(1000, 0)
	apply := func(res fleetBatchResult) *fleetViewState {
		st := fleetTestState(fleetBatchABC(), start)
		st.sending = true
		if !st.applyBatch(res, start) {
			t.Fatal("no refetch")
		}
		if st.sending {
			t.Fatal("still sending")
		}
		return st
	}

	t.Run("one call carries every answer", func(t *testing.T) {
		srv := &fleetBatchServer{}
		res := fleetBatchJob(fleetBatchItems("a", "b", "c"), fleetBatchABC(), srv.say)
		if len(srv.calls) != 1 || fleetReqIDs(srv.calls[0]) != "a,b,c" || len(res.Results) != 3 {
			t.Fatalf("calls %+v, %d results", srv.calls, len(res.Results))
		}
		st := apply(res)
		if st.toast != "sent 3 of 3" || st.toastKind != fleetToastInfo || len(st.batchSent) != 3 {
			t.Fatalf("toast = %q batchSent = %v", st.toast, st.batchSent)
		}
	})

	t.Run("changed and answered cards stay out of the message", func(t *testing.T) {
		v := fleetBatchABC()
		v.CardHashes["b"] = "moved"
		v.Answered["c"] = fleetAnswerWith(fleetAttemptSent)
		srv := &fleetBatchServer{}
		res := fleetBatchJob(fleetBatchItems("a", "b", "c"), v, srv.say)
		if len(srv.calls) != 1 || fleetReqIDs(srv.calls[0]) != "a" {
			t.Fatalf("calls %+v", srv.calls)
		}
		if !res.Results[1].Stale || res.Results[2].Out.Result.Code != "already_answered" {
			t.Fatalf("results %+v", res.Results)
		}
		st := apply(res)
		if st.toast != "sent 1 of 3 · DR-b: card changed" || st.toastKind != fleetToastWarn {
			t.Fatalf("toast = %q", st.toast)
		}
		if !st.batchSent["a"] || st.batchSent["b"] || st.batchSent["c"] {
			t.Fatalf("batchSent = %v", st.batchSent)
		}
	})

	t.Run("nothing left to send makes no call", func(t *testing.T) {
		srv := &fleetBatchServer{}
		res := fleetBatchJob(fleetBatchItems("a"), fleetTestView(), srv.say)
		if len(srv.calls) != 0 || !res.Results[0].Stale {
			t.Fatalf("calls %d results %+v", len(srv.calls), res.Results)
		}
	})

	t.Run("a card refused by the server, the rest sent", func(t *testing.T) {
		for _, code := range []string{"already_answered", "card_gone", "card_changed"} {
			srv := &fleetBatchServer{per: map[string]fleetSayResult{"b": {Code: code}}}
			st := apply(fleetBatchJob(fleetBatchItems("a", "b", "c"), fleetBatchABC(), srv.say))
			if !strings.HasPrefix(st.toast, "sent 2 of 3 · DR-b: ") {
				t.Fatalf("%s: toast = %q", code, st.toast)
			}
			if !st.batchSent["a"] || st.batchSent["b"] || !st.batchSent["c"] {
				t.Fatalf("%s: batchSent = %v", code, st.batchSent)
			}
		}
	})

	t.Run("not submitted locks every typed card", func(t *testing.T) {
		ns := fleetSayResult{Code: "not_submitted"}
		srv := &fleetBatchServer{per: map[string]fleetSayResult{"a": ns, "b": ns, "c": ns}}
		st := apply(fleetBatchJob(fleetBatchItems("a", "b", "c"), fleetBatchABC(), srv.say))
		if st.toast != "sent 0 of 3 · DR-a: typed but not submitted — check FLEET's pane" || len(st.batchSent) != 3 {
			t.Fatalf("toast = %q batchSent = %v", st.toast, st.batchSent)
		}
	})

	t.Run("FLEET refusal locks nothing", func(t *testing.T) {
		busy := fleetSayResult{Code: "busy", Error: "FLEET is busy."}
		srv := &fleetBatchServer{per: map[string]fleetSayResult{"a": busy, "b": busy, "c": busy}}
		st := apply(fleetBatchJob(fleetBatchItems("a", "b", "c"), fleetBatchABC(), srv.say))
		if st.toast != "sent 0 of 3 · DR-a: FLEET is busy." || len(st.batchSent) != 0 || len(st.unclearBatch) != 0 {
			t.Fatalf("toast = %q batchSent = %v", st.toast, st.batchSent)
		}
	})

	whole := []struct {
		name  string
		o     fleetSayBatchOutcome
		toast string
	}{
		{"unclear", fleetSayBatchOutcome{fleetSayOutcome: fleetSayOutcome{Unclear: true}}, "sent 0 of 3 · DR-a: " + fleetToastUnclear},
		{"token rejected", fleetSayBatchOutcome{fleetSayOutcome: fleetSayOutcome{Status: 401}}, "sent 0 of 3 · DR-a: " + fleetToastTokenBad},
		{"old server", fleetSayBatchOutcome{fleetSayOutcome: fleetSayOutcome{Status: 404, Body: "404 page not found"}}, "sent 0 of 3 · DR-a: FLEET's server is too old for A — update it"},
		{"bad request", fleetSayBatchOutcome{fleetSayOutcome: fleetSayOutcome{Status: 400, Body: "bad answers"}}, "sent 0 of 3 · DR-a: bad answers"},
	}
	for _, tc := range whole {
		t.Run(tc.name+" reaches every card", func(t *testing.T) {
			srv := &fleetBatchServer{o: tc.o}
			st := apply(fleetBatchJob(fleetBatchItems("a", "b", "c"), fleetBatchABC(), srv.say))
			if st.toast != tc.toast || len(st.batchSent) != 0 {
				t.Fatalf("toast = %q, want %q; batchSent = %v", st.toast, tc.toast, st.batchSent)
			}
			if want := tc.name == "unclear"; want != (len(st.unclearBatch) == 3) {
				t.Fatalf("unclearBatch = %v", st.unclearBatch)
			}
		})
	}

	t.Run("failure before the send", func(t *testing.T) {
		for _, r := range []fleetSendResult{{Moved: true}, {CheckErr: errors.New("down")}} {
			res := fleetBatchAll(fleetBatchItems("a", "b"), r)
			if len(res.Results) != 2 || res.Results[1].CardID != "b" {
				t.Fatalf("results %+v", res.Results)
			}
			st := apply(res)
			if !strings.HasPrefix(st.toast, "sent 0 of 2 · DR-a: ") || len(st.batchSent) != 0 {
				t.Fatalf("toast = %q", st.toast)
			}
		}
	})
}

// An unclear batch locks each of its cards like an unclear single send,
// until the next state decides.
func TestFleetBatchUnclearLocksUntilState(t *testing.T) {
	now := time.Unix(1000, 0)
	v := fleetBatchABC()
	st := fleetTestState(v, now)
	srv := &fleetBatchServer{o: fleetSayBatchOutcome{fleetSayOutcome: fleetSayOutcome{Unclear: true}}}
	st.applyBatch(fleetBatchJob(fleetBatchItems("a", "b"), v, srv.say), now)
	for _, id := range []string{"a", "b"} {
		it := &st.items[fleetItemIndex(st.items, id)]
		if msg, _, blocked := st.pickRefusal(it); !blocked || !strings.HasPrefix(msg, "delivery not confirmed") {
			t.Fatalf("%s: blocked = %v msg = %q", id, blocked, msg)
		}
	}
	st.applyState(v, nil, now)
	if len(st.unclearBatch) != 0 {
		t.Fatalf("unclearBatch = %v after a state", st.unclearBatch)
	}
}

func TestFleetBatchSentLocks(t *testing.T) {
	now := time.Unix(1000, 0)
	v := fleetBatchView()
	st := fleetTestState(v, now)
	st.sel = fleetItemIndex(st.items, "b")
	st.applyBatch(fleetBatchResult{Items: fleetBatchItems("b", "a"), Results: []fleetSendResult{fleetOK("b"), fleetOK("a")}}, now)
	if st.nextAfter != "b" {
		t.Fatalf("nextAfter = %q, want the selected sent card", st.nextAfter)
	}

	// A poll read before the answers landed: both stay locked.
	st.applyState(v, nil, now)
	for _, id := range []string{"a", "b"} {
		it := &st.items[fleetItemIndex(st.items, id)]
		if msg, _, blocked := st.pickRefusal(it); !blocked || msg != "sent — waiting for FLEET" {
			t.Fatalf("%s: blocked = %v msg = %q", id, blocked, msg)
		}
	}
	if items, _ := st.leanBatch(); len(items) != 0 {
		t.Fatalf("A would send locked cards again: %v", fleetBatchNames(items))
	}
	// A locked card's options are greyed, so its lean loses its colour.
	if opts := strings.Join(fleetOptionLines(st, st.items[fleetItemIndex(st.items, "a")], 100), "\n"); strings.Contains(opts, colorize(fleetSGRDecide, "★ FLEET recommends")) {
		t.Fatalf("locked card's options not greyed: %q", opts)
	}

	// A state with a recorded unlocks a; b is gone and unlocks too.
	v2 := fleetBatchView()
	v2.Cards = []fleetCardView{v2.Cards[0], v2.Cards[2], v2.Cards[3]}
	v2.Answered["a"] = fleetAnswerWith(fleetAttemptSent)
	st.applyState(v2, nil, now)
	if len(st.batchSent) != 0 {
		t.Fatalf("batchSent = %v after the state showed both", st.batchSent)
	}
}

func TestFleetBatchKeysWhileSending(t *testing.T) {
	now := time.Unix(1000, 0)
	v := fleetBatchView()
	v.Answered["c"] = fleetAnswerWith(fleetAttemptUnconfirmed)
	st := fleetTestState(v, now)
	fleetDrawn(st, now)
	st.handleKey("A", false, now)
	renderFleetView(st, 120, 40, now)
	if cmd := st.handleKey(KeyEnter, false, now.Add(time.Second)); cmd != fleetCmdSendBatch {
		t.Fatalf("Enter: cmd = %v", cmd)
	}
	at := now.Add(5 * time.Second)
	fleetDrawn(st, at)
	at = at.Add(fleetLeanPickDelay)
	for _, k := range []string{KeyEsc, "q", "\x03"} {
		st.toast = ""
		if cmd := st.handleKey(k, false, at); cmd == fleetCmdClose || st.toast != fleetToastStillSend {
			t.Fatalf("%q while sending: cmd = %v toast = %q", k, cmd, st.toast)
		}
	}
	for _, k := range []string{"1", "2", "R", "A", "x", "c"} {
		for _, id := range []string{"a", "c"} {
			st.sel = fleetItemIndex(st.items, id)
			if cmd := st.handleKey(k, false, at); cmd == fleetCmdSend || cmd == fleetCmdSendBatch || cmd == fleetCmdDismiss ||
				st.panel != nil || st.batch != nil || st.unlocked != "" {
				t.Fatalf("%q on %s while sending: cmd = %v panel = %v batch = %v unlocked = %q", k, id, cmd, st.panel, st.batch, st.unlocked)
			}
		}
	}
	if row := stripANSI(fleetBottomRow(st, at.Add(time.Hour))); row != "sending…" {
		t.Fatalf("bottom row = %q", row)
	}
}

func TestFleetBatchHelpHint(t *testing.T) {
	now := time.Unix(1000, 0)
	st := fleetTestState(fleetBatchView(), now)
	st.sel = fleetItemIndex(st.items, "c") // no lean: R is off, A is on
	if row := stripANSI(fleetBottomRow(st, now)); !strings.Contains(row, "1-9 pick option · A all picks · o other") {
		t.Fatalf("help row = %q", row)
	}
	st.handleKey("A", false, now)
	if row := fleetBottomRow(st, now); row != "" {
		t.Fatalf("panel open: bottom row = %q", row)
	}
	st.batch = nil

	none := fleetTestState(fleetTestView(fleetBatchCard("c", "needs-you", ""), fleetBatchCard("d", "needs-you", "maybe")), now)
	if row := stripANSI(fleetBottomRow(none, now)); strings.Contains(row, "A all picks") {
		t.Fatalf("nothing to send: help row = %q", row)
	}
	st.sending = true
	if st.batchPickable() {
		t.Fatal("batchPickable while sending")
	}
}

func TestFleetLoopRunsBatch(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	v := fleetBatchView()
	states := make(chan fleetStateView, 1)
	var calls [][]fleetBatchItem
	l := &fleetLoop{
		st:       fleetTestState(v, now),
		interval: time.Hour,
		state:    func() (fleetStateView, error) { return <-states, nil },
		sendBatch: func(items []fleetBatchItem) fleetBatchResult {
			calls = append(calls, items)
			res := fleetBatchResult{Items: items}
			for _, it := range items {
				res.Results = append(res.Results, fleetOK(it.Req.CardID))
			}
			return res
		},
	}
	defer l.closeAll()
	l.st.handleKey("A", false, now)
	renderFleetView(l.st, 120, 40, now)
	if l.run(l.st.handleKey(KeyEnter, false, now.Add(time.Second)), now) {
		t.Fatal("the batch closed the view")
	}
	if l.st.batchSend != nil || len(l.batches) != 1 {
		t.Fatalf("batchSend = %v batches = %d", l.st.batchSend, len(l.batches))
	}
	waitFleetJobs(t, l)
	l.reap(now)
	if l.st.sending || l.st.toast != "sent 2 of 2" {
		t.Fatalf("sending = %v toast = %q", l.st.sending, l.st.toast)
	}
	if len(calls) != 1 || len(calls[0]) != 2 || calls[0][0].Req.CardID != "b" || calls[0][1].Req.CardID != "a" {
		t.Fatalf("calls %+v", calls)
	}
	if len(l.batches) != 0 || len(l.states) != 1 {
		t.Fatalf("batches = %d states = %d, want the job reaped and a refetch", len(l.batches), len(l.states))
	}
	v.Answered["a"] = fleetAnswerWith(fleetAttemptSent)
	v.Answered["b"] = fleetAnswerWith(fleetAttemptSent)
	states <- v
	waitFleetJobs(t, l)
	l.reap(now)
	if len(l.st.batchSent) != 0 {
		t.Fatalf("batchSent = %v after the refetch", l.st.batchSent)
	}
}

func TestFleetBatchFlattensNewlines(t *testing.T) {
	now := time.Unix(1000, 0)
	a := fleetBatchCard("a", "needs-you", "yes")
	a.Ticket = "DR-1\n  Approve this?"
	a.Options[0].Label = "Merge\nnow"
	b := fleetBatchCard("b", "needs-you", "")
	b.Ticket, b.Title = "", "line one\r\nline two"
	st := fleetTestState(fleetTestView(a, b), now)
	st.handleKey("A", false, now)
	lines := fleetBatchPanelLines(st.batch, -1, now)
	for _, l := range lines {
		if strings.ContainsAny(l, "\r\n") {
			t.Fatalf("panel line holds a line break: %q", l)
		}
	}
	joined := stripANSI(strings.Join(lines, "|"))
	if !strings.Contains(joined, "DR-1 Approve this? → Merge now") || !strings.Contains(joined, "line one line two — no FLEET pick") {
		t.Fatalf("lines = %q", joined)
	}

	sent := fleetBatchCard("c", "needs-you", "")
	sent.Title = "x\ny"
	v := fleetTestView(a, b, sent)
	at := fleetAnswerWith(fleetAttemptSent)
	at.Attempts[0].Label = "Merge\nnow"
	v.Answered["c"] = at
	st = fleetTestState(v, now)
	for i, it := range st.items {
		row := fleetCollapsedRow(it, i == st.sel, false, 100, now)
		if strings.ContainsAny(row, "\r\n") {
			t.Fatalf("list row holds a line break: %q", row)
		}
		if cr := fleetCollapsedRow(it, false, true, 100, now); strings.ContainsAny(cr, "\r\n") {
			t.Fatalf("marked list row holds a line break: %q", cr)
		}
	}
}

func TestFleetPickHintsNeedALiveLoadedFleet(t *testing.T) {
	now := time.Unix(1000, 0)
	lean := fleetBatchCard("a", "needs-you", "yes")
	cases := map[string]func(*fleetViewState){
		"not loaded": func(st *fleetViewState) { st.loaded = false },
		"ambiguous":  func(st *fleetViewState) { st.view.Ambiguous = []string{"x", "y"} },
		"not alive":  func(st *fleetViewState) { st.view.Fleet.Alive = false },
	}
	st := fleetTestState(fleetTestView(lean), now)
	if !st.leanPickable() || !st.batchPickable() {
		t.Fatal("hints off on a live FLEET")
	}
	for name, edit := range cases {
		st := fleetTestState(fleetTestView(lean), now)
		edit(st)
		if st.leanPickable() || st.batchPickable() {
			t.Errorf("%s: leanPickable = %v batchPickable = %v", name, st.leanPickable(), st.batchPickable())
		}
	}
}

// A batch holds at most fleetSayBatchMax cards; the rest are listed as
// skipped, for the next A.
func TestFleetLeanBatchCap(t *testing.T) {
	now := time.Unix(1000, 0)
	var cards []fleetCardView
	for i := 0; i < fleetSayBatchMax+2; i++ {
		cards = append(cards, fleetBatchCard(fmt.Sprintf("c%02d", i), "needs-you", "yes"))
	}
	st := fleetTestState(fleetTestView(cards...), now)
	items, skipped := st.leanBatch()
	if len(items) != fleetSayBatchMax || len(skipped) != 2 || !strings.HasPrefix(skipped[0].Reason, "over the batch limit") {
		t.Fatalf("%d items, skipped %+v", len(items), skipped)
	}
}
