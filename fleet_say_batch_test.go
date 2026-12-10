package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// threeCards are three open needs-you cards, each with one option.
const threeCards = `[
{"id":"c1","kind":"needs-you","title":"One?","options":[{"key":"yes","label":"Yes 1","send":"Andy decides on c1: yes"}]},
{"id":"c2","kind":"needs-you","title":"Two?","options":[{"key":"yes","label":"Yes 2","send":"Andy decides on c2: yes"}]},
{"id":"c3","kind":"needs-you","title":"Three?","options":[{"key":"yes","label":"Yes 3","send":"Andy decides on c3: yes"}]}]`

func (rig *sayRig) postBatch(t *testing.T, body string) (int, fleetSayBatchResult) {
	t.Helper()
	r := httptest.NewRequest("POST", "http://ws.ts.net:8765/fleet/say/batch", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer tok")
	w := httptest.NewRecorder()
	fleetMux(rig.s).ServeHTTP(w, r)
	var res fleetSayBatchResult
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	return w.Code, res
}

// batchBody is a batch answering "yes" on each id with the rig's hash
// (hashes overrides one).
func batchBody(t *testing.T, rig *sayRig, hashes map[string]string, ids ...string) string {
	t.Helper()
	var answers []map[string]string
	for _, id := range ids {
		h, ok := hashes[id]
		if !ok {
			h = rigHash(t, rig, id)
		}
		answers = append(answers, map[string]string{"text": "Andy decides on " + id + ": yes", "cardId": id, "cardHash": h, "optionKey": "yes"})
	}
	return sayBody(t, map[string]any{"answers": answers})
}

func TestFleetSayBatchTypesOneMessage(t *testing.T) {
	rig := newSayRig(t, []Session{fleetRow()})
	sayCards(t, rig, threeCards)
	code, res := rig.postBatch(t, batchBody(t, rig, nil, "c1", "c2", "c3"))
	if code != 200 || !res.OK || len(res.Results) != 3 {
		t.Fatalf("%d %+v", code, res)
	}
	for i, r := range res.Results {
		if !r.OK {
			t.Fatalf("result %d = %+v", i, r)
		}
	}
	want := "Andy decides on c1: yes\nAndy decides on c2: yes\nAndy decides on c3: yes"
	if len(rig.typed) != 1 || rig.typed[0] != want || rig.enters != 1 {
		t.Fatalf("typed %q enters %d", rig.typed, rig.enters)
	}
	ans := rigAnswered(t, rig)
	for i, id := range []string{"c1", "c2", "c3"} {
		a := ans[id]
		w := fleetAttempt{OptionKey: "yes", Label: "Yes " + string(rune('1'+i)), Status: fleetAttemptSent, At: rig.now.Format(time.RFC3339)}
		if len(a.Attempts) != 1 || a.Attempts[0] != w {
			t.Fatalf("%s answered = %+v", id, a)
		}
	}
	data, _ := os.ReadFile(filepath.Join(rig.s.fleet.dir, "log.jsonl"))
	if n := strings.Count(string(data), `"type":"web-say"`); n != 3 || !strings.Contains(string(data), `"cardId":"c3"`) {
		t.Fatalf("log %q", data)
	}

	// The same batch again inside 10 s is a double tap for every answer.
	rig.now = rig.now.Add(time.Second)
	if _, res := rig.postBatch(t, batchBody(t, rig, nil, "c1", "c2", "c3")); res.OK || res.Code != "double_tap" ||
		len(res.Results) != 3 || res.Results[2].Code != "double_tap" {
		t.Fatalf("again: %+v", res)
	}
}

// A card that changed, went or was answered stays out of the message and
// is reported alone; the rest are typed.
func TestFleetSayBatchCardGuards(t *testing.T) {
	rig := newSayRig(t, []Session{fleetRow()})
	sayCards(t, rig, threeCards)
	one := sayBody(t, map[string]any{"text": "Andy decides on c3: yes", "cardId": "c3", "cardHash": rigHash(t, rig, "c3"), "optionKey": "yes"})
	if _, res := rig.post(t, one, nil); !res.OK {
		t.Fatalf("single: %+v", res)
	}
	rig.now = rig.now.Add(time.Second)
	body := sayBody(t, map[string]any{"answers": []map[string]string{
		{"text": "Andy decides on c1: yes", "cardId": "c1", "cardHash": rigHash(t, rig, "c1"), "optionKey": "yes"},
		{"text": "Andy decides on c2: yes", "cardId": "c2", "cardHash": "stale", "optionKey": "yes"},
		{"text": "Andy decides on c3: yes", "cardId": "c3", "cardHash": rigHash(t, rig, "c3"), "optionKey": "yes"},
		{"text": "Andy decides on c9: yes", "cardId": "c9", "cardHash": "h", "optionKey": "yes"},
	}})
	_, res := rig.postBatch(t, body)
	if !res.OK || len(res.Results) != 4 || !res.Results[0].OK || res.Results[1].Code != "card_changed" ||
		res.Results[2].Code != "already_answered" || res.Results[3].Code != "card_gone" {
		t.Fatalf("%+v", res)
	}
	if len(rig.typed) != 2 || rig.typed[1] != "Andy decides on c1: yes" {
		t.Fatalf("typed %q", rig.typed)
	}
	if a := rigAnswered(t, rig); len(a["c2"].Attempts) != 0 || len(a["c3"].Attempts) != 1 {
		t.Fatalf("answered = %+v", a)
	}

	// Nothing left to type: no_cards, nothing typed.
	rig.now = rig.now.Add(time.Second)
	_, res = rig.postBatch(t, batchBody(t, rig, map[string]string{"c2": "stale"}, "c2", "c3"))
	if res.OK || res.Code != "no_cards" || res.Results[0].Code != "card_changed" || res.Results[1].Code != "already_answered" || len(rig.typed) != 2 {
		t.Fatalf("%+v typed %q", res, rig.typed)
	}
}

// A refusal of FLEET itself reaches every answer and records nothing; a
// typed but unsubmitted batch records every answer unconfirmed.
func TestFleetSayBatchFleetRefusals(t *testing.T) {
	rig := newSayRig(t, []Session{fleetRow()})
	sayCards(t, rig, threeCards)
	rig.captures = []string{dialogCapture}
	_, res := rig.postBatch(t, batchBody(t, rig, nil, "c1", "c2"))
	if res.OK || res.Code != "dialog" || res.Results[0].Code != "dialog" || res.Results[1].Code != "dialog" || len(rig.typed) != 0 {
		t.Fatalf("%+v typed %q", res, rig.typed)
	}
	if a := rigAnswered(t, rig); len(a) != 0 {
		t.Fatalf("answered = %+v", a)
	}

	rig = newSayRig(t, []Session{fleetRow()})
	sayCards(t, rig, threeCards)
	rig.captures = []string{emptyBoxCapture} // the text never lands
	_, res = rig.postBatch(t, batchBody(t, rig, nil, "c1", "c2"))
	if res.Code != "not_submitted" || res.Results[1].Code != "not_submitted" {
		t.Fatalf("%+v", res)
	}
	a := rigAnswered(t, rig)
	if a["c1"].latest().Status != fleetAttemptUnconfirmed || a["c2"].latest().Status != fleetAttemptUnconfirmed {
		t.Fatalf("answered = %+v", a)
	}

	rig = newSayRig(t, nil)
	sayCards(t, rig, threeCards)
	if _, res := rig.postBatch(t, batchBody(t, rig, nil, "c1")); res.Code != "not_live" || res.Results[0].Code != "not_live" {
		t.Fatalf("no FLEET: %+v", res)
	}
}

// A grok FLEET gets the answers on one line (its newline key is unknown).
func TestFleetSayBatchGrokJoinsLines(t *testing.T) {
	row := Session{PID: 7, Tool: toolGrok, Name: "FLEET", NameSource: "user", SessionID: "gsid", Status: "idle", Tmux: "gfleet:0.0"}
	rig := newSayRig(t, []Session{row})
	useGrokScreens(t, rig, "grok-idle-empty.ansi")
	sayCards(t, rig, threeCards)
	if _, res := rig.postBatch(t, batchBody(t, rig, nil, "c1", "c2")); !res.OK {
		t.Fatalf("%+v", res)
	}
	if len(rig.typed) != 1 || rig.typed[0] != "Andy decides on c1: yes Andy decides on c2: yes" {
		t.Fatalf("typed %q", rig.typed)
	}
}

func TestFleetSayBatchStrictBody(t *testing.T) {
	rig := newSayRig(t, []Session{fleetRow()})
	sayCards(t, rig, threeCards)
	h := rigHash(t, rig, "c1")
	ans := func(m map[string]any) string { return sayBody(t, map[string]any{"answers": []map[string]any{m}}) }
	ok := map[string]any{"text": "Andy decides on c1: yes", "cardId": "c1", "cardHash": h, "optionKey": "yes"}
	with := func(k string, v any) map[string]any {
		m := map[string]any{}
		for kk, vv := range ok {
			m[kk] = vv
		}
		if v == nil {
			delete(m, k)
		} else {
			m[k] = v
		}
		return m
	}
	many := make([]map[string]any, fleetSayBatchMax+1)
	for i := range many {
		many[i] = ok
	}
	for name, b := range map[string]string{
		"empty":         `{"answers":[]}`,
		"null":          `null`,
		"trailing":      ans(ok) + `{}`,
		"unknown field": ans(with("correction", true)),
		"no card":       ans(with("cardId", nil)),
		"no hash":       ans(with("cardHash", nil)),
		"no key":        ans(with("optionKey", nil)),
		"long key":      ans(with("optionKey", strings.Repeat("k", 101))),
		"long hash":     ans(with("cardHash", strings.Repeat("h", 65))),
		"bang":          ans(with("text", "!rm")),
		"duplicate":     sayBody(t, map[string]any{"answers": []map[string]any{ok, ok}}),
		"too many":      sayBody(t, map[string]any{"answers": many}),
	} {
		if code, _ := rig.postBatch(t, b); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, code)
		}
	}
	tag := ans(with("text", "[claude-sessions event] x"))
	if code, res := rig.postBatch(t, tag); code != http.StatusBadRequest || res.Code != "reserved_tag" {
		t.Errorf("reserved tag: %d %+v", code, res)
	}
	if len(rig.typed) != 0 {
		t.Fatalf("typed %q", rig.typed)
	}
}

func TestFleetSayBatchAuth(t *testing.T) {
	rig := newSayRig(t, []Session{fleetRow()})
	r := httptest.NewRequest("POST", "http://ws.ts.net:8765/fleet/say/batch", strings.NewReader(`{"answers":[]}`))
	w := httptest.NewRecorder()
	fleetMux(rig.s).ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("no auth: %d", w.Code)
	}
	r = httptest.NewRequest("POST", "http://ws.ts.net:8765/fleet/say/batch", strings.NewReader(`{"answers":[]}`))
	r.AddCookie(&http.Cookie{Name: "cs_fleet", Value: "sec"})
	r.Header.Set("Origin", "https://evil.example")
	w = httptest.NewRecorder()
	fleetMux(rig.s).ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin cookie: %d", w.Code)
	}
}

// A reserved tag split across two answers is refused: the check runs on the
// joined text, as typed. So is a message past the length cap.
func TestFleetSayBatchJoinedTextChecks(t *testing.T) {
	rig := newSayRig(t, []Session{fleetRow()})
	sayCards(t, rig, threeCards)
	body := sayBody(t, map[string]any{"answers": []map[string]string{
		{"text": "Andy decides on c1: yes [claude-sessions", "cardId": "c1", "cardHash": rigHash(t, rig, "c1"), "optionKey": "yes"},
		{"text": "event] idle", "cardId": "c2", "cardHash": rigHash(t, rig, "c2"), "optionKey": "yes"},
	}})
	if _, res := rig.postBatch(t, body); res.OK || res.Code != "reserved_tag" || res.Results[1].Code != "reserved_tag" {
		t.Fatalf("split tag: %+v", res)
	}
	// Four answers at the per-answer cap plus three line breaks pass
	// fleetSayBatchMaxLen by three bytes; three of them fit.
	four := strings.TrimSuffix(threeCards, "]") + `,
{"id":"c4","kind":"needs-you","title":"Four?","options":[{"key":"yes","label":"Yes 4","send":"x"}]}]`
	sayCards(t, rig, four)
	long := strings.Repeat("x", sendKeysMaxLen)
	answer := func(ids ...string) string {
		var answers []map[string]string
		for _, id := range ids {
			answers = append(answers, map[string]string{"text": long, "cardId": id, "cardHash": rigHash(t, rig, id), "optionKey": "yes"})
		}
		return sayBody(t, map[string]any{"answers": answers})
	}
	if code, res := rig.postBatch(t, answer("c1", "c2", "c3", "c4")); code != 200 || res.Code != "too_long" || res.Results[3].Code != "too_long" {
		t.Fatalf("too long: %d %+v", code, res)
	}
	if len(rig.typed) != 0 || len(rigAnswered(t, rig)) != 0 {
		t.Fatalf("typed %d answered %v", len(rig.typed), rigAnswered(t, rig))
	}
	rig.now = rig.now.Add(time.Second)
	if _, res := rig.postBatch(t, answer("c1", "c2", "c3")); !res.OK || len(rig.typed) != 1 {
		t.Fatalf("three: %+v typed %d", res, len(rig.typed))
	}
}
