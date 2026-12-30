package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type queueState struct {
	Outbox   []fleetOutboxView      `json:"outbox"`
	Answered map[string]fleetAnswer `json:"answered"`
}

func readQueueState(t *testing.T, rig *sayRig) queueState {
	t.Helper()
	_, raw := rigOutbox(t, rig)
	var st queueState
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func (rig *sayRig) tickAfter(d time.Duration) {
	rig.now = rig.now.Add(d)
	rig.s.fleetOutboxTick()
}

const queuedCard = `{"text":"hi","cardId":"dr-1","requestId":"req-card-1"}`

// The answer to a queued send may not wait for another send (sayMu) or for a
// session list: both take longer than a client waits on a loaded host.
func TestFleetQueueAnswersAtOnceAndShowsTheCardQueued(t *testing.T) {
	rig, p := newPaneRig(t, []Session{fleetRow()})
	sayCards(t, rig, dr1Card)
	collect := rig.s.collect
	rig.s.collect = func() ([]Session, error) { t.Error("a queueing handler listed the sessions"); return nil, nil }
	rig.s.fleet.sayMu.Lock()
	done := make(chan fleetSayResult, 1)
	go func() { _, res := rig.post(t, queuedCard, nil); done <- res }()
	select {
	case res := <-done:
		if !res.OK || !res.Held || res.OutboxID != "req-card-1" {
			t.Fatalf("%+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the handler waited for sayMu")
	}
	rig.s.fleet.sayMu.Unlock()
	rig.s.collect = collect

	st := readQueueState(t, rig)
	if a := st.Answered["dr-1"]; a.latest().Status != fleetAttemptQueued || a.CardHash == "" {
		t.Fatalf("answered %+v", st.Answered)
	}
	// A second answer from another client is refused, on both paths.
	if _, res := rig.post(t, `{"text":"hi","cardId":"dr-1","requestId":"req-card-2"}`, nil); res.Code != "already_answered" {
		t.Fatalf("%+v", res)
	}
	if _, res := rig.post(t, cardHi, nil); res.Code != "already_answered" {
		t.Fatalf("%+v", res)
	}

	// The box is busy for an hour; the answer still goes out.
	p.box = "Andy is typing"
	for i := 0; i < 20; i++ {
		rig.tickAfter(3 * time.Minute)
	}
	if len(p.typed) != 0 {
		t.Fatalf("typed %q", p.typed)
	}
	p.box = ""
	rig.tickAfter(time.Minute)
	st = readQueueState(t, rig)
	if len(p.typed) != 1 || st.Answered["dr-1"].latest().Status != fleetAttemptSent || len(st.Answered["dr-1"].Attempts) != 1 ||
		st.Outbox[0].Status != fleetOutboxSent {
		t.Fatalf("typed %q state %+v", p.typed, st)
	}
}

// A client that got no answer posts the same id again, for as long as it
// takes, across a server restart too: one delivery.
func TestFleetQueueSameIDIsOneSend(t *testing.T) {
	rig, p := newPaneRig(t, []Session{fleetRow()})
	path := filepath.Join(t.TempDir(), "state", "outbox.json")
	rig.s.fleet.outbox.path = path
	const body = `{"text":"hello","requestId":"req-hello"}`
	for i := 0; i < 2; i++ {
		if _, res := rig.post(t, body, nil); !res.OK || !res.Held {
			t.Fatalf("%+v", res)
		}
	}
	restart := func() {
		rig.s.fleet.outbox = fleetOutbox{path: path}
		rig.s.fleet.outbox.load()
		rig.s.fleet.leftover = nil
	}
	restart()
	rig.tickAfter(time.Second)
	if len(p.typed) != 1 || p.typed[0] != "hello" {
		t.Fatalf("typed %q", p.typed)
	}
	restart()
	rig.now = rig.now.Add(3 * time.Hour)
	if _, res := rig.post(t, body, nil); !res.OK {
		t.Fatalf("%+v", res)
	}
	rig.tickAfter(time.Second)
	if len(p.typed) != 1 {
		t.Fatalf("typed %q", p.typed)
	}
}

// A card that changed while its answer waited is not answered, and the text
// comes back.
func TestFleetQueueChangedCardIsDroppedWithItsText(t *testing.T) {
	rig, p := newPaneRig(t, []Session{fleetRow()})
	sayCards(t, rig, dr1Card)
	rig.post(t, queuedCard, nil)
	sayCards(t, rig, strings.Replace(dr1Card, "Merge DR-1?", "Close DR-1?", 1))
	rig.tickAfter(time.Second)
	st := readQueueState(t, rig)
	o := st.Outbox[0]
	if len(p.typed) != 0 || o.Status != fleetOutboxDropped || o.Code != "card_changed" || o.Text != "hi" || len(st.Answered) != 0 {
		t.Fatalf("typed %q state %+v", p.typed, st)
	}
}

// The server stopped right after the keys went out.
func TestFleetQueueRestartNeverTypesTwice(t *testing.T) {
	for _, tc := range []struct{ name, box, want string }{
		{"the box holds it", longSay, fleetOutboxSent},
		{"the box is empty", "", fleetOutboxUnconfirmed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig, p := newPaneRig(t, []Session{fleetRow()})
			rig.s.fleet.outbox.items = []*fleetOutboxItem{{ID: "req-typed", Text: longSay, Status: fleetOutboxQueued,
				Direct: true, Typed: true, TypedSID: "sid", QueuedAt: rig.now}}
			p.box = tc.box
			for i := 0; i < 10; i++ {
				rig.tickAfter(time.Minute)
			}
			st := readQueueState(t, rig)
			if len(p.typed) != 0 || len(st.Outbox) != 1 || st.Outbox[0].Status != tc.want {
				t.Fatalf("typed %q outbox %+v", p.typed, st.Outbox)
			}
		})
	}
}

// Enter takes only after the server stopped looking: that is a delivery.
func TestFleetQueueLateEnterIsSent(t *testing.T) {
	rig, p := newPaneRig(t, []Session{fleetRow()})
	p.stuck = true
	rig.post(t, sayBody(t, map[string]any{"text": longSay, "requestId": "req-late1"}), nil)
	rig.tickAfter(time.Second)
	if st := readQueueState(t, rig); st.Outbox[0].Status != fleetOutboxQueued || len(p.typed) != 1 {
		t.Fatalf("typed %q outbox %+v", p.typed, st.Outbox)
	}
	p.box, p.stuck = "", false
	rig.tickAfter(5 * time.Second)
	if st := readQueueState(t, rig); st.Outbox[0].Status != fleetOutboxSent || len(p.typed) != 1 {
		t.Fatalf("typed %q outbox %+v", p.typed, st.Outbox)
	}
}

// The box still holds it later: the worker presses Enter by itself.
func TestFleetQueueStuckTextIsSubmittedLater(t *testing.T) {
	rig, p := newPaneRig(t, []Session{fleetRow()})
	p.stuck = true
	rig.post(t, sayBody(t, map[string]any{"text": longSay, "requestId": "req-stuck"}), nil)
	rig.tickAfter(time.Second)
	p.stuck = false
	rig.tickAfter(5 * time.Second)
	if st := readQueueState(t, rig); st.Outbox[0].Status != fleetOutboxSent || len(p.typed) != 1 || p.box != "" {
		t.Fatalf("typed %q outbox %+v", p.typed, st.Outbox)
	}
}

func TestFleetQueueTmuxErrorIsRetried(t *testing.T) {
	rig, p := newPaneRig(t, []Session{fleetRow()})
	typeText := rig.s.fleet.typeText
	rig.s.fleet.typeText = func(string, string) error { return errors.New("tmux is gone") }
	rig.post(t, `{"text":"hello","requestId":"req-tmux1"}`, nil)
	rig.tickAfter(time.Second)
	rig.s.fleet.typeText = typeText
	rig.tickAfter(5 * time.Second)
	if st := readQueueState(t, rig); st.Outbox[0].Status != fleetOutboxSent || len(p.typed) != 1 {
		t.Fatalf("typed %q outbox %+v", p.typed, st.Outbox)
	}
}

// One batch is one message; an answer whose card moved meanwhile stays out.
func TestFleetQueueBatch(t *testing.T) {
	rig, p := newPaneRig(t, []Session{fleetRow()})
	one := dr1Card
	two := one[:len(one)-1] + "," + strings.Replace(one, `"dr-1"`, `"dr-2"`, 1)[1:]
	sayCards(t, rig, two)
	state, _ := rig.s.loadFleetState()
	hashes := fleetCardHashes(fleetDecisionCards(state))
	body, _ := json.Marshal(map[string]any{"requestId": "req-batch", "answers": []map[string]string{
		{"text": "first", "cardId": "dr-1", "cardHash": hashes["dr-1"], "optionKey": "yes"},
		{"text": "second", "cardId": "dr-2", "cardHash": hashes["dr-2"], "optionKey": "yes"},
		{"text": "third", "cardId": "dr-3", "cardHash": "x", "optionKey": "yes"},
	}})
	r := httptest.NewRequest("POST", "/fleet/say/batch", strings.NewReader(string(body)))
	r.Header.Set("Authorization", "Bearer tok")
	w := httptest.NewRecorder()
	fleetMux(rig.s).ServeHTTP(w, r)
	var res fleetSayBatchResult
	if json.Unmarshal(w.Body.Bytes(), &res) != nil || !res.OK || len(res.Results) != 3 ||
		!res.Results[0].Held || !res.Results[1].Held || res.Results[2].Code != "card_gone" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	sayCards(t, rig, one)
	rig.tickAfter(time.Second)
	st := readQueueState(t, rig)
	if len(p.typed) != 1 || p.typed[0] != "first" || st.Answered["dr-1"].latest().Status != fleetAttemptSent {
		t.Fatalf("typed %q state %+v", p.typed, st)
	}
	var dropped []fleetOutboxView
	for _, o := range st.Outbox {
		if o.Status == fleetOutboxDropped {
			dropped = append(dropped, o)
		}
	}
	if len(dropped) != 1 || dropped[0].Text != "second" || dropped[0].Code != "card_gone" {
		t.Fatalf("outbox %+v", st.Outbox)
	}
}

// A message to another session queues too, is not held up by FLEET's own
// queue, and comes back when that session has ended.
func TestFleetQueueSession(t *testing.T) {
	desk := Session{PID: 9, Name: "CHAT", SessionID: "chat-session-1", Status: "idle", Tmux: "chat:0.0"}
	rows := []Session{fleetRow(), desk}
	rig, p := newPaneRig(t, nil)
	rig.s.collect = func() ([]Session, error) { return rows, nil }
	var targets []string
	typeText := rig.s.fleet.typeText
	rig.s.fleet.typeText = func(target, text string) error { targets = append(targets, target); return typeText(target, text) }
	capture := rig.s.fleet.capture
	rig.s.fleet.capture = func(target string) (string, error) {
		if strings.HasPrefix(target, "=fleet") {
			return boxCapture("Andy is typing"), nil
		}
		return capture(target)
	}
	say := func(text, id string) fleetSayResult {
		t.Helper()
		b, _ := json.Marshal(map[string]string{"target": "chat", "text": text, "sid": "chat-session-1", "requestId": id})
		r := httptest.NewRequest("POST", "/fleet/session/say", strings.NewReader(string(b)))
		r.Header.Set("Authorization", "Bearer tok")
		w := httptest.NewRecorder()
		fleetMux(rig.s).ServeHTTP(w, r)
		var res fleetSayResult
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &res) != nil {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		return res
	}
	rig.post(t, `{"text":"for FLEET","requestId":"req-fleet1"}`, nil)
	if res := say("for chat", "req-chat-1"); !res.Held {
		t.Fatalf("%+v", res)
	}
	rig.tickAfter(time.Second)
	if len(targets) != 1 || !strings.HasPrefix(targets[0], "=chat") || p.typed[0] != "for chat" {
		t.Fatalf("targets %q typed %q", targets, p.typed)
	}

	say("too late", "req-chat-2")
	rows = []Session{fleetRow()}
	rig.tickAfter(time.Second)
	find := func() fleetOutboxView {
		for _, o := range readQueueState(t, rig).Outbox {
			if o.ID == "req-chat-2" {
				return o
			}
		}
		t.Fatal("item missing")
		return fleetOutboxView{}
	}
	if o := find(); o.Status != fleetOutboxQueued {
		t.Fatalf("one missed listing dropped it: %+v", o)
	}
	rig.tickAfter(fleetOutboxGoneFor + time.Second)
	if o := find(); o.Status != fleetOutboxDropped || o.Text != "too late" || o.Target != "chat" || o.SID != "chat-session-1" {
		t.Fatalf("%+v", o)
	}
}

func TestFleetQueueRevokeKeepsTheTUIsItems(t *testing.T) {
	var o fleetOutbox
	now := time.Now()
	o.add(&fleetOutboxItem{ID: "from-page", Text: "a", Cookie: true}, now)
	o.add(&fleetOutboxItem{ID: "from-tui1", Text: "b"}, now)
	o.dropQueued("revoked", now)
	v := o.view(now)
	if v[0].Status != fleetOutboxDropped || v[0].Text != "" || v[1].Status != fleetOutboxQueued {
		t.Fatalf("%+v", v)
	}
}

// A revoke that hits an item while it is being typed holds across a restart,
// and no later send presses Enter on that text.
func TestFleetQueueRevokeDuringTyping(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outbox.json")
	rig, p := newPaneRig(t, []Session{fleetRow()})
	ob := &rig.s.fleet.outbox
	ob.path = path
	p.stuck = true
	ob.add(&fleetOutboxItem{ID: "from-page", Text: longSay, Cookie: true, Direct: true}, rig.now)
	enter := rig.s.fleet.pressEnter
	rig.s.fleet.pressEnter = func(target string) error {
		rig.s.fleet.revokes.Add(1)
		ob.dropQueued("revoked", rig.now)
		return enter(target)
	}
	rig.tickAfter(time.Second)
	if v := ob.view(rig.now); v[0].Status != fleetOutboxDropped || len(rig.s.fleet.leftover) != 0 {
		t.Fatalf("%+v leftover %+v", v, rig.s.fleet.leftover)
	}

	ob.items = []*fleetOutboxItem{{ID: "mid-flight", Text: "x", Status: fleetOutboxQueued, Cookie: true, Revoked: true, RevokedAt: rig.now}}
	ob.mu.Lock()
	ob.saveLocked()
	ob.mu.Unlock()
	fresh := fleetOutbox{path: path}
	fresh.load()
	if v := fresh.view(rig.now); len(v) != 1 || v[0].Status != fleetOutboxDropped || v[0].Text != "" {
		t.Fatalf("%+v", v)
	}
}

// A page login revoked between a request's login check and its queueing.
func TestFleetQueueRevokeBeforeQueueing(t *testing.T) {
	rig, _ := newPaneRig(t, []Session{fleetRow()})
	rig.s.fleet.secret = "new-secret"
	res := rig.s.fleetQueue(&fleetOutboxItem{ID: "old-login", Text: "a"}, "old-secret")
	if res.OK || fleetQueueStatus(res) != http.StatusUnauthorized || rig.s.fleet.outbox.has("old-login") {
		t.Fatalf("%+v", res)
	}
	if res := rig.s.fleetQueue(&fleetOutboxItem{ID: "new-login", Text: "a"}, "new-secret"); !res.OK {
		t.Fatalf("%+v", res)
	}
}

// Nothing is accepted, and nothing typed, that is not on disk; and nothing is
// typed for a login revoked while the worker has the item.
func TestFleetQueueNoSaveNoKeys(t *testing.T) {
	rig, _ := newPaneRig(t, []Session{fleetRow()})
	ob := &rig.s.fleet.outbox
	typed := 0
	typeText := rig.s.fleet.typeText
	rig.s.fleet.typeText = func(pane, text string) error { typed++; return typeText(pane, text) }
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(file, "outbox.json") // its directory is a file

	ob.path = bad
	if res := rig.s.fleetQueue(&fleetOutboxItem{ID: "not-saved", Text: longSay}, ""); res.OK || res.Code != "save_failed" || ob.has("not-saved") {
		t.Fatalf("%+v", res)
	}
	ob.path = ""
	rig.s.fleetQueue(&fleetOutboxItem{ID: "saved-one", Text: longSay}, "")
	ob.path = bad
	rig.tickAfter(time.Second)
	if v := ob.view(rig.now); typed != 0 || v[0].Status != fleetOutboxQueued || ob.items[0].Typed {
		t.Fatalf("typed %d %+v", typed, v)
	}
	ob.path = ""
	ob.items[0].Revoked = true
	if code := ob.setTyped("saved-one", "s", true, rig.now); code != "revoked" {
		t.Fatalf("code %q", code)
	}
}

// A typed text that stays in the box past the leftover's life ends as
// unconfirmed: never as sent, and it does not block the queue again.
func TestFleetQueueStuckTextEndsUnconfirmed(t *testing.T) {
	for _, restart := range []bool{false, true} {
		rig, p := newPaneRig(t, []Session{fleetRow()})
		ob := &rig.s.fleet.outbox
		p.stuck = true
		rig.s.fleetQueue(&fleetOutboxItem{ID: "stuck-one", Text: longSay}, "")
		rig.tickAfter(time.Second)
		if !ob.items[0].Typed {
			t.Fatal("not typed")
		}
		if restart {
			ob.items[0].seen, rig.s.fleet.leftover = false, nil
			rig.tickAfter(time.Minute)
		}
		rig.now = rig.now.Add(fleetLeftoverTTL + time.Minute)
		rig.s.fleetLeftoverTick() // forgets the leftover first
		rig.tickAfter(time.Second)
		if v := ob.view(rig.now); v[0].Status != fleetOutboxUnconfirmed {
			t.Fatalf("restart %v: %+v", restart, v)
		}
	}
}

// The same words for another card, or a while later, are another message.
func TestFleetQueueSameTextTwice(t *testing.T) {
	var o fleetOutbox
	now := time.Now()
	item := func(id, card string) *fleetOutboxItem {
		it := &fleetOutboxItem{ID: id, Text: "Approve", Direct: true}
		if card != "" {
			it.Answers = []fleetQueuedAnswer{{CardID: card, Text: "Approve"}}
		}
		return it
	}
	for _, tc := range []struct {
		id, card string
		after    time.Duration
		want     string
	}{
		{"a", "c1", 0, ""}, {"b", "c2", 0, ""}, {"c", "", 0, ""},
		{"d", "", time.Second, "double_tap"}, {"e", "", time.Minute, ""},
	} {
		if got := o.add(item(tc.id, tc.card), now.Add(tc.after)); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.id, got, tc.want)
		}
	}
}
