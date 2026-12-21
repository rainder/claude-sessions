package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// ticketPageFake stubs the server's cu (cuFetchBinFunc) and the summarizer.
// release, when set, holds cu until it is closed.
type ticketPageFake struct {
	mu      sync.Mutex
	bins    []string
	ids     []string
	release chan struct{}
	cuErr   error
	sumErr  error
	summary string
}

func (f *ticketPageFake) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.ids)
}

func stubTicketPage(t *testing.T) *ticketPageFake {
	t.Helper()
	resetSummarizer(t)
	f := &ticketPageFake{summary: "A short summary."}
	prevBin, prevClaude := cuFetchBinFunc, claudeSummarizeFunc
	t.Cleanup(func() { cuFetchBinFunc, claudeSummarizeFunc = prevBin, prevClaude })
	cuFetchBinFunc = func(ctx context.Context, bin, id string) ([]byte, error) {
		f.mu.Lock()
		f.bins = append(f.bins, bin)
		f.ids = append(f.ids, id)
		rel := f.release
		f.mu.Unlock()
		if rel != nil {
			select {
			case <-rel:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if f.cuErr != nil {
			return nil, f.cuErr
		}
		return []byte("raw ticket text for " + id), nil
	}
	claudeSummarizeFunc = func(ctx context.Context, instruction string, input []byte) ([]byte, error) {
		if f.sumErr != nil {
			return nil, f.sumErr
		}
		return []byte(f.summary), nil
	}
	return f
}

type ticketPageBody struct {
	Card    string   `json:"card"`
	Ticket  string   `json:"ticket"`
	Tickets []string `json:"tickets"`
	State   string   `json:"state"`
	Text    string   `json:"text"`
	Reason  string   `json:"reason"`
	Code    string   `json:"code"`
}

func ticketGet(t *testing.T, rig *clarifyRig, card, ticket string) (int, ticketPageBody, string) {
	t.Helper()
	r := httptest.NewRequest("GET", "/fleet/ticket?card="+card+"&ticket="+ticket, nil)
	r.Header.Set("Authorization", "Bearer tok")
	w := httptest.NewRecorder()
	fleetMux(rig.s).ServeHTTP(w, r)
	var b ticketPageBody
	_ = json.Unmarshal(w.Body.Bytes(), &b)
	return w.Code, b, w.Body.String()
}

// ticketWait polls until the answer is no longer pending.
func ticketWait(t *testing.T, rig *clarifyRig, card, ticket string) ticketPageBody {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		code, b, raw := ticketGet(t, rig, card, ticket)
		if code != http.StatusOK {
			t.Fatalf("status %d: %s", code, raw)
		}
		if b.State != "pending" {
			return b
		}
		if time.Now().After(deadline) {
			t.Fatal("still pending after 5s")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

const ticketPageCards = `[{"id":"c1","kind":"needs-you","title":"DR-10: fix it, see FR-20","summary":"Also DR-10 and OPS-3."}]`

func TestFleetTicketOK(t *testing.T) {
	rig := newClarifyRig(t)
	rig.cards(t, ticketPageCards)
	f := stubTicketPage(t)
	f.release = make(chan struct{})

	code, b, raw := ticketGet(t, rig, "c1", "FR-20")
	if code != http.StatusOK || b.State != "pending" {
		t.Fatalf("first GET: %d %s", code, raw)
	}
	want := fleetCardTicketIDs(cardFromJSON(t, `{"id":"c1","kind":"needs-you","title":"DR-10: fix it, see FR-20","summary":"Also DR-10 and OPS-3."}`))
	if !reflect.DeepEqual(b.Tickets, want) || !reflect.DeepEqual(want, []string{"DR-10", "FR-20", "OPS-3"}) {
		t.Fatalf("tickets %q, want %q", b.Tickets, want)
	}
	if b.Card != "c1" || b.Ticket != "FR-20" {
		t.Fatalf("card/ticket %q %q", b.Card, b.Ticket)
	}
	// A second GET while the fetch runs starts no second one.
	if code, b, _ := ticketGet(t, rig, "c1", "FR-20"); code != http.StatusOK || b.State != "pending" {
		t.Fatalf("second GET: %d %q", code, b.State)
	}
	close(f.release)
	b = ticketWait(t, rig, "c1", "FR-20")
	if b.State != "ready" || b.Text != "A short summary." || b.Reason != "" {
		t.Fatalf("after fetch: %+v", b)
	}
	if n := f.calls(); n != 1 {
		t.Fatalf("cu ran %d times, want 1", n)
	}
	// Cached: a later GET answers ready without a fetch.
	if _, b, _ := ticketGet(t, rig, "c1", "FR-20"); b.State != "ready" {
		t.Fatalf("cached GET: %+v", b)
	}
	if n := f.calls(); n != 1 {
		t.Fatalf("cu ran %d times after a cached GET, want 1", n)
	}
}

func TestFleetTicketDegradedIsReady(t *testing.T) {
	rig := newClarifyRig(t)
	rig.cards(t, ticketPageCards)
	f := stubTicketPage(t)
	f.sumErr = errors.New("claude broke")
	ticketGet(t, rig, "c1", "DR-10")
	b := ticketWait(t, rig, "c1", "DR-10")
	if b.State != "ready" || !strings.Contains(b.Text, "summary unavailable") || !strings.Contains(b.Text, "raw ticket text for DR-10") {
		t.Fatalf("degraded: %+v", b)
	}
	if strings.ContainsRune(b.Text, '\x1b') {
		t.Fatalf("text holds an ESC: %q", b.Text)
	}
}

func TestFleetTicketDegradedHidesError(t *testing.T) {
	rig := newClarifyRig(t)
	rig.cards(t, ticketPageCards)
	f := stubTicketPage(t)
	f.sumErr = errors.New("exit status 1: SECRET-ERR from claude")
	ticketGet(t, rig, "c1", "DR-10")
	b := ticketWait(t, rig, "c1", "DR-10")
	_, _, raw := ticketGet(t, rig, "c1", "DR-10")
	if b.State != "ready" || strings.Contains(raw, "SECRET-ERR") || strings.Contains(raw, "exit status") {
		t.Fatalf("degraded leaked the error: %s", raw)
	}
	if !strings.HasPrefix(b.Text, "[summary unavailable]\n\n") || !strings.Contains(b.Text, "raw ticket text for DR-10") {
		t.Fatalf("degraded text %q", b.Text)
	}
}

func TestFleetTicketMustBeOnCard(t *testing.T) {
	rig := newClarifyRig(t)
	rig.cards(t, ticketPageCards)
	f := stubTicketPage(t)
	for _, tk := range []string{"DR-999", "dr-10", "DR-10x"} {
		code, b, raw := ticketGet(t, rig, "c1", tk)
		if code != http.StatusBadRequest || b.Code != "bad_ticket" {
			t.Fatalf("ticket %q: %d %s", tk, code, raw)
		}
	}
	time.Sleep(20 * time.Millisecond)
	if n := f.calls(); n != 0 {
		t.Fatalf("cu ran %d times", n)
	}
}

// TestFleetTicketDefaultsToFirst: no ticket means the card's first id.
func TestFleetTicketDefaultsToFirst(t *testing.T) {
	rig := newClarifyRig(t)
	rig.cards(t, ticketPageCards)
	f := stubTicketPage(t)
	code, b, raw := ticketGet(t, rig, "c1", "")
	if code != http.StatusOK || b.Ticket != "DR-10" || b.State != "pending" || !reflect.DeepEqual(b.Tickets, []string{"DR-10", "FR-20", "OPS-3"}) {
		t.Fatalf("%d %s", code, raw)
	}
	if b := ticketWait(t, rig, "c1", ""); b.State != "ready" || b.Ticket != "DR-10" {
		t.Fatalf("%+v", b)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !reflect.DeepEqual(f.ids, []string{"DR-10"}) {
		t.Fatalf("cu ids %q", f.ids)
	}
}

// TestFleetTicketControlBytesTitle: the server reads the title as the TUI
// does (fleetDisplayText), so its ids can differ from the raw text's; a
// request without a ticket still opens on the server's first id.
func TestFleetTicketControlBytesTitle(t *testing.T) {
	rig := newClarifyRig(t)
	rig.cards(t, `[{"id":"c1","kind":"needs-you","title":"DR-1\u001b[0m2: odd"}]`)
	stubTicketPage(t)
	code, b, raw := ticketGet(t, rig, "c1", "")
	if code != http.StatusOK || b.Ticket != "DR-12" || !reflect.DeepEqual(b.Tickets, []string{"DR-12"}) {
		t.Fatalf("%d %s", code, raw)
	}
	ticketWait(t, rig, "c1", "")
}

// TestFleetTicketCuPathOnlyOnStart: the cu path is resolved only when a
// fetch starts, never on a pending poll or a cached answer.
func TestFleetTicketCuPathOnlyOnStart(t *testing.T) {
	rig := newClarifyRig(t)
	rig.cards(t, ticketPageCards)
	f := stubTicketPage(t)
	f.release = make(chan struct{})
	var mu sync.Mutex
	n := 0
	rig.s.fleet.clarifyCuPath = func() string { mu.Lock(); n++; mu.Unlock(); return "/usr/bin/cu-test" }
	for range 3 {
		ticketGet(t, rig, "c1", "DR-10")
	}
	close(f.release)
	ticketWait(t, rig, "c1", "DR-10")
	ticketGet(t, rig, "c1", "DR-10")
	mu.Lock()
	defer mu.Unlock()
	if n != 1 {
		t.Fatalf("cu path resolved %d times, want 1", n)
	}
}

func TestFleetTicketCardGone(t *testing.T) {
	rig := newClarifyRig(t)
	rig.cards(t, ticketPageCards)
	stubTicketPage(t)
	code, b, raw := ticketGet(t, rig, "c2", "DR-10")
	if code != http.StatusConflict || b.Code != "card_gone" {
		t.Fatalf("%d %s", code, raw)
	}
}

func TestFleetTicketNoTicket(t *testing.T) {
	rig := newClarifyRig(t)
	// A raw ticket that is not a plain id gives no ids, as in the TUI.
	rig.cards(t, `[{"id":"c1","kind":"needs-you","title":"nothing here"},{"id":"c2","kind":"needs-you","ticket":"see DR-1","title":"DR-1: x"}]`)
	stubTicketPage(t)
	for _, id := range []string{"c1", "c2"} {
		code, b, raw := ticketGet(t, rig, id, "DR-1")
		if code != http.StatusNotFound || b.Code != "no_ticket" {
			t.Fatalf("%s: %d %s", id, code, raw)
		}
	}
}

func TestFleetTicketBadCard(t *testing.T) {
	rig := newClarifyRig(t)
	rig.cards(t, ticketPageCards)
	stubTicketPage(t)
	for _, id := range []string{"", "a%20b", "x%2Fy", strings.Repeat("a", 101)} {
		code, b, raw := ticketGet(t, rig, id, "DR-10")
		if code != http.StatusBadRequest || b.Code != "bad_request" {
			t.Fatalf("card %q: %d %s", id, code, raw)
		}
	}
}

func TestFleetTicketUnauthorized(t *testing.T) {
	rig := newClarifyRig(t)
	rig.cards(t, ticketPageCards)
	f := stubTicketPage(t)
	r := httptest.NewRequest("GET", "/fleet/ticket?card=c1&ticket=DR-10", nil)
	w := httptest.NewRecorder()
	fleetMux(rig.s).ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), `"unauthorized"`) {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control %q", got)
	}
	if n := f.calls(); n != 0 {
		t.Fatalf("cu ran %d times", n)
	}
}

func TestFleetTicketUsesWrapper(t *testing.T) {
	rig := newClarifyRig(t)
	rig.cards(t, ticketPageCards)
	f := stubTicketPage(t)
	ticketGet(t, rig, "c1", "OPS-3")
	ticketWait(t, rig, "c1", "OPS-3")
	f.mu.Lock()
	defer f.mu.Unlock()
	if !reflect.DeepEqual(f.bins, []string{"/usr/bin/cu-test"}) || !reflect.DeepEqual(f.ids, []string{"OPS-3"}) {
		t.Fatalf("bins %q ids %q", f.bins, f.ids)
	}
}

func TestFleetTicketFailed(t *testing.T) {
	rig := newClarifyRig(t)
	rig.cards(t, ticketPageCards)
	f := stubTicketPage(t)
	f.cuErr = errors.New("exit status 1: secret-token-text from stderr")
	ticketGet(t, rig, "c1", "DR-10")
	b := ticketWait(t, rig, "c1", "DR-10")
	if b.State != "failed" || b.Reason != "fetch_failed" || b.Text != "" {
		t.Fatalf("failed: %+v", b)
	}
	_, _, raw := ticketGet(t, rig, "c1", "DR-10")
	if strings.Contains(raw, "secret-token-text") || strings.Contains(raw, "exit status") {
		t.Fatalf("error text leaked: %s", raw)
	}
}

func TestFleetTicketTimeout(t *testing.T) {
	rig := newClarifyRig(t)
	rig.cards(t, ticketPageCards)
	f := stubTicketPage(t)
	f.release = make(chan struct{}) // never closed: cu waits for its context
	rig.s.fleet.ticketSum.timeout = 20 * time.Millisecond
	ticketGet(t, rig, "c1", "DR-10")
	b := ticketWait(t, rig, "c1", "DR-10")
	if b.State != "failed" || b.Reason != "timeout" {
		t.Fatalf("timeout: %+v", b)
	}
}

func TestFleetTicketDoneCard(t *testing.T) {
	rig := newClarifyRig(t)
	rig.cards(t, `[{"id":"d1","kind":"done","title":"DR-77: shipped","doneAt":"2026-10-26T11:00:00Z"}]`)
	stubTicketPage(t)
	code, b, raw := ticketGet(t, rig, "d1", "DR-77")
	if code != http.StatusOK || b.State != "pending" || !reflect.DeepEqual(b.Tickets, []string{"DR-77"}) {
		t.Fatalf("%d %s", code, raw)
	}
	if b := ticketWait(t, rig, "d1", "DR-77"); b.State != "ready" {
		t.Fatalf("%+v", b)
	}
}

func TestFleetTicketTextStripsControls(t *testing.T) {
	got := fleetTicketText("a\x1b[31mred\x1b[0m\tb\r\nc\x07d\u0085e")
	if strings.ContainsAny(got, "\x1b\r\x07\u0085") || !strings.Contains(got, "red") || !strings.Contains(got, "\nc") {
		t.Fatalf("%q", got)
	}
}

// fleetTicketIDsCases are cards both ticket-id readers must agree on.
var fleetTicketIDsCases = []struct {
	name string
	card map[string]any
}{
	{"raw ticket valid", map[string]any{"ticket": "DR-5", "title": "DR-6: x"}},
	{"raw ticket padded", map[string]any{"ticket": "  DR-5\t", "title": "x"}},
	{"raw ticket NEL padded", map[string]any{"ticket": "\u0085DR-5", "title": "x"}},
	{"raw ticket BOM", map[string]any{"ticket": "\ufeffDR-5", "title": "DR-6"}},
	{"raw ticket invalid", map[string]any{"ticket": "DR-5 and DR-6", "title": "DR-7: x"}},
	{"raw ticket lowercase", map[string]any{"ticket": "dr-5", "title": "DR-7"}},
	{"raw ticket blank", map[string]any{"ticket": "   ", "title": "DR-7"}},
	{"raw ticket not a string", map[string]any{"ticket": 5, "title": "DR-7"}},
	{"title two ids", map[string]any{"title": "DR-9090: blocks FR-12"}},
	{"summary ids", map[string]any{"title": "plain", "summary": "see OPS-1, then DR-2."}},
	{"duplicates", map[string]any{"ticket": "DR-1", "title": "DR-1 DR-2 DR-1", "summary": "DR-2 DR-3"}},
	{"more than nine", map[string]any{"title": "A-1 A-2 A-3 A-4 A-5 A-6 A-7 A-8", "summary": "A-9 A-10 A-11"}},
	{"lowercase", map[string]any{"title": "dr-1 Dr-2 dR-3"}},
	{"ten digits", map[string]any{"title": "DR-1234567890 and DR-123456789"}},
	{"word boundaries", map[string]any{"title": "ADR-1 DR-2abc X_DR-3 (DR-4) DR-5_"}},
	{"digits in prefix", map[string]any{"title": "A1B-2 1A-3 Z9-04"}},
	{"non-ascii neighbours", map[string]any{"title": "éDR-1 DR-2é 船DR-3"}},
	{"nothing", map[string]any{"title": "no ids"}},
	{"no title", map[string]any{}},
}

// TestFleetPageTicketIds runs the page's ticketIds (fleet.html) under node
// on fleetTicketIDsCases, so the page offers the ids fleetCardTicketIDs
// does. Skipped where node is not installed. Requests no longer depend on
// this parity: ticketIds only decides whether the button shows and its
// label; the sheet asks without a ticket and builds its chips from the
// server's answer (a title with control bytes can give the server other ids).
func TestFleetPageTicketIds(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	page := string(fleetPageHTML)
	i := strings.Index(page, "  // ticketIds mirrors")
	j := strings.Index(page, "  // ticketBtn:")
	if i < 0 || j < i {
		t.Fatal("fleet.html: ticketIds .. ticketBtn not found in order")
	}
	cards := make([]map[string]any, len(fleetTicketIDsCases))
	for k, c := range fleetTicketIDsCases {
		cards[k] = c.card
	}
	js, _ := json.Marshal(cards)
	src := `const str = v => typeof v === "string" ? v : (typeof v === "number" && isFinite(v) ? String(v) : "");` + page[i:j] +
		`console.log(JSON.stringify(` + string(js) + `.map(ticketIds)));`
	out, err := exec.Command(node, "-e", src).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v: %s", err, out)
	}
	var got [][]string
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("node output %q: %v", out, err)
	}
	if len(got) != len(fleetTicketIDsCases) {
		t.Fatalf("got %d results for %d cases", len(got), len(fleetTicketIDsCases))
	}
	for k, c := range fleetTicketIDsCases {
		b, _ := json.Marshal(c.card)
		want := fleetCardTicketIDs(cardFromJSON(t, string(b)))
		if want == nil {
			want = []string{}
		}
		if !reflect.DeepEqual(got[k], want) {
			t.Errorf("%s: page %q, Go %q", c.name, got[k], want)
		}
	}
}

// TestFleetPageTicketSheet pins the Ticket button and sheet wiring.
func TestFleetPageTicketSheet(t *testing.T) {
	page := string(fleetPageHTML)
	for _, need := range []string{
		`<dialog class="sheet ticket" id="ticket-sheet"`,
		`"clarify-sheet", "ticket-sheet"]) $(id).addEventListener("keydown"`,
		`el("button", "opt ticket-btn", el("span", "k", "T")`,
		`"Ticket: summary of " + ids[0] + " for " + cardHead(c).name`,
		"const tb = ticketBtn(c);",
		`"/fleet/ticket?card=" + encodeURIComponent(`,
		`"&ticket=" + encodeURIComponent(`,
		"Summarizing… (about a minute)",
		`"Summary unavailable (" + `,
		"const TICKET_POLL = 2000;",
	} {
		if !strings.Contains(page, need) {
			t.Errorf("fleet.html is missing %q", need)
		}
	}
}
