package main

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

// TestFleetPageSendQueue runs the page's send queue (fleet.html, "send queue")
// under node: no send is lost while the server gives no answer, a retry keeps
// its request id, the order per target stays, a reload goes on, and what the
// server drops comes back.
func TestFleetPageSendQueue(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	page := string(fleetPageHTML)
	i := strings.Index(page, "  // ---- send queue ---")
	j := strings.Index(page, "  // ---- end of the send queue ---")
	if i < 0 || j < i {
		t.Fatal("fleet.html: send queue not found")
	}
	src := `
const str = v => typeof v === "string" ? v : "", arr = v => Array.isArray(v) ? v : [];
const obj = v => v && typeof v === "object" && !Array.isArray(v) ? v : null, num = v => typeof v === "number" && isFinite(v);
const store = new Map();
const localStorage = {get length() { return store.size; }, key: i => [...store.keys()][i], getItem: k => store.has(k) ? store.get(k) : null,
  setItem: (k, v) => store.set(k, v), removeItem: k => store.delete(k)};
const fails = [], check = (ok, what) => { if (!ok) fails.push(what); };
function page() {
  let state = null, stateReqs = 0, expired = false, answer = null, clock = 0;
  const posts = [], back = [], svSendErrors = {gone: "ended"};
  const guard = f => f(), runNow = () => {}, giveBack = (e, why) => back.push([e.payload.text, why]);
  const postSay = async (url, p) => { posts.push(p); return answer; };
  globalThis.Date = class extends RealDate { static now() { return 1.8e12 + clock; } };
` + page[i:j] + `
  return {queueSend, retrySends, settleSends, queuedAnswers, sends, posts, back,
    set answer(a) { answer = a; }, set seq(n) { stateReqs = n; }, set clock(n) { clock = n; }, set state(s) { state = s; }};
}
const RealDate = Date;
const none = {ok: false, unclear: true}, ok = {ok: true, held: true};
(async () => {
  let w = page();
  w.answer = none;
  const r = await w.queueSend("/fleet/say", {text: "one", cardId: "c1"}, null, {card: "c1", key: "a", label: "Yes"});
  check(r.ok && r.held && r.spooled, "no answer reads as queued: " + JSON.stringify(r));
  await w.queueSend("/fleet/say", {text: "two"}, null, null);
  check(w.posts.length === 1, "the second waits behind the first");
  check(w.queuedAnswers("c1").length === 1 && w.queuedAnswers("c1")[0].state === "queued", "the card shows queued");
  await w.queueSend("/fleet/session/say", {text: "three", target: "t"}, null, null);
  check(w.posts.length === 2, "another target does not wait");
  check(store.size === 3, "all three are saved");
  const id = w.posts[0].requestId;

  w = page(); // a reload
  w.answer = ok; w.clock = 60000;
  await w.retrySends();
  check(w.posts.length === 2 && w.posts[0].text === "one" && w.posts[0].requestId === id, "a reload retries with the same id: " + JSON.stringify(w.posts));
  await w.retrySends();
  check(w.posts.length === 3 && w.posts[2].text === "two", "then the next one");
  await w.retrySends();
  check(w.posts.length === 3, "taken sends are not posted again");
  const two = w.posts[2].requestId, three = w.posts[1].requestId;
  w.settleSends([], 0);
  check(w.sends.size === 3, "an older state settles nothing");
  w.settleSends([{id, status: "queued"}, {id: two, status: "sent"}, {id: three, status: "dropped", code: "gone"}], 5);
  check(w.sends.size === 1 && w.sends.has(id), "queued stays, the rest settles");
  check(JSON.stringify(w.back) === '[["three","ended"]]', "a dropped text comes back: " + JSON.stringify(w.back));
  w.settleSends([], 6);
  check(w.sends.size === 0 && store.size === 0, "nothing left");

  w.answer = {ok: false, code: "card_changed", error: "moved"};
  const no = await w.queueSend("/fleet/say", {text: "x"}, null, null);
  check(!no.ok && w.sends.size === 0 && store.size === 0, "a refusal keeps nothing: the caller has the text");
  w.answer = {ok: false, code: "outbox_full"};
  check((await w.queueSend("/fleet/say", {text: "y"}, null, null)).spooled, "a full queue is tried again");
  store.clear();
  w.clock = 120000;
  const n = w.posts.length;
  await w.retrySends();
  check(w.posts.length === n && w.sends.size === 0, "settled in another tab");
  w.answer = none;
  await w.queueSend("/fleet/say", {text: "old"}, null, null);
  w.clock = 7 * 24 * 3600e3;
  await w.retrySends();
  check(w.back.length === 2 && w.back[1][0] === "old" && w.sends.size === 0, "gives the text back after days");
  console.log(JSON.stringify(fails));
})();
`
	out, err := exec.Command(node, "-e", src).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v: %s", err, out)
	}
	var fails []string
	if err := json.Unmarshal(out, &fails); err != nil {
		t.Fatalf("node output %q: %v", out, err)
	}
	for _, f := range fails {
		t.Error(f)
	}
}
