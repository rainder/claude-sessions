package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// spoolHost is a FLEET service that answers say posts with answer (nil: 503)
// and records their bodies.
type spoolHost struct {
	srv    *httptest.Server
	mu     sync.Mutex
	bodies []map[string]any
	answer func(body map[string]any) (int, string)
}

func newSpoolHost(t *testing.T) *spoolHost {
	h := &spoolHost{}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fleet/state" {
			io.WriteString(w, `{"fleet":{"alive":true}}`)
			return
		}
		data, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(data, &body)
		h.mu.Lock()
		defer h.mu.Unlock()
		h.bodies = append(h.bodies, body)
		if h.answer == nil {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		status, out := h.answer(body)
		w.WriteHeader(status)
		io.WriteString(w, out)
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *spoolHost) set(f func(map[string]any) (int, string)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.answer = f
}

func (h *spoolHost) seen() []map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]map[string]any(nil), h.bodies...)
}

func spoolAccept(b map[string]any) (int, string) {
	id, _ := b["requestId"].(string)
	return 200, `{"ok":true,"held":true,"outboxId":"` + id + `"}`
}

// source is a TUI process: its fleetLocal with a spool over dir.
func (h *spoolHost) source(t *testing.T, dir string) *fleetLocal {
	t.Helper()
	src := &fleetLocal{connect: func() (*fleetClient, fleetStateView, error) {
		c := newFleetClient(h.srv.URL, "tok")
		v, err := c.GetState()
		return c, v, err
	}}
	src.spool = newFleetSpool(src, dir)
	return src
}

func spoolFiles(t *testing.T, dir string) int {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return len(files)
}

// The reported failure: the server is too slow to answer. The send counts as
// queued, the card shows it, the TUI may quit, and the next one delivers it
// under the same id.
func TestFleetSpoolSlowServerLosesNothing(t *testing.T) {
	h, dir := newSpoolHost(t), t.TempDir()
	src := h.source(t, dir)
	if _, err := src.State(); err != nil {
		t.Fatal(err)
	}
	// A state read that hangs holds src.mu; a send must not wait for it.
	src.mu.Lock()
	r := fleetSendVia(src)(fleetSayRequest{Source: h.srv.URL, Text: "Andy decides on a: later", CardID: "a", CardHash: "h-a", Other: true})
	src.mu.Unlock()
	if r.CheckErr != nil || !r.Out.Result.OK || r.Out.Result.Code != fleetCodeSpooled {
		t.Fatalf("%+v", r)
	}
	v := fleetTestView(fleetTestCard("a", "needs-you"))
	v.Source = h.srv.URL
	if a := src.spool.overlay(v).Answered["a"]; a.latest().Status != fleetAttemptQueued || a.latest().Label != fleetOtherLabel {
		t.Fatalf("overlay %+v", a)
	}
	if len(v.Answered) != 0 {
		t.Fatal("overlay changed the state it was given")
	}

	h.set(spoolAccept)
	next := h.source(t, dir)
	next.spool.retryDue(time.Now())
	got := h.seen()
	if len(got) != 2 || got[0]["requestId"] != got[1]["requestId"] || got[1]["text"] != "Andy decides on a: later" {
		t.Fatalf("posts %v", got)
	}
	next.spool.retryDue(time.Now().Add(time.Hour))
	if len(h.seen()) != 2 {
		t.Fatal("a taken send was posted again")
	}
	// Kept until the server says it was typed.
	id := got[0]["requestId"].(string)
	v.Outbox = []fleetOutboxView{{ID: id, Status: fleetOutboxQueued}}
	next.spool.settle(v)
	if spoolFiles(t, dir) != 1 {
		t.Fatal("forgotten while still queued")
	}
	v.Outbox[0].Status = fleetOutboxSent
	next.spool.settle(v)
	if spoolFiles(t, dir) != 0 {
		t.Fatal("a sent entry stays")
	}
}

// A later message never overtakes one that is still on its way.
func TestFleetSpoolKeepsOrder(t *testing.T) {
	h := newSpoolHost(t)
	src := h.source(t, t.TempDir())
	src.State()
	send := fleetSendVia(src)
	send(fleetSayRequest{Source: h.srv.URL, Text: "one"})
	h.set(spoolAccept)
	if r := send(fleetSayRequest{Source: h.srv.URL, Text: "two"}); r.Out.Result.Code != fleetCodeSpooled {
		t.Fatalf("%+v", r)
	}
	later := time.Now().Add(time.Minute)
	src.spool.retryDue(later)
	src.spool.retryDue(later)
	var texts []string
	for _, b := range h.seen() {
		texts = append(texts, b["text"].(string))
	}
	if strings.Join(texts, ",") != "one,one,two" {
		t.Fatalf("posts %v", texts)
	}
}

func TestFleetSpoolGivesTextBack(t *testing.T) {
	now := time.Now()
	h := newSpoolHost(t)
	h.set(func(map[string]any) (int, string) { return 200, `{"ok":false,"code":"card_changed"}` })
	src := h.source(t, t.TempDir())
	src.State()
	st := &fleetViewState{}
	st.chatDraft = newTextEditor(sendKeysMaxLen)
	st.chatDraft.SetText("half a thought")
	r := fleetSendVia(src)(fleetSayRequest{Source: h.srv.URL, Text: "Andy decides on a: later", CardID: "a", CardHash: "h", Other: true})
	if r.Out.Result.OK {
		t.Fatalf("%+v", r)
	}
	st.applySpool(src.spool, now)
	if got := st.chatDraft.Text(); got != "half a thought\nAndy decides on a: later" || !strings.Contains(st.toast, "back in the chat") {
		t.Fatalf("draft %q toast %q", got, st.toast)
	}
	st.applySpool(src.spool, now)
	if strings.Count(st.chatDraft.Text(), "later") != 1 {
		t.Fatal("given back twice")
	}

	// The server took it and dropped it later: its session ended.
	h.set(spoolAccept)
	if r := fleetSessionSayVia(src)(fleetSessionSayRequest{Source: h.srv.URL, Target: "dr-1", SID: "s1", Text: "do it"}); !r.Out.Result.Held {
		t.Fatalf("%+v", r)
	}
	id := h.seen()[1]["requestId"].(string)
	src.spool.settle(fleetStateView{Source: h.srv.URL, Outbox: []fleetOutboxView{{ID: id, Status: fleetOutboxDropped, Code: "gone"}}})
	st.applySpool(src.spool, now)
	// No chat opens on it any more, so the text goes to the FLEET chat.
	if got := st.chatDraft.Text(); !strings.HasSuffix(got, "\n(for dr-1, not sent) do it") {
		t.Fatalf("draft %q", got)
	}
}

func TestFleetSpoolOldServer(t *testing.T) {
	h := newSpoolHost(t)
	h.set(func(b map[string]any) (int, string) {
		if b["requestId"] != nil {
			return 400, "bad json\n"
		}
		return 200, `{"ok":true}`
	})
	dir := t.TempDir()
	src := h.source(t, dir)
	src.State()
	if r := fleetSendVia(src)(fleetSayRequest{Source: h.srv.URL, Text: "hello"}); !r.Out.Result.OK || r.Out.Result.Held {
		t.Fatalf("%+v", r)
	}
	if spoolFiles(t, dir) != 0 {
		t.Fatal("entry left")
	}
}

// The loop moves the card to SENT as soon as the send is queued, with no new
// state, and keeps the age of the state it shows.
func TestFleetLoopShowsQueuedAnswer(t *testing.T) {
	now := time.Now()
	h := newSpoolHost(t)
	src := h.source(t, t.TempDir())
	src.State()
	v := fleetTestView(fleetTestCard("a", "needs-you"), fleetTestCard("b", "needs-you"))
	v.Source = h.srv.URL
	l := &fleetLoop{st: &fleetViewState{}, spool: src.spool, raw: &v}
	l.st.applyState(v, nil, now.Add(-time.Minute))
	l.st.missed = "service not answering"
	fleetSendVia(src)(fleetSayRequest{Source: h.srv.URL, Text: "Merge now", CardID: "a", CardHash: "h-a", OptionKey: "yes"})
	l.showSpool(now)
	i := fleetItemIndex(l.st.all, "a")
	if l.st.all[i].Section != fleetSecSent || !l.st.readAt.Equal(now.Add(-time.Minute)) || l.st.missed == "" {
		t.Fatalf("item %+v readAt %v missed %q", l.st.all[i], l.st.readAt, l.st.missed)
	}
	if out := strings.Join(fleetExpandedLines(l.st, l.st.all[i], 100, now), "\n"); !strings.Contains(out, "queued — FLEET gets it") {
		t.Fatalf("card:\n%s", out)
	}
}

// TUI spool against the real server: queued, typed once, settled.
func TestFleetSpoolWithRealServer(t *testing.T) {
	rig, p := newPaneRig(t, []Session{fleetRow()})
	srv := httptest.NewServer(fleetMux(rig.s))
	defer srv.Close()
	src := &fleetLocal{connect: func() (*fleetClient, fleetStateView, error) {
		c := newFleetClient(srv.URL, "tok")
		v, err := c.GetState()
		return c, v, err
	}}
	dir := t.TempDir()
	src.spool = newFleetSpool(src, dir)
	if _, err := src.State(); err != nil {
		t.Fatal(err)
	}
	if r := fleetSendVia(src)(fleetSayRequest{Source: srv.URL, Text: "hello"}); !r.Out.Result.Held || r.Out.Result.Code != "" {
		t.Fatalf("%+v", r)
	}
	rig.tickAfter(time.Second)
	v, err := src.State()
	if err != nil {
		t.Fatal(err)
	}
	src.spool.settle(v)
	if len(p.typed) != 1 || p.typed[0] != "hello" || spoolFiles(t, dir) != 0 {
		t.Fatalf("typed %q files %d", p.typed, spoolFiles(t, dir))
	}
}
