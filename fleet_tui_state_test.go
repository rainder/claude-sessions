package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fleetTestCard is a decision card with two options; the first is "yes" →
// "Merge now".
func fleetTestCard(id, kind string) fleetCardView {
	return fleetCardView{ID: id, Kind: kind, Ticket: "DR-1", Title: "card " + id, Options: []fleetOptionView{
		{Key: "yes", Label: "Merge now", Send: "Merge now"},
		{Key: "not-yet", Label: "Hold", Send: "Hold"},
	}}
}

// fleetTestView is an alive FLEET with the given cards, each hashed "h-<id>".
func fleetTestView(cards ...fleetCardView) fleetStateView {
	v := fleetStateView{Fleet: fleetSession{Alive: true}, Cards: cards,
		CardHashes: map[string]string{}, Answered: map[string]fleetAnswer{}}
	for _, c := range cards {
		if c.ID != "" {
			v.CardHashes[c.ID] = "h-" + c.ID
		}
	}
	return v
}

func fleetAnswerWith(status string) fleetAnswer {
	return fleetAnswer{CardHash: "h", Attempts: []fleetAttempt{{OptionKey: "yes", Label: "Merge now", Status: status}}}
}

// fleetTestState is a view state that has applied v.
func fleetTestState(v fleetStateView, now time.Time) *fleetViewState {
	st := &fleetViewState{}
	st.applyState(v, nil, now)
	return st
}

func TestFleetViewDigitOpensPanel(t *testing.T) {
	now := time.Unix(1000, 0)
	t.Run("option 2", func(t *testing.T) {
		st := fleetTestState(fleetTestView(fleetTestCard("a", "needs-you")), now)
		if cmd := st.handleKey("2", false, now); cmd != fleetCmdRender {
			t.Fatalf("cmd = %v, want render", cmd)
		}
		p := st.panel
		if p == nil || p.opt != 1 || p.hash != "h-a" || p.correction || !p.openedAt.Equal(now) || p.item.Card.ID != "a" {
			t.Fatalf("panel = %+v", p)
		}
	})
	t.Run("id-less card", func(t *testing.T) {
		st := fleetTestState(fleetTestView(fleetTestCard("", "needs-you")), now)
		st.handleKey("1", false, now)
		if st.panel != nil {
			t.Fatal("an id-less card must not open a panel")
		}
	})
	t.Run("fleet not alive", func(t *testing.T) {
		v := fleetTestView(fleetTestCard("a", "needs-you"))
		v.Fleet.Alive = false
		st := fleetTestState(v, now)
		st.handleKey("1", false, now)
		if st.panel != nil {
			t.Fatal("no panel while FLEET is not alive")
		}
	})
	t.Run("empty send", func(t *testing.T) {
		c := fleetTestCard("a", "needs-you")
		c.Options[0].Send = ""
		st := fleetTestState(fleetTestView(c), now)
		st.handleKey("1", false, now)
		if st.panel != nil {
			t.Fatal("an option with no send must not open a panel")
		}
	})
	t.Run("digit past the options", func(t *testing.T) {
		st := fleetTestState(fleetTestView(fleetTestCard("a", "needs-you")), now)
		if cmd := st.handleKey("3", false, now); cmd != fleetCmdNone || st.panel != nil {
			t.Fatalf("cmd = %v panel = %+v", cmd, st.panel)
		}
	})
	t.Run("answered card, then c", func(t *testing.T) {
		v := fleetTestView(fleetTestCard("a", "needs-you"))
		v.Answered["a"] = fleetAnswerWith(fleetAttemptSent)
		st := fleetTestState(v, now)
		st.handleKey(KeyEnter, false, now) // a SENT card alone shows the ship; Enter lists it
		st.handleKey("1", false, now)
		if st.panel != nil {
			t.Fatal("an answered card must not open a panel")
		}
		if !strings.Contains(st.toast, "c") {
			t.Errorf("toast = %q, want a hint naming c", st.toast)
		}
		st.handleKey("c", false, now)
		if st.unlocked != "a" || st.toast != "pick the correction (1-9)" {
			t.Fatalf("unlocked = %q toast = %q", st.unlocked, st.toast)
		}
		st.handleKey("1", false, now)
		if st.panel == nil || !st.panel.correction || st.panel.opt != 0 {
			t.Fatalf("panel = %+v, want a correction panel", st.panel)
		}
	})
	t.Run("sending", func(t *testing.T) {
		st := fleetTestState(fleetTestView(fleetTestCard("a", "needs-you")), now)
		st.sending = true
		st.handleKey("1", false, now)
		if st.panel != nil {
			t.Fatal("no panel while an answer is sending")
		}
	})
}

// fleetOpenPanel opens option 1 of the first card at now.
func fleetOpenPanel(t *testing.T, now time.Time) *fleetViewState {
	t.Helper()
	st := fleetTestState(fleetTestView(fleetTestCard("a", "needs-you"), fleetTestCard("b", "needs-you")), now)
	st.handleKey("1", false, now)
	if st.panel == nil {
		t.Fatal("panel did not open")
	}
	return st
}

func TestFleetViewEnterArm(t *testing.T) {
	now := time.Unix(1000, 0)
	st := fleetOpenPanel(t, now)
	for _, k := range []string{"h", "i"} {
		st.handleKey(k, false, now)
	}
	if st.panel.comment != "hi" {
		t.Fatalf("comment = %q", st.panel.comment)
	}
	if cmd := st.handleKey(KeyEnter, false, now.Add(399*time.Millisecond)); cmd != fleetCmdNone || st.panel == nil || st.send != nil {
		t.Fatalf("early Enter: cmd = %v panel = %v send = %v", cmd, st.panel, st.send)
	}
	if cmd := st.handleKey(KeyEnter, false, now.Add(fleetArmDelay)); cmd != fleetCmdSend {
		t.Fatalf("armed Enter: cmd = %v", cmd)
	}
	want := fleetSayRequest{Text: "Merge now Andy adds: hi", CardID: "a", CardHash: "h-a", OptionKey: "yes", Correction: false}
	if st.send == nil || *st.send != want {
		t.Fatalf("send = %+v, want %+v", st.send, want)
	}
	if st.panel != nil || !st.sending || st.toast != "sending…" {
		t.Fatalf("panel = %v sending = %v toast = %q", st.panel, st.sending, st.toast)
	}
}

func TestFleetViewEnterInPasteBatchIgnored(t *testing.T) {
	now := time.Unix(1000, 0)
	st := fleetOpenPanel(t, now)
	if cmd := st.handleKey(KeyEnter, true, now.Add(time.Second)); cmd != fleetCmdNone || st.send != nil || st.panel == nil {
		t.Fatalf("batched Enter: cmd = %v send = %v panel = %v", cmd, st.send, st.panel)
	}
}

func TestFleetViewPanelEscAndEdit(t *testing.T) {
	now := time.Unix(1000, 0)
	st := fleetOpenPanel(t, now)
	// q is comment text inside the panel, not a close key.
	st.handleKey("q", false, now)
	st.handleKey("\x7f", false, now)
	st.handleKey("\x01", false, now)
	if st.panel == nil || st.panel.comment != "" {
		t.Fatalf("panel = %+v", st.panel)
	}
	if cmd := st.handleKey(KeyEsc, false, now); cmd != fleetCmdRender || st.panel != nil {
		t.Fatalf("Esc: cmd = %v panel = %v", cmd, st.panel)
	}
	st.handleKey("1", false, now)
	if cmd := st.handleKey("\x03", false, now); cmd != fleetCmdRender || st.panel != nil {
		t.Fatalf("Ctrl-C: cmd = %v panel = %v", cmd, st.panel)
	}
}

func TestFleetViewEscWhileSending(t *testing.T) {
	now := time.Unix(1000, 0)
	st := fleetTestState(fleetTestView(fleetTestCard("a", "needs-you")), now)
	st.sending = true
	for _, k := range []string{KeyEsc, "q", "Q", "\x03"} {
		st.toast = ""
		if cmd := st.handleKey(k, false, now); cmd == fleetCmdClose {
			t.Fatalf("%q closed the view while sending", k)
		}
		if st.toast != "the answer is still sending — wait for the result" || st.toastKind != fleetToastWarn {
			t.Errorf("%q: toast = %q kind = %v", k, st.toast, st.toastKind)
		}
	}
	st.sending = false
	st.unlocked = "a"
	if cmd := st.handleKey(KeyEsc, false, now); cmd == fleetCmdClose || st.unlocked != "" {
		t.Fatalf("first Esc: cmd = %v unlocked = %q", cmd, st.unlocked)
	}
	if cmd := st.handleKey(KeyEsc, false, now); cmd != fleetCmdClose {
		t.Fatalf("second Esc: cmd = %v", cmd)
	}
}

func TestFleetViewDismissKey(t *testing.T) {
	now := time.Unix(1000, 0)
	v := fleetTestView(fleetTestCard("a", "needs-you"), fleetTestCard("b", "needs-you"))
	v.Answered["a"] = fleetAnswerWith(fleetAttemptUnconfirmed)
	v.Answered["b"] = fleetAnswerWith(fleetAttemptSent)
	st := fleetTestState(v, now)
	if st.items[st.sel].Card.ID != "a" {
		t.Fatalf("selected %q, want a", st.items[st.sel].Card.ID)
	}
	if cmd := st.handleKey("x", false, now); cmd != fleetCmdDismiss || st.dismissID != "a" {
		t.Fatalf("x on unconfirmed: cmd = %v dismissID = %q", cmd, st.dismissID)
	}
	st.dismissID, st.dismissing = "", false
	st.handleKey(KeyDown, false, now)
	if st.items[st.sel].Card.ID != "b" {
		t.Fatalf("selected %q, want b", st.items[st.sel].Card.ID)
	}
	if cmd := st.handleKey("x", false, now); cmd != fleetCmdNone || st.dismissID != "" {
		t.Fatalf("x on sent: cmd = %v dismissID = %q", cmd, st.dismissID)
	}
}

func TestFleetViewMoveAndScroll(t *testing.T) {
	now := time.Unix(1000, 0)
	st := fleetTestState(fleetTestView(fleetTestCard("a", "needs-you"), fleetTestCard("b", "needs-you")), now)
	st.handleKey(KeyUp, false, now)
	if st.sel != 0 {
		t.Fatalf("sel = %d after Up at the top", st.sel)
	}
	st.handleKey(KeyPageDown, false, now)
	if st.scroll != fleetPageStep {
		t.Fatalf("scroll = %d after PgDn", st.scroll)
	}
	st.handleKey(KeyDown, false, now)
	if st.sel != 1 || st.scroll != 0 {
		t.Fatalf("sel = %d scroll = %d after Down", st.sel, st.scroll)
	}
	st.handleKey(KeyDown, false, now)
	if st.sel != 1 {
		t.Fatalf("sel = %d after Down at the bottom", st.sel)
	}
	st.handleKey(KeyPageUp, false, now)
	if st.scroll != 0 {
		t.Fatalf("scroll = %d after PgUp at 0", st.scroll)
	}
}

func TestFleetViewApplyStateClosesStalePanel(t *testing.T) {
	now := time.Unix(1000, 0)
	st := fleetOpenPanel(t, now)
	v := fleetTestView(fleetTestCard("a", "needs-you"), fleetTestCard("b", "needs-you"))
	v.CardHashes["a"] = "other"
	st.applyState(v, nil, now)
	if st.panel != nil || st.toast != "the card changed" || st.toastKind != fleetToastErr {
		t.Fatalf("panel = %v toast = %q kind = %v", st.panel, st.toast, st.toastKind)
	}
}

func TestFleetViewApplyStateClosesPanelAnsweredElsewhere(t *testing.T) {
	now := time.Unix(1000, 0)
	st := fleetOpenPanel(t, now)
	v := fleetTestView(fleetTestCard("a", "needs-you"), fleetTestCard("b", "needs-you"))
	v.Answered["a"] = fleetAnswerWith(fleetAttemptSent)
	st.applyState(v, nil, now)
	if st.panel != nil || st.toast != "already answered on another device" || st.toastKind != fleetToastErr {
		t.Fatalf("panel = %v toast = %q kind = %v", st.panel, st.toast, st.toastKind)
	}

	// A correction panel stays open when the answer list moves on.
	st.handleKey("c", false, now)
	st.handleKey("1", false, now)
	if st.panel == nil || !st.panel.correction {
		t.Fatalf("correction panel = %+v", st.panel)
	}
	v2 := fleetTestView(fleetTestCard("a", "needs-you"), fleetTestCard("b", "needs-you"))
	v2.Answered["a"] = fleetAnswer{CardHash: "h", Attempts: []fleetAttempt{
		{OptionKey: "yes", Status: fleetAttemptSent}, {OptionKey: "not-yet", Status: fleetAttemptSent}}}
	st.applyState(v2, nil, now)
	if st.panel == nil {
		t.Fatal("a correction panel must stay open")
	}
}

func TestFleetViewKeepsSelectionByID(t *testing.T) {
	now := time.Unix(1000, 0)
	st := fleetTestState(fleetTestView(fleetTestCard("a", "needs-you"), fleetTestCard("b", "needs-you")), now)
	st.handleKey(KeyDown, false, now)
	st.scroll = 5
	// A new card ahead of b: the selection follows b.
	st.applyState(fleetTestView(fleetTestCard("z", "explicit-yes"), fleetTestCard("a", "needs-you"), fleetTestCard("b", "needs-you")), nil, now)
	if st.items[st.sel].Card.ID != "b" || st.scroll != 5 {
		t.Fatalf("selected %q scroll %d, want b and the scroll kept", st.items[st.sel].Card.ID, st.scroll)
	}
	// b goes: the index stays within bounds.
	st.applyState(fleetTestView(fleetTestCard("a", "needs-you")), nil, now)
	if st.sel != 0 {
		t.Fatalf("sel = %d, want 0", st.sel)
	}
	// unlocked clears when its card has no entry.
	st.unlocked = "a"
	st.applyState(fleetTestView(fleetTestCard("a", "needs-you")), nil, now)
	if st.unlocked != "" {
		t.Fatalf("unlocked = %q, want cleared", st.unlocked)
	}
}

func TestFleetViewSelectsNextOpenAfterSend(t *testing.T) {
	now := time.Unix(1000, 0)
	cards := []fleetCardView{fleetTestCard("a", "needs-you"), fleetTestCard("b", "needs-you"), fleetTestCard("c", "needs-you")}
	st := fleetTestState(fleetTestView(cards...), now)
	st.handleKey("1", false, now)
	if cmd := st.handleKey(KeyEnter, false, now.Add(time.Second)); cmd != fleetCmdSend {
		t.Fatalf("cmd = %v", cmd)
	}
	refetch := st.applySend(fleetSendResult{CardID: "a", Out: fleetSayOutcome{Status: 200, Result: fleetSayResult{OK: true}}}, now)
	if !refetch || st.sending || st.nextAfter != "a" || st.toast != "sent: Merge now" {
		t.Fatalf("refetch = %v sending = %v nextAfter = %q toast = %q", refetch, st.sending, st.nextAfter, st.toast)
	}
	v := fleetTestView(cards...)
	v.Answered["a"] = fleetAnswerWith(fleetAttemptSent)
	st.applyState(v, nil, now)
	if got := st.items[st.sel].Card.ID; got != "b" || st.nextAfter != "" {
		t.Fatalf("selected %q nextAfter %q, want b and cleared", got, st.nextAfter)
	}
}

// A user who moved off the sent card before the state showed it answered
// keeps the card they moved to: the jump is for the card that leaves.
func TestFleetViewKeepsMovedSelectionAfterSend(t *testing.T) {
	now := time.Unix(1000, 0)
	cards := []fleetCardView{fleetTestCard("a", "needs-you"), fleetTestCard("b", "needs-you"), fleetTestCard("c", "needs-you")}
	st := fleetTestState(fleetTestView(cards...), now)
	st.handleKey("1", false, now)
	if cmd := st.handleKey(KeyEnter, false, now.Add(time.Second)); cmd != fleetCmdSend {
		t.Fatalf("cmd = %v", cmd)
	}
	st.applySend(fleetSendResult{CardID: "a", Out: fleetSayOutcome{Status: 200, Result: fleetSayResult{OK: true}}}, now)
	st.sel = 2 // the user moved to card c
	v := fleetTestView(cards...)
	v.Answered["a"] = fleetAnswerWith(fleetAttemptSent)
	st.applyState(v, nil, now)
	if got := st.items[st.sel].Card.ID; got != "c" || st.nextAfter != "" {
		t.Fatalf("selected %q nextAfter %q, want c kept and nextAfter cleared", got, st.nextAfter)
	}
}

func TestFleetViewServiceErrors(t *testing.T) {
	now := time.Unix(1000, 0)
	st := &fleetViewState{}
	st.applyState(fleetStateView{}, &fleetStatusError{Status: 401}, now)
	if st.err != "service token rejected" || !st.loaded {
		t.Fatalf("err = %q loaded = %v", st.err, st.loaded)
	}
	st.applyState(fleetStateView{}, errors.New("dial tcp: refused"), now)
	if !strings.Contains(st.err, "claude-sessions service restart") {
		t.Fatalf("err = %q", st.err)
	}
	st.applyState(fleetTestView(fleetTestCard("a", "needs-you")), nil, now)
	if st.err != "" || len(st.items) != 1 {
		t.Fatalf("err = %q items = %d", st.err, len(st.items))
	}
}

// A poll that fails while Andy reads must change the header only.
func TestFleetViewFailedPollKeepsCards(t *testing.T) {
	now := time.Unix(1000, 0)
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&fleetHostDownError{host: "ws"}, "not reachable"},
		{errors.New("dial tcp: refused"), "service not answering"},
		{&fleetStatusError{Status: 503}, "service not answering"},
	} {
		st := fleetTestState(fleetTestView(fleetTestCard("a", "needs-you"), fleetTestCard("b", "needs-you")), now)
		st.sel = 1
		before := strings.Split(fleetRendered(st, 100, 30, now), "\n")
		st.handleKey("1", false, now)
		if st.panel == nil {
			t.Fatal("no panel")
		}
		panel := st.panel
		st.applyState(fleetStateView{}, tc.err, now.Add(time.Minute))
		if st.panel != panel || st.sel != 1 || st.selected() == nil {
			t.Fatalf("%v: panel %v sel %d", tc.err, st.panel, st.sel)
		}
		st.panel = nil
		after := strings.Split(fleetRendered(st, 100, 30, now), "\n")
		if !strings.Contains(after[0], tc.want) || !strings.Contains(after[0], "read ") {
			t.Fatalf("%v: header %q", tc.err, after[0])
		}
		if !slices.Equal(before[1:], after[1:]) {
			t.Fatalf("%v: the body moved:\n%s\n---\n%s", tc.err, strings.Join(before, "\n"), strings.Join(after, "\n"))
		}
		st.applyState(fleetTestView(fleetTestCard("a", "needs-you")), nil, now)
		if h := fleetRendered(st, 100, 30, now); strings.Contains(h, tc.want) || len(st.items) != 1 {
			t.Fatalf("%v: not cleared: %q", tc.err, h)
		}
		st.applyState(fleetStateView{}, errFleetUnauthorized, now)
		if st.err != fleetToastTokenBad {
			t.Fatalf("401: err = %q", st.err)
		}
	}
}

func TestFleetViewDismissWaitsForGoodPoll(t *testing.T) {
	now := time.Unix(1000, 0)
	v := fleetTestView(fleetTestCard("a", "needs-you"))
	v.Answered["a"] = fleetAnswerWith(fleetAttemptUnconfirmed)
	st := fleetTestState(v, now)
	st.applyState(fleetStateView{}, errors.New("timeout"), now)
	if cmd := st.handleKey("x", false, now); cmd != fleetCmdNone || st.dismissing {
		t.Fatalf("x on old cards: cmd %v", cmd)
	}
	st.applyState(v, nil, now)
	if cmd := st.handleKey("x", false, now); cmd != fleetCmdDismiss {
		t.Fatalf("x after a good poll: cmd %v", cmd)
	}
}

func TestFleetViewApplySendFailures(t *testing.T) {
	now := time.Unix(1000, 0)
	st := fleetTestState(fleetTestView(fleetTestCard("a", "needs-you")), now)
	st.sending = true
	if st.applySend(fleetSendResult{CardID: "a", CheckErr: errors.New("timeout\x1b[2J")}, now) {
		t.Error("a failed re-check must not refetch")
	}
	if st.sending || st.toast != "could not re-check the card: timeout" || st.toastKind != fleetToastErr {
		t.Fatalf("sending = %v toast = %q kind = %v", st.sending, st.toast, st.toastKind)
	}
	if !st.applySend(fleetSendResult{CardID: "a", Stale: true}, now) || st.toast != "the card changed" {
		t.Fatalf("stale: toast = %q", st.toast)
	}
	st.unlocked = "a"
	st.applySend(fleetSendResult{CardID: "a", Out: fleetSayOutcome{Unclear: true}}, now)
	if st.nextAfter != "" || st.unlocked != "a" || st.toastKind != fleetToastWarn {
		t.Fatalf("unclear: nextAfter = %q unlocked = %q kind = %v", st.nextAfter, st.unlocked, st.toastKind)
	}
	if !st.toastUntil.Equal(now.Add(6 * time.Second)) {
		t.Errorf("warn toast until %v, want +6s", st.toastUntil)
	}
	st.applySend(fleetSendResult{CardID: "a", Out: fleetSayOutcome{Status: 200, Result: fleetSayResult{OK: true}}}, now)
	if st.unlocked != "" || !st.toastUntil.Equal(now.Add(3*time.Second)) {
		t.Errorf("ok: unlocked = %q until = %v", st.unlocked, st.toastUntil)
	}
}

func TestFleetSendToast(t *testing.T) {
	res := func(ok bool, code, msg string) fleetSayResult { return fleetSayResult{OK: ok, Code: code, Error: msg} }
	cases := []struct {
		name    string
		o       fleetSayOutcome
		msg     string
		kind    fleetToastKind
		refetch bool
	}{
		{"unclear", fleetSayOutcome{Unclear: true}, "delivery not confirmed — check FLEET's chat", fleetToastWarn, false},
		{"401", fleetSayOutcome{Status: 401, Body: "Unauthorized"}, "service token rejected", fleetToastErr, false},
		{"ok", fleetSayOutcome{Status: 200, Result: res(true, "", "")}, "sent", fleetToastInfo, true},
		{"queued", fleetSayOutcome{Status: 200, Result: fleetSayResult{OK: true, Queued: true}}, "FLEET is busy — it reads your answer next", fleetToastInfo, true},
		{"not_submitted", fleetSayOutcome{Status: 200, Result: res(false, "not_submitted", "x")}, "typed but not submitted — check FLEET's pane", fleetToastWarn, true},
		{"already_answered", fleetSayOutcome{Status: 200, Result: res(false, "already_answered", "x")}, "already answered on another device", fleetToastErr, true},
		{"card_gone", fleetSayOutcome{Status: 200, Result: res(false, "card_gone", "x")}, "the card changed", fleetToastErr, true},
		{"card_changed", fleetSayOutcome{Status: 200, Result: res(false, "card_changed", "x")}, "the card changed", fleetToastErr, true},
		{"other code", fleetSayOutcome{Status: 200, Result: res(false, "busy", "FLEET is busy.")}, "FLEET is busy.", fleetToastErr, false},
		{"other code, no error text", fleetSayOutcome{Status: 200, Result: res(false, "busy", "")}, "busy", fleetToastErr, false},
		{"refusal, no code or text", fleetSayOutcome{Status: 200, Body: `{"ok":false}`}, "HTTP 200", fleetToastErr, false},
		{"400 error", fleetSayOutcome{Status: 400, Body: `{"ok":false}`, Result: res(false, "reserved_tag", "Reserved tag.")}, "Reserved tag.", fleetToastErr, false},
		{"400 body", fleetSayOutcome{Status: 400, Body: "bad text"}, "bad text", fleetToastErr, false},
		{"500 body", fleetSayOutcome{Status: 500, Body: "boom"}, "boom", fleetToastErr, false},
		{"502 empty", fleetSayOutcome{Status: 502}, "HTTP 502", fleetToastErr, false},
	}
	for _, c := range cases {
		msg, kind, refetch := fleetSendToast(c.o)
		if msg != c.msg || kind != c.kind || refetch != c.refetch {
			t.Errorf("%s: got (%q, %v, %v), want (%q, %v, %v)", c.name, msg, kind, refetch, c.msg, c.kind, c.refetch)
		}
	}
}

func TestFleetCardStillAsked(t *testing.T) {
	v := fleetTestView(fleetTestCard("a", "needs-you"), fleetTestCard("w", "working"))
	v.CardHashes["w"] = "h-w"
	cases := []struct {
		id, hash string
		want     bool
	}{
		{"a", "h-a", true},
		{"a", "h-x", false},
		{"gone", "h-a", false},
		{"w", "h-w", false},
		{"", "", false},
	}
	for _, c := range cases {
		if got := fleetCardStillAsked(v, c.id, c.hash); got != c.want {
			t.Errorf("fleetCardStillAsked(%q, %q) = %v, want %v", c.id, c.hash, got, c.want)
		}
	}
}

func TestFleetSendJob(t *testing.T) {
	var says, stateStatus atomic.Int32
	stateStatus.Store(200)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/fleet/state":
			if s := int(stateStatus.Load()); s != 200 {
				http.Error(w, "no", s)
				return
			}
			io.WriteString(w, `{"fleet":{"alive":true},"cards":[{"id":"a","kind":"needs-you","options":[{"key":"yes","send":"Merge now"}]}],"cardHashes":{"a":"h2"}}`)
		case "/fleet/say":
			says.Add(1)
			io.WriteString(w, `{"ok":true}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := newFleetClient(srv.URL, "tok")
	req := fleetSayRequest{Text: "Merge now", CardID: "a", CardHash: "h1", OptionKey: "yes"}

	r := fleetSendJob(c, req)
	if !r.Stale || r.CardID != "a" || says.Load() != 0 {
		t.Fatalf("hash h1: %+v says = %d", r, says.Load())
	}
	req.CardHash = "h2"
	r = fleetSendJob(c, req)
	if r.Stale || r.CheckErr != nil || !r.Out.Result.OK || says.Load() != 1 {
		t.Fatalf("hash h2: %+v says = %d", r, says.Load())
	}
	stateStatus.Store(500)
	r = fleetSendJob(c, req)
	if r.CheckErr == nil || says.Load() != 1 {
		t.Fatalf("state 500: %+v says = %d", r, says.Load())
	}
}

func TestFleetSendJobAnsweredElsewhere(t *testing.T) {
	var says atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/fleet/state":
			io.WriteString(w, `{"fleet":{"alive":true},"cards":[{"id":"a","kind":"needs-you","options":[{"key":"yes","send":"Merge now"}]}],"cardHashes":{"a":"h1"},"answered":{"a":{"cardHash":"h1","attempts":[{"optionKey":"yes","label":"yes","at":"2026-10-22T10:00:00Z","status":"sent"}]}}}`)
		case "/fleet/say":
			says.Add(1)
			io.WriteString(w, `{"ok":true}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := newFleetClient(srv.URL, "tok")
	req := fleetSayRequest{Text: "Merge now", CardID: "a", CardHash: "h1", OptionKey: "yes"}

	r := fleetSendJob(c, req)
	if r.Stale || r.Out.Result.Code != "already_answered" || says.Load() != 0 {
		t.Fatalf("not a correction: %+v says = %d", r, says.Load())
	}
	if msg, _, _ := fleetSendToast(r.Out); msg != fleetToastAnswered {
		t.Fatalf("toast = %q", msg)
	}
	req.Correction = true
	r = fleetSendJob(c, req)
	if !r.Out.Result.OK || says.Load() != 1 {
		t.Fatalf("correction: %+v says = %d", r, says.Load())
	}
}

func TestFleetViewOwnAnswerLocksCardUntilStateShowsIt(t *testing.T) {
	now := time.Unix(1000, 0)
	cards := []fleetCardView{fleetTestCard("a", "needs-you"), fleetTestCard("b", "needs-you")}
	for _, out := range []fleetSayOutcome{
		{Status: 200, Result: fleetSayResult{OK: true}},
		{Status: 200, Result: fleetSayResult{Code: "not_submitted", Error: "x"}},
	} {
		st := fleetTestState(fleetTestView(cards...), now)
		st.applySend(fleetSendResult{CardID: "a", Out: out}, now)
		// The old list still shows a as open: a digit there must not open a
		// panel that would later read as answered elsewhere.
		st.sel = 0
		st.handleKey("1", false, now)
		if st.panel != nil {
			t.Fatalf("%+v: a digit on the card just sent opened a panel", out)
		}
		if st.toast != "sent — waiting for FLEET" {
			t.Errorf("%+v: toast = %q", out, st.toast)
		}
		// A poll that has not seen the answer yet keeps the lock.
		st.applyState(fleetTestView(cards...), nil, now)
		st.sel = fleetItemIndex(st.items, "a")
		st.handleKey("1", false, now)
		if st.panel != nil || st.justSent != "a" {
			t.Fatalf("%+v: panel = %v justSent = %q before the state shows the answer", out, st.panel, st.justSent)
		}
		// The state shows the answer: the lock goes, and no
		// "answered on another device" toast is shown for it.
		st.toast = ""
		v := fleetTestView(cards...)
		v.Answered["a"] = fleetAnswerWith(fleetAttemptSent)
		st.applyState(v, nil, now)
		if st.justSent != "" || st.toast == fleetToastAnswered {
			t.Fatalf("%+v: justSent = %q toast = %q", out, st.justSent, st.toast)
		}
	}
	// A panel open on the card we sent (not reachable through keys, but the
	// guard must hold) still closes, without the "another device" copy.
	{
		st := fleetTestState(fleetTestView(cards...), now)
		st.handleKey("1", false, now)
		st.justSent = "a"
		st.toast = ""
		v := fleetTestView(cards...)
		v.Answered["a"] = fleetAnswerWith(fleetAttemptSent)
		st.applyState(v, nil, now)
		if st.panel != nil || st.toast == fleetToastAnswered {
			t.Fatalf("own-answer panel: panel = %v toast = %q", st.panel, st.toast)
		}
	}
	// A card that is gone also ends the lock.
	st := fleetTestState(fleetTestView(cards...), now)
	st.applySend(fleetSendResult{CardID: "a", Out: fleetSayOutcome{Status: 200, Result: fleetSayResult{OK: true}}}, now)
	st.applyState(fleetTestView(cards[1]), nil, now)
	if st.justSent != "" {
		t.Fatalf("justSent = %q after the card left", st.justSent)
	}
}

func TestFleetViewDismissRefusedWhileSending(t *testing.T) {
	now := time.Unix(1000, 0)
	v := fleetTestView(fleetTestCard("a", "needs-you"))
	v.Answered["a"] = fleetAnswerWith(fleetAttemptUnconfirmed)
	st := fleetTestState(v, now)
	st.sending = true
	if cmd := st.handleKey("x", false, now); cmd != fleetCmdNone || st.dismissID != "" {
		t.Fatalf("x while sending: cmd = %v dismissID = %q", cmd, st.dismissID)
	}
}

func TestFleetViewDigitNeedsCardHash(t *testing.T) {
	now := time.Unix(1000, 0)
	for _, hash := range []*string{nil, new(string)} {
		v := fleetTestView(fleetTestCard("a", "needs-you"))
		delete(v.CardHashes, "a")
		if hash != nil {
			v.CardHashes["a"] = *hash
		}
		st := fleetTestState(v, now)
		if cmd := st.handleKey("1", false, now); cmd != fleetCmdNone || st.panel != nil {
			t.Fatalf("hash %v: cmd = %v panel = %+v", hash, cmd, st.panel)
		}
	}
}

func TestFleetViewDismissIgnoredWhileDismissing(t *testing.T) {
	now := time.Unix(1000, 0)
	v := fleetTestView(fleetTestCard("a", "needs-you"))
	v.Answered["a"] = fleetAnswerWith(fleetAttemptUnconfirmed)
	st := fleetTestState(v, now)
	if cmd := st.handleKey("x", false, now); cmd != fleetCmdDismiss || !st.dismissing {
		t.Fatalf("x: cmd = %v dismissing = %v", cmd, st.dismissing)
	}
	st.dismissID = ""
	if cmd := st.handleKey("x", false, now); cmd != fleetCmdNone || st.dismissID != "" {
		t.Fatalf("x while dismissing: cmd = %v dismissID = %q", cmd, st.dismissID)
	}
}

// A say whose result is unclear may have reached FLEET: the card stays locked
// until the next applied state, whatever it shows, and a refetch is asked for.
func TestFleetViewUnclearLocksCard(t *testing.T) {
	now := time.Unix(1000, 0)
	v := fleetTestView(fleetTestCard("a", "needs-you"))
	st := fleetTestState(v, now)
	st.handleKey("1", false, now)
	if cmd := st.handleKey(KeyEnter, false, now.Add(time.Second)); cmd != fleetCmdSend {
		t.Fatalf("enter: cmd = %v", cmd)
	}
	st.send = nil
	if !st.applySend(fleetSendResult{CardID: "a", Out: fleetSayOutcome{Unclear: true}}, now) {
		t.Fatal("an unclear send must ask for a refetch")
	}
	if st.toast != fleetToastUnclear {
		t.Fatalf("toast = %q", st.toast)
	}
	st.handleKey("1", false, now)
	if st.panel != nil {
		t.Fatal("a digit on a card whose send is unclear opened a panel")
	}
	// The next state shows no answer at all: the poll decides, the card opens.
	st.applyState(v, nil, now)
	st.handleKey("1", false, now)
	if st.panel == nil {
		t.Fatal("the applied state did not unlock the card")
	}
}

func TestFleetViewOtherOpens(t *testing.T) {
	now := time.Unix(1000, 0)
	open := func(v fleetStateView) *fleetViewState {
		st := fleetTestState(v, now)
		st.handleKey("o", false, now)
		return st
	}
	t.Run("card with options", func(t *testing.T) {
		v := fleetTestView(fleetTestCard("a", "explicit-yes"))
		v.Source = "http://h"
		st := open(v)
		p := st.panel
		if p == nil || !p.other || p.hash != "h-a" || p.source != "http://h" || p.correction || p.item.Card.ID != "a" {
			t.Fatalf("panel = %+v", p)
		}
	})
	t.Run("card without options", func(t *testing.T) {
		c := fleetTestCard("a", "needs-you")
		c.Options = nil
		if st := open(fleetTestView(c)); st.panel != nil {
			t.Fatal("a card with no options must not offer Other")
		}
	})
	t.Run("id-less card", func(t *testing.T) {
		if st := open(fleetTestView(fleetTestCard("", "needs-you"))); st.panel != nil {
			t.Fatal("an id-less card must not open a panel")
		}
	})
	t.Run("fleet not alive", func(t *testing.T) {
		v := fleetTestView(fleetTestCard("a", "needs-you"))
		v.Fleet.Alive = false
		if st := open(v); st.panel != nil {
			t.Fatal("no panel while FLEET is not alive")
		}
	})
	t.Run("no card hash", func(t *testing.T) {
		v := fleetTestView(fleetTestCard("a", "needs-you"))
		delete(v.CardHashes, "a")
		if st := open(v); st.panel != nil {
			t.Fatal("no panel without the server's card hash")
		}
	})
	t.Run("while sending", func(t *testing.T) {
		st := fleetTestState(fleetTestView(fleetTestCard("a", "needs-you")), now)
		st.sending = true
		if st.handleKey("o", false, now); st.panel != nil {
			t.Fatal("no panel while a send runs")
		}
	})
	// The page keeps Other on while the options are locked: the card does
	// not track it, so it is never a second answer.
	t.Run("answered card", func(t *testing.T) {
		v := fleetTestView(fleetTestCard("a", "needs-you"))
		v.Answered["a"] = fleetAnswerWith(fleetAttemptSent)
		st := fleetTestState(v, now)
		st.handleKey(KeyEnter, false, now) // the SENT list, from the ship screen
		if st.handleKey("o", false, now); st.panel == nil || !st.panel.other {
			t.Fatal("Other must stay on for an answered card")
		}
	})
	t.Run("just sent card", func(t *testing.T) {
		st := fleetTestState(fleetTestView(fleetTestCard("a", "needs-you")), now)
		st.justSent = "a"
		if st.handleKey("o", false, now); st.panel == nil {
			t.Fatal("Other must stay on for a card just sent")
		}
	})
}

// fleetOpenOther opens the Other panel on card a at now.
func fleetOpenOther(t *testing.T, now time.Time) *fleetViewState {
	t.Helper()
	st := fleetTestState(fleetTestView(fleetTestCard("a", "needs-you"), fleetTestCard("b", "needs-you")), now)
	st.handleKey("o", false, now)
	if st.panel == nil || !st.panel.other {
		t.Fatal("Other panel did not open")
	}
	return st
}

func fleetTypeKeys(st *fleetViewState, s string, now time.Time) {
	for _, r := range s {
		st.handleKey(string(r), false, now)
	}
}

func TestFleetViewOtherSubmit(t *testing.T) {
	now := time.Unix(1000, 0)
	st := fleetOpenOther(t, now)
	st.panel.source = "http://h"
	fleetTypeKeys(st, " merge  later ", now)
	if cmd := st.handleKey(KeyEnter, false, now.Add(399*time.Millisecond)); cmd != fleetCmdNone || st.panel == nil || st.send != nil {
		t.Fatalf("early Enter: cmd = %v panel = %v send = %v", cmd, st.panel, st.send)
	}
	if cmd := st.handleKey(KeyEnter, false, now.Add(fleetArmDelay)); cmd != fleetCmdSend {
		t.Fatalf("armed Enter: cmd = %v", cmd)
	}
	// The card id and hash, no option key: the server records it as the
	// card's Other answer, so the card moves to SENT.
	want := fleetSayRequest{Source: "http://h", Text: "Andy decides on a: merge later", CardID: "a", CardHash: "h-a", Other: true}
	if st.send == nil || *st.send != want {
		t.Fatalf("send = %+v, want %+v", st.send, want)
	}
	if st.panel != nil || !st.sending || st.toast != "sending…" {
		t.Fatalf("panel = %v sending = %v toast = %q", st.panel, st.sending, st.toast)
	}
	// Sent, the card locks as an option pick's does until the state shows
	// it in SENT, and the selection moves on.
	st.send = nil
	st.applySend(fleetSendResult{CardID: "a", Out: fleetSayOutcome{Status: 200, Result: fleetSayResult{OK: true}}}, now)
	if st.toast != "sent: Other" || st.justSent != "a" || st.nextAfter != "a" {
		t.Fatalf("toast = %q justSent = %q nextAfter = %q", st.toast, st.justSent, st.nextAfter)
	}
}

func TestFleetViewOtherEmptySubmit(t *testing.T) {
	now := time.Unix(1000, 0)
	st := fleetOpenOther(t, now)
	for _, text := range []string{"", "   "} {
		st.panel.comment = text
		if cmd := st.handleKey(KeyEnter, false, now.Add(time.Second)); cmd != fleetCmdNone || st.send != nil || st.panel == nil || st.sending {
			t.Fatalf("Enter on %q: cmd = %v send = %v panel = %v", text, cmd, st.send, st.panel)
		}
	}
}

func TestFleetViewOtherCancelAndEdit(t *testing.T) {
	now := time.Unix(1000, 0)
	st := fleetOpenOther(t, now)
	// q, o, c and x are answer text inside the panel, not keys.
	fleetTypeKeys(st, "qocx", now)
	st.handleKey("\x7f", false, now)
	st.handleKey(KeyUp, false, now)
	if st.panel == nil || st.panel.comment != "qoc" {
		t.Fatalf("panel = %+v", st.panel)
	}
	if cmd := st.handleKey(KeyEsc, false, now); cmd != fleetCmdRender || st.panel != nil || st.send != nil {
		t.Fatalf("Esc: cmd = %v panel = %v send = %v", cmd, st.panel, st.send)
	}
	st.handleKey("o", false, now)
	if st.panel == nil || st.panel.comment != "" {
		t.Fatalf("reopened panel = %+v, want an empty box", st.panel)
	}
	if cmd := st.handleKey("\x03", false, now); cmd != fleetCmdRender || st.panel != nil {
		t.Fatalf("Ctrl-C: cmd = %v panel = %v", cmd, st.panel)
	}
}

func TestFleetViewOtherPasteFlattensNewlines(t *testing.T) {
	now := time.Unix(1000, 0)
	st := fleetOpenOther(t, now)
	// A paste of "hold\r\nthen merge": each newline byte is an Enter in the
	// same read, which types a space and never sends.
	for _, k := range []string{"h", "o", "l", "d", KeyEnter, KeyEnter, "t", "h", "e", "n"} {
		if cmd := st.handleKey(k, true, now.Add(time.Second)); cmd == fleetCmdSend {
			t.Fatalf("%q in a paste sent", k)
		}
	}
	if st.panel == nil || st.panel.comment != "hold  then" {
		t.Fatalf("panel = %+v", st.panel)
	}
	st.handleKey(KeyEnter, false, now.Add(time.Second))
	if st.send == nil || st.send.Text != "Andy decides on a: hold then" {
		t.Fatalf("send = %+v", st.send)
	}
}

func TestFleetViewOtherSendLeavesCardLocks(t *testing.T) {
	now := time.Unix(1000, 0)
	st := fleetTestState(fleetTestView(fleetTestCard("a", "needs-you"), fleetTestCard("b", "needs-you")), now)
	st.justSent, st.unclear, st.unlocked, st.sending = "b", "a", "a", true
	if !st.applySend(fleetSendResult{Out: fleetSayOutcome{Status: 200, Result: fleetSayResult{OK: true}}}, now) {
		t.Fatal("a sent Other answer must ask for a refetch")
	}
	if st.sending || st.toast != fleetToastSent {
		t.Fatalf("sending = %v toast = %q", st.sending, st.toast)
	}
	if st.justSent != "b" || st.unclear != "a" || st.unlocked != "a" || st.nextAfter != "" {
		t.Fatalf("locks moved: justSent = %q unclear = %q unlocked = %q nextAfter = %q", st.justSent, st.unclear, st.unlocked, st.nextAfter)
	}
	st.applySend(fleetSendResult{Out: fleetSayOutcome{Unclear: true}}, now)
	if st.toast != fleetToastUnclear || st.unclear != "a" {
		t.Fatalf("unclear: toast = %q unclear = %q", st.toast, st.unclear)
	}
	st.applySend(fleetSendResult{Out: fleetSayOutcome{Status: 200, Result: fleetSayResult{OK: true, Queued: true}}}, now)
	if st.toast != "FLEET is busy — it reads your answer next" {
		t.Fatalf("queued: toast = %q", st.toast)
	}
}

func TestFleetViewApplyStateOtherPanel(t *testing.T) {
	now := time.Unix(1000, 0)
	st := fleetOpenOther(t, now)
	// An answer landing elsewhere does not close it: Other may follow one.
	v := fleetTestView(fleetTestCard("a", "needs-you"), fleetTestCard("b", "needs-you"))
	v.Answered["a"] = fleetAnswerWith(fleetAttemptSent)
	st.applyState(v, nil, now)
	if st.panel == nil {
		t.Fatal("an answer elsewhere closed the Other panel")
	}
	// A changed card does: the answer was written for what it asked before.
	v.CardHashes["a"] = "h-new"
	st.applyState(v, nil, now)
	if st.panel != nil || st.toast != fleetToastChanged {
		t.Fatalf("changed card: panel = %v toast = %q", st.panel, st.toast)
	}
}

func TestFleetSendJobOther(t *testing.T) {
	var states atomic.Int32
	var body atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/fleet/state":
			states.Add(1)
			io.WriteString(w, `{"fleet":{"alive":true}}`)
		case "/fleet/say":
			b, _ := io.ReadAll(r.Body)
			body.Store(string(b))
			io.WriteString(w, `{"ok":true}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	r := fleetSendJob(newFleetClient(srv.URL, "tok"), fleetSayRequest{Text: "Andy decides on a: hold"})
	if r.Stale || r.CheckErr != nil || r.CardID != "" || !r.Out.Result.OK || states.Load() != 0 {
		t.Fatalf("result = %+v states = %d", r, states.Load())
	}
	if got, _ := body.Load().(string); got != `{"text":"Andy decides on a: hold","cardId":""}` {
		t.Fatalf("say body = %s", got)
	}
}

// fleetLeanCard is fleetTestCard("a") with FLEET's lean on its second option.
func fleetLeanCard() fleetCardView {
	c := fleetTestCard("a", "needs-you")
	c.Lean = "not-yet"
	return c
}

// fleetPanelSend is the request a digit pick of option digit, confirmed on the
// panel with no comment, makes on st.
func fleetPanelSend(t *testing.T, st *fleetViewState, digit string, now time.Time) fleetSayRequest {
	t.Helper()
	st.handleKey(digit, false, now)
	if st.panel == nil {
		t.Fatal("panel did not open")
	}
	if cmd := st.handleKey(KeyEnter, false, now.Add(time.Second)); cmd != fleetCmdSend || st.send == nil {
		t.Fatalf("panel Enter: cmd = %v send = %v", cmd, st.send)
	}
	return *st.send
}

// fleetDrawn is st after the list screen drew it at now, which starts R's
// fleetLeanPickDelay on the selected card.
func fleetDrawn(st *fleetViewState, now time.Time) *fleetViewState {
	renderFleetView(st, 120, 40, now)
	return st
}

func TestFleetViewLeanPick(t *testing.T) {
	now := time.Unix(1000, 0)
	at := now.Add(fleetLeanPickDelay) // the selected card has been drawn long enough
	leanView := func() fleetStateView {
		v := fleetTestView(fleetLeanCard(), fleetTestCard("b", "needs-you"))
		v.Source = "http://ws:8765"
		return v
	}
	drawn := func(v fleetStateView) *fleetViewState { return fleetDrawn(fleetTestState(v, now), now) }

	t.Run("sends what the panel would", func(t *testing.T) {
		want := fleetPanelSend(t, fleetTestState(leanView(), now), "2", now)
		st := drawn(leanView())
		if cmd := st.handleKey("R", false, at); cmd != fleetCmdSend {
			t.Fatalf("cmd = %v, want send", cmd)
		}
		if st.panel != nil || !st.sending || st.send == nil || *st.send != want {
			t.Fatalf("panel = %v sending = %v send = %+v, want %+v", st.panel, st.sending, st.send, want)
		}
		if want.CardHash != "h-a" || want.Source != "http://ws:8765" || want.OptionKey != "not-yet" || want.Text != "Hold" || want.Correction {
			t.Fatalf("panel request = %+v", want)
		}
		st.send = nil
		st.applySend(fleetSendResult{CardID: "a", Out: fleetSayOutcome{Status: 200, Result: fleetSayResult{OK: true}}}, now)
		if st.toast != "sent: Hold" || st.justSent != "a" {
			t.Fatalf("toast = %q justSent = %q", st.toast, st.justSent)
		}
	})

	tenth := func(c *fleetCardView) {
		for i := len(c.Options); i < 10; i++ {
			c.Options = append(c.Options, fleetOptionView{Key: fmt.Sprintf("k%d", i), Label: "L", Send: "S"})
		}
		c.Lean = "k9"
	}
	refused := []struct {
		name, toast string
		edit        func(*fleetCardView)
	}{
		{"no lean", "no FLEET pick on this card", func(c *fleetCardView) { c.Lean = "" }},
		{"lean names no option", "no FLEET pick on this card", func(c *fleetCardView) { c.Lean = "maybe" }},
		{"lean names two options", "no FLEET pick on this card", func(c *fleetCardView) { c.Options[0].Key = "not-yet" }},
		{"lean option has no send", "FLEET's pick has nothing to send", func(c *fleetCardView) { c.Options[1].Send = "" }},
		{"lean on option 10", "FLEET's pick is past option 9 — answer on the page", tenth},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			c := fleetLeanCard()
			tc.edit(&c)
			st := drawn(fleetTestView(c))
			if cmd := st.handleKey("R", false, at); cmd != fleetCmdRender || st.send != nil || st.sending || st.panel != nil {
				t.Fatalf("cmd = %v send = %v sending = %v panel = %v", cmd, st.send, st.sending, st.panel)
			}
			if st.toast != tc.toast || st.toastKind != fleetToastWarn {
				t.Fatalf("toast = %q kind = %v, want warn %q", st.toast, st.toastKind, tc.toast)
			}
			if st.leanPickable() {
				t.Error("leanPickable on a card R refuses")
			}
		})
	}

	t.Run("answered, with and without c", func(t *testing.T) {
		v := leanView()
		v.Answered["a"] = fleetAnswerWith(fleetAttemptSent)
		st := fleetTestState(v, now)
		st.sel = fleetItemIndex(st.items, "a")
		fleetDrawn(st, now)
		const toast = "answered — press c, then a digit, to correct"
		if cmd := st.handleKey("R", false, at); cmd != fleetCmdRender || st.send != nil || st.sending || st.toast != toast {
			t.Fatalf("answered: cmd = %v send = %v toast = %q", cmd, st.send, st.toast)
		}
		st.handleKey("c", false, at)
		if st.unlocked != "a" || st.leanPickable() {
			t.Fatalf("unlocked = %q leanPickable = %v", st.unlocked, st.leanPickable())
		}
		st.toast = ""
		if cmd := st.handleKey("R", false, at); cmd != fleetCmdRender || st.send != nil || st.sending || st.toast != toast {
			t.Fatalf("after c: cmd = %v send = %v toast = %q", cmd, st.send, st.toast)
		}
		if row := stripANSI(fleetBottomRow(st, at)); strings.Contains(row, "R FLEET's pick") {
			t.Errorf("answered card: help row = %q", row)
		}
	})

	t.Run("lowercase r is no key", func(t *testing.T) {
		st := drawn(leanView())
		if cmd := st.handleKey("r", false, at); cmd != fleetCmdNone || st.send != nil || st.sending || st.batch != nil || st.panel != nil || st.toast != "" {
			t.Fatalf("r: cmd = %v send = %v batch = %v panel = %v toast = %q", cmd, st.send, st.batch, st.panel, st.toast)
		}
		if cmd := st.handleKey("A", false, at); cmd != fleetCmdRender || st.batch == nil || st.send != nil {
			t.Fatalf("A: cmd = %v batch = %v send = %v", cmd, st.batch, st.send)
		}
		st.handleKey(KeyEsc, false, at)
		if cmd := st.handleKey("R", false, at); cmd != fleetCmdSend || st.send == nil || st.send.CardID != "a" {
			t.Fatalf("R: cmd = %v send = %+v", cmd, st.send)
		}
	})

	t.Run("paste batch", func(t *testing.T) {
		st := drawn(leanView())
		if cmd := st.handleKey("R", true, at); cmd != fleetCmdNone || st.send != nil || st.sending {
			t.Fatalf("batched R: cmd = %v send = %v", cmd, st.send)
		}
	})

	t.Run("send in flight", func(t *testing.T) {
		st := drawn(leanView())
		st.sending = true
		if cmd := st.handleKey("R", false, at); cmd != fleetCmdNone || st.send != nil {
			t.Fatalf("R while sending: cmd = %v send = %v", cmd, st.send)
		}
	})

	t.Run("just sent and unclear", func(t *testing.T) {
		st := drawn(leanView())
		st.justSent = "a"
		if cmd := st.handleKey("R", false, at); cmd != fleetCmdRender || st.send != nil {
			t.Fatalf("justSent: cmd = %v send = %v", cmd, st.send)
		}
		st.justSent, st.unclear = "", "a"
		if cmd := st.handleKey("R", false, at); cmd != fleetCmdRender || st.send != nil {
			t.Fatalf("unclear: cmd = %v send = %v", cmd, st.send)
		}
	})

	t.Run("no card hash", func(t *testing.T) {
		v := leanView()
		delete(v.CardHashes, "a")
		st := drawn(v)
		if cmd := st.handleKey("R", false, at); cmd != fleetCmdNone || st.send != nil {
			t.Fatalf("cmd = %v send = %v", cmd, st.send)
		}
	})

	t.Run("ship screen", func(t *testing.T) {
		v := fleetTestView(fleetLeanCard())
		v.Answered["a"] = fleetAnswerWith(fleetAttemptSent)
		st := drawn(v)
		if !st.shipOn() {
			t.Fatal("want the ship screen")
		}
		if cmd := st.handleKey("R", false, at); cmd == fleetCmdSend || st.send != nil || st.sending {
			t.Fatalf("R on the ship: cmd = %v send = %v", cmd, st.send)
		}
	})

	t.Run("clarify", func(t *testing.T) {
		st := drawn(leanView())
		st.clarify = &fleetClarifyMode{item: st.items[st.sel], openedAt: now}
		fleetDrawn(st, now)
		if cmd := st.handleKey("R", false, at); cmd == fleetCmdSend || st.send != nil || st.sending {
			t.Fatalf("R in Clarify: cmd = %v send = %v", cmd, st.send)
		}
		// Back on the list, the card needs a fresh delay on screen.
		st.clarify = nil
		fleetDrawn(st, at)
		if cmd := st.handleKey("R", false, at.Add(fleetLeanPickDelay/2)); cmd != fleetCmdNone || st.send != nil {
			t.Fatalf("R right after Clarify: cmd = %v send = %v", cmd, st.send)
		}
	})

	t.Run("help row", func(t *testing.T) {
		st := drawn(leanView())
		if row := stripANSI(fleetBottomRow(st, now)); !strings.Contains(row, "1-9 pick option · R FLEET's pick · A all picks · o other") {
			t.Errorf("lean card: help row = %q", row)
		}
		st.sel = fleetItemIndex(st.items, "b") // no lean
		if row := stripANSI(fleetBottomRow(st, now)); strings.Contains(row, "R FLEET's pick") {
			t.Errorf("card without a lean: help row = %q", row)
		}
		st.sel = fleetItemIndex(st.items, "a")
		st.sending = true
		if st.leanPickable() {
			t.Error("leanPickable while sending")
		}
		st.sending = false
		st.handleKey("2", false, now) // panel open: R types into the comment
		if st.leanPickable() {
			t.Error("leanPickable with the panel open")
		}
		if cmd := st.handleKey("R", false, at); cmd == fleetCmdSend || st.panel.comment != "R" {
			t.Fatalf("R on the panel: cmd = %v comment = %q", cmd, st.panel.comment)
		}
	})
}

func TestFleetViewLeanPickDrawDelay(t *testing.T) {
	now := time.Unix(1000, 0)
	b := fleetTestCard("b", "needs-you")
	b.Lean = "yes"
	views := func() fleetStateView { return fleetTestView(fleetLeanCard(), b) }

	t.Run("the draw delay", func(t *testing.T) {
		st := fleetDrawn(fleetTestState(views(), now), now)
		fleetDrawn(st, now.Add(fleetLeanPickDelay/2)) // redrawing the same card keeps its time
		if cmd := st.handleKey("R", false, now.Add(fleetLeanPickDelay-time.Millisecond)); cmd != fleetCmdNone || st.send != nil || st.toast != "" {
			t.Fatalf("R before the delay: cmd = %v send = %v toast = %q", cmd, st.send, st.toast)
		}
		if cmd := st.handleKey("R", false, now.Add(fleetLeanPickDelay)); cmd != fleetCmdSend || st.send.CardID != "a" {
			t.Fatalf("R at the delay: cmd = %v send = %+v", cmd, st.send)
		}
	})

	t.Run("not drawn yet", func(t *testing.T) {
		st := fleetTestState(views(), now)
		if cmd := st.handleKey("R", false, now.Add(time.Hour)); cmd != fleetCmdNone || st.send != nil {
			t.Fatalf("R before any draw: cmd = %v send = %v", cmd, st.send)
		}
	})

	t.Run("hash change needs a fresh delay", func(t *testing.T) {
		st := fleetDrawn(fleetTestState(views(), now), now)
		at := now.Add(5 * time.Second)
		v := views()
		v.CardHashes["a"] = "h-a2"
		st.applyState(v, nil, at)
		if cmd := st.handleKey("R", false, at); cmd != fleetCmdNone || st.send != nil {
			t.Fatalf("R before the changed card is drawn: cmd = %v", cmd)
		}
		fleetDrawn(st, at)
		if cmd := st.handleKey("R", false, at.Add(fleetLeanPickDelay/2)); cmd != fleetCmdNone || st.send != nil {
			t.Fatalf("R half the delay after the redraw: cmd = %v", cmd)
		}
		if cmd := st.handleKey("R", false, at.Add(fleetLeanPickDelay)); cmd != fleetCmdSend || st.send.CardHash != "h-a2" {
			t.Fatalf("R the delay after the redraw: cmd = %v send = %+v", cmd, st.send)
		}
	})

	t.Run("state moves the selection after a send", func(t *testing.T) {
		st := fleetDrawn(fleetTestState(views(), now), now)
		at := now.Add(fleetLeanPickDelay)
		if cmd := st.handleKey("R", false, at); cmd != fleetCmdSend {
			t.Fatalf("first R: cmd = %v", cmd)
		}
		st.send = nil
		st.applySend(fleetSendResult{CardID: "a", Out: fleetSayOutcome{Status: 200, Result: fleetSayResult{OK: true}}}, at)
		v := views()
		v.Answered["a"] = fleetAnswerWith(fleetAttemptSent)
		moved := at.Add(100 * time.Millisecond)
		st.applyState(v, nil, moved)
		fleetDrawn(st, moved)
		if st.items[st.sel].Card.ID != "b" {
			t.Fatalf("selected %q, want b", st.items[st.sel].Card.ID)
		}
		if cmd := st.handleKey("R", false, moved.Add(fleetLeanPickDelay/2)); cmd != fleetCmdNone || st.send != nil {
			t.Fatalf("double-tap R: cmd = %v send = %v", cmd, st.send)
		}
		if cmd := st.handleKey("R", false, moved.Add(fleetLeanPickDelay)); cmd != fleetCmdSend || st.send.CardID != "b" {
			t.Fatalf("R the delay later: cmd = %v send = %+v", cmd, st.send)
		}
	})

	t.Run("arrow move waits too", func(t *testing.T) {
		st := fleetDrawn(fleetTestState(views(), now), now)
		at := now.Add(5 * time.Second)
		st.handleKey(KeyDown, false, at)
		if cmd := st.handleKey("R", false, at); cmd != fleetCmdNone || st.send != nil {
			t.Fatalf("R right after an arrow: cmd = %v", cmd)
		}
		fleetDrawn(st, at)
		if cmd := st.handleKey("R", false, at.Add(fleetLeanPickDelay)); cmd != fleetCmdSend || st.send.CardID != "b" {
			t.Fatalf("R the delay after the arrow's draw: cmd = %v send = %+v", cmd, st.send)
		}
	})

	for _, ev := range []inputEvent{
		{kind: eventMouse, mouse: mouseEvent{button: mouseWheelDown}},
		{kind: eventMouse, mouse: mouseEvent{button: mouseLeft}},
	} {
		t.Run(fmt.Sprintf("mouse %v plus R in one read", ev.mouse.button), func(t *testing.T) {
			st := fleetDrawn(fleetTestState(views(), now), now)
			// Aim at card b's list row from the hit map the draw recorded.
			for y := 0; y < 40; y++ {
				if i, ok := st.hit.listItemAt(y); ok && i == fleetItemIndex(st.items, "b") {
					ev.mouse.y = y
				}
			}
			if ev.mouse.button == mouseWheelDown {
				ev.mouse.y = st.hit.listY
			}
			at := now.Add(5 * time.Second)
			events := []inputEvent{ev, {kind: eventKey, key: "R"}}
			batch := fleetKeyBatch(events)
			for _, e := range events {
				if cmd := st.handleEvent(e, batch, at); cmd == fleetCmdSend {
					t.Fatalf("sent after %+v without a draw", e)
				}
			}
			if st.items[st.sel].Card.ID != "b" || st.send != nil || st.sending {
				t.Fatalf("selected %q send = %v", st.items[st.sel].Card.ID, st.send)
			}
		})
	}
}

func TestFleetViewDismissCard(t *testing.T) {
	now := time.Unix(1000, 0)
	st := fleetTestState(fleetTestView(fleetTestCard("a", "needs-you"), fleetTestCard("b", "needs-you")), now)
	if !st.canDismissCard() {
		t.Fatal("canDismissCard false on an open card with options")
	}
	if cmd := st.handleKey("X", true, now); cmd != fleetCmdNone || st.panel != nil {
		t.Fatalf("X in a paste: cmd = %v panel = %v", cmd, st.panel)
	}
	if cmd := st.handleKey("X", false, now); cmd != fleetCmdRender || st.panel == nil || !st.panel.dismiss || !st.panel.other {
		t.Fatalf("X: cmd = %v panel = %+v", cmd, st.panel)
	}
	st.panel.source = "http://h"
	// The answer is fixed: typing, backspace and a pasted Enter change nothing.
	fleetTypeKeys(st, "q1x", now)
	st.handleKey("\x7f", false, now)
	st.handleKey(KeyEnter, true, now.Add(time.Second))
	if st.panel == nil || st.panel.comment != fleetDismissCardText || st.send != nil {
		t.Fatalf("after keys: panel = %+v send = %v", st.panel, st.send)
	}
	if cmd := st.handleKey(KeyEnter, false, now.Add(fleetArmDelay-time.Millisecond)); cmd != fleetCmdNone || st.send != nil {
		t.Fatalf("early Enter: cmd = %v send = %v", cmd, st.send)
	}
	if cmd := st.handleKey(KeyEnter, false, now.Add(fleetArmDelay)); cmd != fleetCmdSend {
		t.Fatalf("armed Enter: cmd = %v", cmd)
	}
	want := fleetSayRequest{Source: "http://h", Text: "Andy decides on a: " + fleetDismissCardText, CardID: "a", CardHash: "h-a", Other: true}
	if st.send == nil || *st.send != want {
		t.Fatalf("send = %+v, want %+v", st.send, want)
	}
	st.send = nil
	st.applySend(fleetSendResult{CardID: "a", Out: fleetSayOutcome{Status: 200, Result: fleetSayResult{OK: true}}}, now)
	if st.toast != "sent: dismissed" || st.justSent != "a" {
		t.Fatalf("toast = %q justSent = %q", st.toast, st.justSent)
	}
}

func TestFleetViewDismissCardCancelAndRefusals(t *testing.T) {
	now := time.Unix(1000, 0)
	st := fleetTestState(fleetTestView(fleetTestCard("a", "needs-you")), now)
	st.handleKey("X", false, now)
	if cmd := st.handleKey(KeyEsc, false, now); cmd != fleetCmdRender || st.panel != nil {
		t.Fatalf("Esc: cmd = %v panel = %v", cmd, st.panel)
	}
	// o after a cancelled X opens an empty Other box, not the dismiss text.
	st.handleKey("o", false, now)
	if st.panel == nil || st.panel.dismiss || st.panel.comment != "" {
		t.Fatalf("o after X: panel = %+v", st.panel)
	}
	st.panel = nil
	st.sending = true
	if st.handleKey("X", false, now); st.panel != nil || st.canDismissCard() {
		t.Fatal("X must not open while a send runs")
	}
	c := fleetTestCard("a", "needs-you")
	c.Options = nil
	st = fleetTestState(fleetTestView(c), now)
	if st.handleKey("X", false, now); st.panel != nil || st.canDismissCard() {
		t.Fatal("X must not open on a card with no options")
	}
}
