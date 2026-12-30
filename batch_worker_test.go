package main

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// workerRig ticks a server on launchRig's ledger, clock and live sessions, with
// sayRig's fake panes.
type workerRig struct {
	*launchRig
	say     *sayRig
	targets []string // panes typed into
	cfgErr  error
}

func newWorkerRig(t *testing.T) *workerRig {
	t.Helper()
	r := &workerRig{launchRig: newLaunchRig(t)}
	r.restart()
	return r
}

// restart is a new server process on the same files.
func (r *workerRig) restart() {
	r.say = newSayRig(r.t, nil)
	r.say.s.collect = r.sessions
	r.say.s.batches.store = *r.store
	r.say.s.batches.config = func() (batchConfig, error) { return r.cfg, r.cfgErr }
	r.say.s.fleet.sleep = func(d time.Duration) { r.say.now = r.say.now.Add(d) }
	r.say.s.fleet.typeText = func(pane, text string) error {
		r.targets = append(r.targets, pane)
		r.say.typed = append(r.say.typed, text)
		return nil
	}
}

func (r *workerRig) tick() {
	r.now = r.now.Add(batchTickEvery)
	r.say.now = r.say.now.Add(batchTickEvery)
	r.say.s.batchTick()
}

func (r *workerRig) queue(batchID, text string) {
	r.t.Helper()
	batchTestUpdate(r.t, r.store, func(l *batchLedger) error {
		l.queueMessage(batchID, text, r.now)
		return nil
	})
}

func (r *workerRig) wantTyped(texts ...string) {
	r.t.Helper()
	if !reflect.DeepEqual(append([]string{}, r.say.typed...), append([]string{}, texts...)) {
		r.t.Fatalf("typed %q, want %q", r.say.typed, texts)
	}
}

func (r *workerRig) wantOutbox(texts ...string) {
	r.t.Helper()
	got := []string{}
	for _, m := range r.outbox() {
		got = append(got, m.BatchID+"|"+m.Text)
	}
	if !reflect.DeepEqual(got, append([]string{}, texts...)) {
		r.t.Fatalf("outbox %q, want %q", got, texts)
	}
}

func (r *workerRig) log() string {
	data, _ := os.ReadFile(batchLogPath())
	return string(data)
}

func liveSession(sid, tmux string) Session {
	return Session{PID: 10 + len(sid), SessionID: sid, Tmux: tmux + ":0.0", CWD: "/x", Status: "idle"}
}

// holdLock makes every Update fail until the returned func runs.
func (r *workerRig) holdLock() (release func()) {
	r.t.Helper()
	r.say.s.batches.store.lockWait = 20 * time.Millisecond
	f, err := os.OpenFile(r.store.path+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { f.Close() })
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		r.t.Fatal(err)
	}
	return func() { _ = unix.Flock(int(f.Fd()), unix.LOCK_UN) }
}

func TestBatchTickLearnsSessionID(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(ticketBatch{Stage: batchStarting, Tmux: "a", Tickets: []batchTicket{joined("DR-1")}})
	r.live = []Session{{SessionID: "s9", Tmux: "a:0.0", CWD: "/w", Tool: toolGrok}}
	r.tick()
	if b := r.want("b1", batchWorking, "DR-1+"); b.SessionID != "s9" || b.CWD != "/w" || b.Tool != toolGrok || b.Tmux != "a" {
		t.Errorf("batch = %+v", b)
	}
}

// A /clear keeps the process and gives the session a new id.
func TestBatchTickClear(t *testing.T) {
	setup := func() *workerRig {
		r := newWorkerRig(t)
		// The session works on two batches; both follow it.
		r.seed(
			ticketBatch{Stage: batchWorking, Tmux: "a", SessionID: "old", CWD: "/old", Tickets: []batchTicket{joined("DR-1")}},
			ticketBatch{Stage: batchReview, Tmux: "a", SessionID: "old", CWD: "/old", Tickets: []batchTicket{joined("DR-2")}},
		)
		r.live = []Session{{PID: 7, SessionID: "old", Tmux: "a:0.0", CWD: "/old", Status: "idle"}}
		r.tick()
		r.queue("b1", "hello")
		return r
	}
	want := func(r *workerRig, sid, cwd string) {
		t.Helper()
		for _, id := range []string{"b1", "b2"} {
			if b := r.batch(id); b.SessionID != sid || b.CWD != cwd {
				t.Errorf("batch = %+v, want %s %s", b, sid, cwd)
			}
		}
	}
	cleared := Session{PID: 7, SessionID: "new", Tmux: "a:0.0", CWD: "/x", Status: "idle"}

	r := setup()
	r.live = nil
	r.tick() // no row for one poll
	r.live = []Session{cleared}
	r.tick()
	want(r, "new", "/x")
	r.wantTyped("hello")

	// This server never saw the old id's process.
	r = setup()
	r.restart()
	r.live = []Session{cleared}
	for range 3 {
		r.tick()
	}
	want(r, "old", "/old")
	r.wantTyped()
	r.wantOutbox("b1|hello")
	r.ok("begin", "DR-1", "--tmux", "a")
	r.tick()
	r.wantTyped("hello")
}

// Another session in the same tmux session is not the batch's.
func TestBatchTickNoTakeoverInSameTmux(t *testing.T) {
	other := Session{PID: 5, SessionID: "other", Tmux: "main:1.0", CWD: "/o", Status: "idle"}
	record := func(r *workerRig, id string) string {
		b := r.batch(id)
		return b.SessionID + " " + b.Tmux + " " + b.CWD
	}

	// s1 exits, and other stays alone in main.
	r := newWorkerRig(t)
	r.seed(ticketBatch{Stage: batchWorking, Tmux: "main", SessionID: "s1", CWD: "/x", Tickets: []batchTicket{joined("DR-1")}})
	r.live = []Session{other, liveSession("s1", "main")}
	r.tick()
	r.queue("b1", "hello")
	r.live = []Session{other}
	for range 4 {
		r.tick()
	}
	if got := record(r, "b1"); got != "s1 main /x" {
		t.Errorf("b1 = %q", got)
	}
	rows := []Session{other}
	r.say.s.overlayTickets(rows)
	if rows[0].Tickets != nil {
		t.Errorf("other shows %v", rows[0].Tickets)
	}
	r.wantTyped()
	r.wantOutbox("b1|hello")
	r.live = nil
	if l := r.launch("DR-1"); l.Action != launchResume || l.old.SessionID != "s1" {
		t.Errorf("launch = %s of %q, want a resume of s1", l.Action, l.old.SessionID)
	}

	// Two rows, neither with the id.
	r = newWorkerRig(t)
	r.seed(ticketBatch{Stage: batchWorking, Tmux: "main", SessionID: "s1", CWD: "/x", Tickets: []batchTicket{joined("DR-1")}})
	r.live = []Session{{PID: 7, SessionID: "s1", Tmux: "main:0.0", CWD: "/x"}}
	r.tick()
	r.live = []Session{other, {PID: 7, SessionID: "third", Tmux: "main:0.0", CWD: "/x"}}
	r.tick()
	if got := record(r, "b1"); got != "s1 main /x" {
		t.Errorf("b1 = %q", got)
	}

	// The other row is another batch's session.
	r = newWorkerRig(t)
	r.seed(
		ticketBatch{Stage: batchWorking, Tmux: "main", SessionID: "s1", CWD: "/x", Tickets: []batchTicket{joined("DR-1")}},
		ticketBatch{Stage: batchWorking, Tmux: "main", SessionID: "other", CWD: "/o", Tickets: []batchTicket{joined("DR-2")}},
		ticketBatch{Stage: batchStarting, Tmux: "main", Tickets: []batchTicket{joined("DR-3")}},
	)
	r.queue("b1", "hello")
	r.live = []Session{other, {PID: 7, SessionID: "s1", Tmux: "main:0.0", CWD: "/x", Status: "busy", WaitingFor: "dialog"}}
	r.tick()
	r.live = []Session{other}
	r.tick()
	if got := record(r, "b1"); got != "s1 main /x" {
		t.Errorf("b1 = %q", got)
	}
	if got := record(r, "b3"); got != " main " {
		t.Errorf("b3 = %q", got)
	}
	r.wantTyped()
	r.wantOutbox("b1|hello")
	rows = []Session{other}
	r.say.s.overlayTickets(rows)
	if !reflect.DeepEqual(rows[0].Tickets, []string{"DR-2"}) {
		t.Errorf("other shows %v", rows[0].Tickets)
	}

	// Another batch records a third conversation there, so the row can be its.
	r = newWorkerRig(t)
	r.seed(
		ticketBatch{Stage: batchWorking, Tmux: "main", SessionID: "s1", CWD: "/x", Tickets: []batchTicket{joined("DR-1")}},
		ticketBatch{Stage: batchWorking, Tmux: "main", SessionID: "s3", CWD: "/x", Tickets: []batchTicket{joined("DR-2")}},
	)
	// The PID alone would say yes.
	r.live = []Session{{PID: other.PID, SessionID: "s1", Tmux: "main:1.0", CWD: "/x"}}
	r.tick()
	r.live = []Session{other}
	r.tick()
	if got := record(r, "b1"); got != "s1 main /x" {
		t.Errorf("b1 = %q", got)
	}
}

// One process goes from the conversation of b1 to that of b2, whose recorded tmux
// name was old: b1 keeps its own.
func TestBatchTickProcessSwitchesToOtherBatch(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(
		ticketBatch{Stage: batchWorking, Tmux: "a", SessionID: "z", CWD: "/x", Tickets: []batchTicket{joined("DR-1")}},
		ticketBatch{Stage: batchWorking, Tmux: "b", SessionID: "x", CWD: "/x", Tickets: []batchTicket{joined("DR-2")}},
	)
	live := func(sid string) {
		r.live = []Session{{PID: 100, SessionID: sid, Tmux: "a:0.0", CWD: "/x", Status: "idle"}}
	}
	live("z")
	r.tick()
	r.queue("b1", "hello")
	live("x")
	for i := range 4 {
		r.tick()
		if b1, b2 := r.batch("b1"), r.batch("b2"); b1.SessionID != "z" || b2.SessionID != "x" || b2.Tmux != "a" {
			t.Fatalf("tick %d: b1 %s, b2 %s in %s", i+1, b1.SessionID, b2.SessionID, b2.Tmux)
		}
	}
	r.wantTyped()
	r.wantOutbox("b1|hello")
	live("z")
	r.tick()
	r.wantTyped("hello")
	if b2 := r.batch("b2"); b2.SessionID != "x" {
		t.Errorf("b2 %s", b2.SessionID)
	}
}

// One of the two batches of a session changes while the list is read, so it
// follows a /clear later than the other one, here after a second /clear.
func TestBatchTickClearFollowedApart(t *testing.T) {
	for _, ids := range [][]string{{"new"}, {"new", "newer"}} {
		r := newWorkerRig(t)
		r.seed(
			ticketBatch{Stage: batchWorking, Tmux: "a", SessionID: "old", CWD: "/x", Tickets: []batchTicket{joined("DR-1")}},
			ticketBatch{Stage: batchWorking, Tmux: "a", SessionID: "old", CWD: "/x", Tickets: []batchTicket{joined("DR-2")}},
		)
		live := func(sid string) {
			r.live = []Session{{PID: 7, SessionID: sid, Tmux: "a:0.0", CWD: "/x", Status: "idle"}}
		}
		live("old")
		r.tick()
		r.queue("b2", "hello")
		live("new")
		r.say.s.collect = func() ([]Session, error) {
			batchTestUpdate(t, r.store, func(l *batchLedger) error {
				l.batchByID("b2").Model = "Opus"
				return nil
			})
			return r.live, nil
		}
		r.tick()
		if b1, b2 := r.batch("b1"), r.batch("b2"); b1.SessionID != "new" || b2.SessionID != "old" {
			t.Fatalf("b1 %s, b2 %s", b1.SessionID, b2.SessionID)
		}
		r.say.s.collect = r.sessions
		last := ids[len(ids)-1]
		live(last)
		r.tick()
		if b1, b2 := r.batch("b1"), r.batch("b2"); b1.SessionID != last || b2.SessionID != last {
			t.Errorf("b1 %s, b2 %s, want %s", b1.SessionID, b2.SessionID, last)
		}
		r.tick() // no batch records an old id any more
		if n := len(r.say.s.batches.moves); n != 0 {
			t.Errorf("%d moves kept", n)
		}
		release := r.holdLock()
		live("unwritten")
		r.tick()
		if n := len(r.say.s.batches.moves); n != 0 {
			t.Errorf("%d moves kept of a failed write", n)
		}
		release()
		r.wantTyped("hello")
	}
}

// A row without an id tells nothing about the conversation.
func TestBatchTickNewSessionInSameTmux(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(ticketBatch{Stage: batchReview, Tmux: "a", SessionID: "old", Tool: toolGrok, CWD: "/old", Tickets: []batchTicket{joined("DR-1")}})
	r.live = []Session{{PID: 7, SessionID: "old", Tmux: "a:0.0", CWD: "/old", Tool: toolGrok}}
	r.tick()
	r.live = []Session{{PID: 7, Tmux: "a:0.0", CWD: "/w"}}
	r.tick()
	if b := r.batch("b1"); b.SessionID != "old" || b.CWD != "/old" || b.Tool != toolGrok {
		t.Errorf("a row without an id changed the batch: %+v", b)
	}
	r.live = []Session{{PID: 7, SessionID: "new", Tmux: "a:0.0", CWD: "/w"}}
	r.tick()
	if b := r.want("b1", batchReview, "DR-1+"); b.SessionID != "new" || b.CWD != "/w" || b.Tool != "" {
		t.Errorf("batch = %+v", b)
	}
}

func TestBatchTickFollowsRename(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(ticketBatch{Stage: batchWorking, Tmux: "old", SessionID: "s1", CWD: "/x", Tickets: []batchTicket{joined("DR-1")}})
	r.live = []Session{liveSession("s1", "new")}
	r.tick()
	if b := r.batch("b1"); b.Tmux != "new" || b.SessionID != "s1" {
		t.Errorf("batch = %+v", b)
	}
	l := r.launch("DR-1")
	r.check(l, launchAlready, "DR-1 is already in the DR-1 session")
	if l.Tmux != "new" {
		t.Errorf("tmux = %q, want new", l.Tmux)
	}
	// tmux did not answer: the row has no name, the ledger keeps the last one.
	r.live[0].Tmux = ""
	r.tick()
	if b := r.batch("b1"); b.Tmux != "new" {
		t.Errorf("tmux = %q, want new", b.Tmux)
	}
}

// A dead batch is an orphan. A session with a ticket's name is not its own.
func TestBatchTickNoTakeoverByNamesake(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(
		ticketBatch{Stage: batchWorking, Tmux: "gone", SessionID: "dead", Tickets: []batchTicket{joined("DR-1")}},
		ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{filed("DR-2")}},
	)
	r.live = []Session{liveSession("s1", "DR-1-x"), liveSession("s22", "DR-2-x")}
	before := string(batchTestBytes(t, r.store.path))
	r.tick()
	if after := string(batchTestBytes(t, r.store.path)); after != before {
		t.Errorf("ledger changed:\n%s", after)
	}
}

// A launch changed the batch after the session list was read: the list is
// older than the record, and does not count.
func TestBatchTickStaleSessionList(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(ticketBatch{Stage: batchWorking, Tmux: "old", SessionID: "s1", CWD: "/x", Tickets: []batchTicket{joined("DR-1")}})
	r.say.s.collect = func() ([]Session, error) {
		batchTestUpdate(t, r.store, func(l *batchLedger) error {
			l.batchByID("b1").Tmux = "resumed"
			return nil
		})
		return []Session{liveSession("s1", "older")}, nil
	}
	r.tick()
	if b := r.batch("b1"); b.Tmux != "resumed" {
		t.Errorf("tmux = %q, want resumed", b.Tmux)
	}
}

func TestBatchTickWritesOnlyChanges(t *testing.T) {
	r := newWorkerRig(t)
	r.live = []Session{liveSession("s1", "a")}
	r.tick()
	if entries, err := os.ReadDir(filepath.Dir(r.store.path)); err != nil && !os.IsNotExist(err) || len(entries) != 0 {
		t.Fatalf("a tick without a ledger left %v, %v", entries, err)
	}
	if r.log() != "" {
		t.Fatalf("log %q", r.log())
	}
	r.seed(ticketBatch{Stage: batchWorking, Tmux: "a", Tickets: []batchTicket{joined("DR-1")}})
	r.tick()
	past := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(r.store.path, past, past); err != nil {
		t.Fatal(err)
	}
	r.tick()
	if st, err := os.Stat(r.store.path); err != nil || !st.ModTime().Equal(past) {
		t.Errorf("a tick without a change wrote the ledger: %v %v", st, err)
	}
}

// The change that the tick wants to write was made by another process already.
func TestBatchTickChangeGoneUnderTheLock(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(ticketBatch{Stage: batchDone})
	r.queue("b1", "hello")
	past := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	r.say.s.collect = func() ([]Session, error) {
		batchTestUpdate(t, r.store, func(l *batchLedger) error { l.Outbox = nil; return nil })
		return nil, os.Chtimes(r.store.path, past, past)
	}
	r.tick()
	if st, err := os.Stat(r.store.path); err != nil || !st.ModTime().Equal(past) {
		t.Errorf("the tick wrote the ledger: %v %v", st, err)
	}
	if r.log() != "" {
		t.Errorf("log %q", r.log())
	}
}

// Routing is the kill switch.
func TestBatchTickRoutingOff(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(ticketBatch{Stage: batchWorking, Tmux: "a", Tickets: []batchTicket{joined("DR-1")}})
	r.queue("b1", "hello")
	r.live = []Session{liveSession("s1", "a")}
	before := string(batchTestBytes(t, r.store.path))
	check := func(name, log string) {
		t.Helper()
		r.tick()
		r.tick()
		r.wantTyped()
		if after := string(batchTestBytes(t, r.store.path)); after != before {
			t.Errorf("%s: ledger changed:\n%s", name, after)
		}
		if got := r.log(); strings.Count(got, "\n") != strings.Count(log, "\n") || !strings.HasSuffix(got, log) {
			t.Errorf("%s: log %q", name, got)
		}
	}
	r.cfg.Routing = false
	check("off", "")
	r.say.s.batches.config = nil // the real one, with no file
	check("no file", "")
	batchTestWrite(t, batchConfigPath(), `{"DR-1 secret":1}`)
	check("bad file", " config cannot be read\n")
	batchTestWrite(t, batchConfigPath(), `{"routing":true}`)
	r.tick()
	r.wantTyped("hello")
}

func TestBatchTickLogsErrorsOnce(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(ticketBatch{Stage: batchWorking, Tmux: "DR-1-x", Tickets: []batchTicket{joined("DR-1")}})
	good := string(batchTestBytes(t, r.store.path))
	r.liveErr = errors.New("no list for DR-1")
	r.tick()
	r.tick()
	batchTestWrite(t, r.store.path, `{"version":1,"nextId":1,"DR-1 secret":1}`)
	r.tick()
	r.tick()
	log := r.log()
	if strings.Count(log, "\n") != 2 || strings.Contains(log, "DR-1") || !strings.Contains(log, "session list failed") || strings.Contains(log, "secret") || !strings.Contains(log, "ledger cannot be decoded") {
		t.Fatalf("log %q", log)
	}
	// The loop goes on when the files are good again.
	batchTestWrite(t, r.store.path, good)
	r.liveErr, r.live = nil, []Session{liveSession("s1", "DR-1-x")}
	r.tick()
	if b := r.batch("b1"); b.SessionID != "s1" {
		t.Errorf("batch = %+v", b)
	}
}

func TestBatchTickPanicKeepsTheLoop(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(ticketBatch{Stage: batchWorking, Tmux: "a", Tickets: []batchTicket{joined("DR-1")}})
	calls, sleeps, stop := 0, 0, errors.New("stop")
	r.say.s.collect = func() ([]Session, error) { calls++; panic("boom") }
	r.say.s.batches.sleep = func(d time.Duration) {
		if d != batchTickEvery {
			t.Errorf("sleep %v", d)
		}
		// Sleep first: a second server that cannot get the port ends before it
		// types anything.
		if sleeps++; sleeps == 1 && calls != 0 {
			t.Errorf("%d ticks before the first sleep", calls)
		}
		if calls == 2 {
			panic(stop)
		}
	}
	defer func() {
		if got := recover(); got != stop {
			t.Errorf("the loop ended with %v after %d ticks", got, calls)
		}
		if log := r.log(); strings.Count(log, "tick panicked\n") != 1 || strings.Contains(log, "boom") {
			t.Errorf("log %q", log)
		}
	}()
	r.say.s.runBatches()
}

func TestBatchOutboxWaits(t *testing.T) {
	for name, screen := range map[string]string{"input_busy": boxCapture("half a thought"), "dialog": dialogCapture} {
		t.Run(name, func(t *testing.T) {
			r := newWorkerRig(t)
			r.seed(ticketBatch{Stage: batchWorking, Tmux: "a", SessionID: "s1", CWD: "/x", Tickets: []batchTicket{joined("DR-1"), filed("DR-2")}})
			r.live = []Session{liveSession("s1", "a")}
			r.check(r.launch("DR-2"), launchJoined, "DR-2 joined the DR-1 session")
			text := batchJoinText("b1", "DR-2")
			r.say.captures = []string{screen}
			r.tick()
			r.tick()
			r.wantTyped()
			r.wantOutbox("b1|" + text)
			if log := r.log(); strings.Count(log, "refused code="+name) != 1 || strings.Contains(log, "DR-") {
				t.Errorf("log %q", log)
			}
			r.say.captures = nil
			r.tick()
			r.tick()
			r.wantTyped(text)
			r.wantOutbox()
			if r.say.enters != 1 || r.targets[0] != "=a:0.0" {
				t.Errorf("enters %d, targets %q", r.say.enters, r.targets)
			}
		})
	}
}

func TestBatchOutboxNotSubmittedCountsAsSent(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(ticketBatch{Stage: batchWorking, Tmux: "a", SessionID: "s1", CWD: "/x", Tickets: []batchTicket{joined("DR-1")}})
	r.live = []Session{liveSession("s1", "a")}
	r.queue("b1", "hello")
	r.say.captures = []string{emptyBoxCapture} // the text never lands
	r.tick()
	r.tick()
	r.wantTyped("hello")
	r.wantOutbox()
	if r.say.enters != 0 {
		t.Errorf("enters %d", r.say.enters)
	}
}

func TestBatchOutboxSurvivesRestart(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(ticketBatch{Stage: batchWorking, Tmux: "a", SessionID: "s1", CWD: "/x", Tickets: []batchTicket{joined("DR-1")}})
	r.queue("b1", "hello")
	r.tick() // no live session yet
	r.wantTyped()
	r.restart()
	r.live = []Session{liveSession("s1", "a")}
	r.tick()
	r.wantTyped("hello")
	r.wantOutbox()
}

// A handover while the session list is read: the message goes to the batch that
// has it now.
func TestBatchOutboxHandoverDuringTheList(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(
		ticketBatch{Stage: batchWorking, Tmux: "a", SessionID: "s1", CWD: "/x", Tickets: []batchTicket{joined("DR-1")}},
		ticketBatch{Stage: batchWorking, Tmux: "b", SessionID: "s22", CWD: "/x", Tickets: []batchTicket{joined("DR-2")}},
	)
	r.queue("b1", batchJoinText("b1", "DR-1"))
	r.live = []Session{liveSession("s1", "a"), liveSession("s22", "b")}
	handed := false
	r.say.s.collect = func() ([]Session, error) {
		if !handed {
			handed = true
			r.ok("handover", "b1", "--to", "b2", "--note", "found it")
		}
		return r.live, nil
	}
	r.tick()
	r.wantTyped(batchJoinText("b2", "DR-1"))
	if !reflect.DeepEqual(r.targets, []string{"=b:0.0"}) {
		t.Errorf("targets %q", r.targets)
	}
	r.wantOutbox("b2|" + batchJoinText("b2", "DR-1"))
}

// Enter failed: the text is in the box and counts as sent. The next send submits
// it before its own text.
func TestBatchOutboxEnterFailed(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(ticketBatch{Stage: batchWorking, Tmux: "a", SessionID: "s1", CWD: "/x", Tickets: []batchTicket{joined("DR-1")}})
	r.live = []Session{liveSession("s1", "a")}
	r.queue("b1", "one")
	r.queue("b1", "two")
	press := r.say.s.fleet.pressEnter
	r.say.s.fleet.pressEnter = func(string) error { return errors.New("tmux") }
	r.tick()
	r.wantTyped("one")
	r.wantOutbox("b1|two")
	r.say.s.fleet.pressEnter = press
	r.tick()
	r.wantTyped("one", "two")
	r.wantOutbox()
	if r.say.enters != 2 {
		t.Errorf("enters %d", r.say.enters)
	}
}

// No other send may come, so the next ticks submit the text themselves.
func TestBatchOutboxLoneLeftover(t *testing.T) {
	const text = "Batch b1: DR-2 joined this session."
	setup := func() (*workerRig, *fakePane) {
		r, p := newWorkerRig(t), &fakePane{}
		p.install(r.say)
		r.seed(ticketBatch{Stage: batchWorking, Tmux: "a", SessionID: "s1", CWD: "/x", Tickets: []batchTicket{joined("DR-1")}})
		r.live = []Session{liveSession("s1", "a")}
		r.queue("b1", text)
		press := r.say.s.fleet.pressEnter
		r.say.s.fleet.pressEnter = func(string) error { return errors.New("tmux") }
		r.tick()
		r.say.s.fleet.pressEnter = press
		r.wantOutbox()
		if p.box != text {
			t.Fatalf("box %q", p.box)
		}
		return r, p
	}
	check := func(name string, r *workerRig, p *fakePane, enters int, box string) {
		t.Helper()
		if len(p.typed) != 1 || p.enters != enters || p.box != box {
			t.Errorf("%s: typed %q enters %d box %q, want %d enters and box %q", name, p.typed, p.enters, p.box, enters, box)
		}
	}

	r, p := setup()
	r.tick()
	r.tick()
	check("submitted once", r, p, 1, "")

	// The text says what is not true any more.
	for name, change := range map[string]func(r *workerRig, l *batchLedger){
		"done batch":    func(_ *workerRig, l *batchLedger) { l.batchByID("b1").Stage = batchDone },
		"waiting batch": func(_ *workerRig, l *batchLedger) { l.batchByID("b1").Stage = batchWaiting },
		"no batch":      func(_ *workerRig, l *batchLedger) { l.Batches = nil },
		"absorbed": func(_ *workerRig, l *batchLedger) {
			l.newBatch("", nil)
			l.absorb(l.batchByID("b2"), l.batchByID("b1"))
		},
		"other session": func(r *workerRig, l *batchLedger) {
			l.batchByID("b1").SessionID, l.batchByID("b1").Tmux = "s22", "b"
			r.live = append(r.live, liveSession("s22", "b"))
		},
	} {
		r, p := setup()
		batchTestUpdate(t, r.store, func(l *batchLedger) error { change(r, l); return nil })
		r.tick()
		check(name, r, p, 0, text)
		if len(r.say.s.batches.stuck) != 0 {
			t.Errorf("%s: still remembered", name)
		}
	}

	// Its session is missing from one list, or got its id only now.
	r, p = setup()
	live := r.live
	r.live = nil
	r.tick()
	check("no row", r, p, 0, text)
	r.live = live
	r.tick()
	check("back again", r, p, 1, "")

	r, p = setup()
	p.box = text + " and what else?"
	r.tick()
	check("changed by a person", r, p, 0, p.box)
	p.box = ""
	r.tick()
	p.box = text // typed by a person, not by the server
	r.tick()
	check("typed by a person", r, p, 0, text)

	// Another sender's text is not the loop's to submit.
	r, p = setup()
	other := "Andy decides: DR-1 — yes (explicit)."
	r.say.s.fleet.leftover["a"], p.box = fleetLeftover{text: other, box: other, at: r.say.now}, other
	r.tick()
	check("another sender", r, p, 0, other)

	r, p = setup()
	r.live[0].Status, r.live[0].WaitingFor = "busy", "permission prompt"
	r.tick()
	check("dialog", r, p, 0, text)
	r.live[0].Status, r.live[0].WaitingFor = "idle", ""
	r.cfg.Routing = false
	r.tick()
	check("routing off", r, p, 0, text)
	r.cfg.Routing = true
	r.tick()
	check("free again", r, p, 1, "")

	// The limit of the recovery holds.
	r, p = setup()
	p.stuck = true
	for range fleetLeftoverTries + 3 {
		r.tick()
	}
	check("stuck", r, p, fleetLeftoverTries, text)
}

// Only a done or a missing batch drops its message. One that waits, or whose
// session is dead, keeps it, and FLEET is never the target of either.
func TestBatchOutboxDropsForDoneBatch(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(
		ticketBatch{Stage: batchDone, Tmux: "a", SessionID: "s1"},
		ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{filed("DR-2")}},
		ticketBatch{Stage: batchWorking, Tmux: "gone", Tickets: []batchTicket{joined("DR-3")}},
	)
	r.live = []Session{liveSession("s1", "a"), fleetRow()}
	for _, id := range []string{"b1", "b2", "b3", "b9"} {
		r.queue(id, "to "+id)
	}
	r.tick()
	r.wantTyped()
	r.wantOutbox("b2|to b2", "b3|to b3")
}

// A session that is live but not in tmux has no box to type into.
func TestBatchOutboxSessionOutsideTmux(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(ticketBatch{Stage: batchWorking, SessionID: "s1", CWD: "/x", Tickets: []batchTicket{joined("DR-1")}})
	r.live = []Session{{SessionID: "s1", CWD: "/x"}, fleetRow()}
	r.queue("b1", "hello")
	r.tick()
	r.wantTyped()
	r.wantOutbox("b1|hello")
}

func TestBatchOutboxOnePerSessionOldestFirst(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(
		ticketBatch{Stage: batchReview, Tmux: "a", SessionID: "s1", CWD: "/x", Tickets: []batchTicket{joined("DR-1")}},
		ticketBatch{Stage: batchWorking, Tmux: "b", SessionID: "s22", CWD: "/x", Tickets: []batchTicket{joined("DR-2")}},
		ticketBatch{Stage: batchWorking, Tmux: "a", SessionID: "s1", CWD: "/x", Tickets: []batchTicket{joined("DR-3")}},
	)
	r.live = []Session{liveSession("s1", "a"), liveSession("s22", "b")}
	r.queue("b1", "one")
	r.queue("b3", "two") // the same session
	r.queue("b2", "three")
	r.tick()
	r.wantTyped("one", "three")
	r.wantOutbox("b3|two")
	r.tick()
	r.wantTyped("one", "three", "two")
	r.wantOutbox()
}

// A handover while the text is being typed gives the messages a new batch. Its
// session has not seen the typed one, so it keeps its copy.
func TestBatchOutboxRemovesExactlyTheSentMessage(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(
		ticketBatch{Stage: batchWorking, Tmux: "a", SessionID: "s1", CWD: "/x", Tickets: []batchTicket{joined("DR-1")}},
		ticketBatch{Stage: batchWorking, Tmux: "b", SessionID: "s22", CWD: "/x", Tickets: []batchTicket{joined("DR-2")}},
	)
	r.live = []Session{liveSession("s1", "a")}
	text := batchJoinText("b1", "DR-1")
	r.queue("b1", text)
	r.now = r.now.Add(time.Second)
	r.queue("b1", text)
	r.say.s.fleet.pressEnter = func(string) error {
		r.say.enters++
		r.ok("handover", "b1", "--to", "b2", "--note", "found it")
		return nil
	}
	r.tick()
	r.wantTyped(text)
	one := "b2|" + batchJoinText("b2", "DR-1")
	r.wantOutbox(one, one, one) // the two, and the one of the handover
	r.live = append(r.live, liveSession("s22", "b"))
	r.say.s.fleet.pressEnter = func(string) error { return nil }
	r.tick()
	r.wantTyped(text, batchJoinText("b2", "DR-1"))
	r.wantOutbox(one, one)
}

// The sent message is gone already: an equal text of a later time stays.
func TestBatchOutboxKeepsLaterEqualText(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(ticketBatch{Stage: batchWorking, Tmux: "a", SessionID: "s1", CWD: "/x", Tickets: []batchTicket{joined("DR-1")}})
	r.live = []Session{liveSession("s1", "a")}
	r.queue("b1", "hello")
	r.say.s.fleet.pressEnter = func(string) error {
		r.say.enters++
		batchTestUpdate(t, r.store, func(l *batchLedger) error {
			l.Outbox = nil
			l.queueMessage("b1", "hello", r.now)
			return nil
		})
		return nil
	}
	r.tick()
	r.wantTyped("hello")
	r.wantOutbox("b1|hello")
}

func TestBatchOutboxFailedRemovalDoesNotResend(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(ticketBatch{Stage: batchWorking, Tmux: "a", SessionID: "s1", CWD: "/x", Tickets: []batchTicket{joined("DR-1")}})
	r.live = []Session{liveSession("s1", "a")}
	r.queue("b1", "one")
	r.queue("b1", "two")
	release := r.holdLock()
	r.tick()
	r.tick()
	r.wantTyped("one")
	r.wantOutbox("b1|one", "b1|two")
	release()
	r.tick()
	r.wantTyped("one", "two")
	r.wantOutbox()
	if !strings.Contains(r.log(), "ledger cannot be written") {
		t.Errorf("log %q", r.log())
	}
}

func TestBatchOutboxToFleet(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{filed("DR-1")}})
	r.queue("", "[batches] one")
	r.queue("", "[batches] two")
	r.tick() // no FLEET
	r.wantOutbox("|[batches] one", "|[batches] two")
	r.live = []Session{fleetRow()}
	r.tick()
	r.wantTyped("[batches] one")
	r.wantOutbox("|[batches] two")
}

// The tick may learn the session of a launch that then fails.
func TestFailedStartForgetsLearnedSession(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(ticketBatch{Stage: batchWaiting, Tickets: []batchTicket{filed("DR-1")}})
	l := r.launch("DR-1")
	r.live = []Session{liveSession("s1", r.batch("b1").Tmux)}
	r.tick()
	if b := r.want("b1", batchWorking, "DR-1+"); b.SessionID != "s1" {
		t.Fatalf("batch = %+v", b)
	}
	if err := finishLaunch(r.store, l, "", errors.New("spawn")); err != nil {
		t.Fatal(err)
	}
	if b := r.want("b1", batchWaiting, "DR-1"); b.SessionID != "" || b.CWD != "" {
		t.Errorf("batch = %+v", b)
	}
}

func TestSessionTicketsOnWire(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(
		ticketBatch{Stage: batchWorking, Tmux: "a", Tickets: []batchTicket{joined("DR-1"), joined("DR-2"), filed("DR-3"), joined("bad id")}},
		ticketBatch{Stage: batchDone, Tmux: "a", Tickets: []batchTicket{joined("DR-4")}},
	)
	r.live = []Session{liveSession("s1", "a"), liveSession("s22", "DR-1-look")}
	r.say.s.batches.config = batchTestRouting
	get := func(path string) string {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer tok")
		rec := httptest.NewRecorder()
		fleetMux(r.say.s).ServeHTTP(rec, req)
		return rec.Body.String()
	}
	body := get("/sessions")
	if strings.Count(body, `"tickets"`) != 1 || !strings.Contains(strings.Join(strings.Fields(body), ""), `"tickets":["DR-1","DR-2"]`) {
		t.Errorf("sessions = %s", body)
	}
	if r.live[0].Tickets != nil {
		t.Errorf("the collected row was changed: %v", r.live[0].Tickets)
	}

	// The working list has them beside those in the name, once each.
	r.live[0].Tmux, r.live[0].Name = "a:0.0", "DR-2 and DR-9"
	rows := r.say.s.fleetWorkRows(r.live, r.now)
	if len(rows) != 2 || !reflect.DeepEqual(rows[1].Tickets, []string{"DR-2", "DR-9", "DR-1"}) || !reflect.DeepEqual(rows[0].Tickets, []string{"DR-1"}) {
		t.Errorf("rows = %+v", rows)
	}

	// A broken ledger costs the tickets, not the list.
	batchTestWrite(t, r.store.path, "{torn")
	if body := get("/sessions"); strings.Contains(body, `"tickets"`) || !strings.Contains(body, `"s1"`) {
		t.Errorf("sessions = %s", body)
	}
}

// The field is the ledger's, not the session file's.
func TestSessionTicketsNotFromSessionFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "1.json")
	data, _ := json.Marshal(Session{PID: 1, SessionID: "s1", Tickets: []string{"DR-1"}})
	batchTestWrite(t, path, string(data))
	if s, ok := readSessionFile(path); !ok || s.Tickets != nil {
		t.Errorf("session = %+v, %v", s, ok)
	}
}

func TestSessionTicketReFiveDigits(t *testing.T) {
	for tmux, want := range map[string][]string{
		"spawn-dr-10346-10509-slug":  {"DR-10346", "DR-10509"},
		"spawn-dr-5241-10509-5242-x": {"DR-5241", "DR-10509", "DR-5242"},
		"DR-10228-4f6737":            {"DR-10228"},
		"spawn-dr-10346-123456-x":    {"DR-10346"},
		"spawn-dr-10346-524-x":       {"DR-10346"},
	} {
		if got := sessionTickets(Session{Tmux: tmux + ":0.0"}); !reflect.DeepEqual(got, want) {
			t.Errorf("sessionTickets(%s) = %v, want %v", tmux, got, want)
		}
	}
}

// Switched off, or with a config that cannot be read, the ledger is not even
// opened: the session list, the working list and the idle events are as they
// were without batches.
func TestOverlayTicketsRoutingOff(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(ticketBatch{Stage: batchWorking, Tmux: "a", Tickets: []batchTicket{joined("DR-1")}})
	for name, set := range map[string]func(){
		"filing only": func() { r.cfg.Routing, r.cfg.Filing = false, true },
		"bad config":  func() { r.cfg.Routing, r.cfgErr = true, errors.New("bad") },
		"no file":     func() { r.say.s.batches.config = nil },
	} {
		r.restart()
		r.cfg, r.cfgErr = batchConfig{Dir: r.cfg.Dir}, nil
		set()
		for _, ledger := range []string{"", "{torn"} {
			if ledger != "" {
				batchTestWrite(t, r.store.path, ledger)
			}
			rows := []Session{liveSession("s1", "a")}
			rows[0].Tickets = []string{"DR-9"}
			if !r.say.s.overlayTickets(rows) || rows[0].Tickets != nil {
				t.Errorf("%s, ledger %q: tickets %v, or not known", name, ledger, rows[0].Tickets)
			}
		}
		batchTestWrite(t, r.store.path, `{"version":1,"nextId":2,"batches":[{"id":"b1","stage":"working","tmux":"a","tickets":[{"id":"DR-1","joined":true}]}]}`)
	}
}
