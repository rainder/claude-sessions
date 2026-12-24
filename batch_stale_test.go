package main

import (
	"testing"
	"time"
)

// poll stores a new backlog answer after d and runs one tick.
func (r *workerRig) poll(d time.Duration, tickets ...string) {
	r.t.Helper()
	r.now, r.say.now = r.now.Add(d), r.say.now.Add(d)
	r.snapshot(0, tickets...)
	r.tick()
}

// unstarted is a filed ticket that ClickUp knows.
func unstarted(id string) batchTicket { return batchTicket{ID: id, TaskID: "x" + id} }

func waitingBatch(tickets ...batchTicket) ticketBatch {
	return ticketBatch{Stage: batchWaiting, Area: "Brain SB list", Tickets: tickets}
}

func TestStaleTicketLeavesItsWaitingBatch(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(waitingBatch(unstarted("DR-1"), unstarted("DR-2"), unstarted("DR-3")), waitingBatch(unstarted("DR-4")))
	r.poll(0, "DR-2")
	r.poll(29*time.Minute, "DR-2")
	r.want("b1", batchWaiting, "DR-1 DR-2 DR-3")
	r.poll(5*time.Minute, "DR-2")
	r.want("b1", batchWaiting, "DR-2")
	r.want("b2", batchDone, "DR-4")
	r.want("b3", batchDone, "DR-1")
	r.want("b4", batchDone, "DR-3")
	r.wantTyped()
}

func TestStaleNeedsTwoGoodPolls(t *testing.T) {
	for name, polls := range map[string]func(r *workerRig){
		"one poll, read again and again": func(r *workerRig) {
			r.poll(0, "DR-2")
			for range 200 { // 50 minutes
				r.tick()
			}
		},
		"empty answers": func(r *workerRig) {
			r.poll(0)
			r.poll(time.Hour)
		},
		"back in between": func(r *workerRig) {
			r.poll(0, "DR-2")
			r.poll(20*time.Minute, "DR-1", "DR-2")
			r.poll(20*time.Minute, "DR-2")
		},
		"an old snapshot": func(r *workerRig) {
			r.poll(0, "DR-2")
			r.now, r.say.now = r.now.Add(time.Hour), r.say.now.Add(time.Hour)
			r.snapshot(20*time.Minute, "DR-2")
			r.tick()
		},
		"a restart in between": func(r *workerRig) {
			r.poll(0, "DR-2")
			r.restart()
			r.poll(time.Hour, "DR-2")
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newWorkerRig(t)
			r.seed(waitingBatch(unstarted("DR-1"), unstarted("DR-2")))
			polls(r)
			r.want("b1", batchWaiting, "DR-1 DR-2")
		})
	}
}

func TestStaleKeepsWhatASessionHas(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(
		ticketBatch{Stage: batchWorking, Tmux: "other", SessionID: "s9", Tickets: []batchTicket{joined("DR-1")}},
		waitingBatch(unstarted("DR-2")), // a live session is named after it
		waitingBatch(joined("DR-3")),    // a session had it
		waitingBatch(batchTicket{ID: "DR-4", TaskID: "xDR-4", FiledAt: r.now.Add(24 * time.Hour)}),
		// Closed without its ClickUp id, filing could take it for a new one.
		waitingBatch(batchTicket{ID: "DR-5"}),
	)
	r.live = []Session{{SessionID: "s2", Tmux: "DR-2-fix:0.0"}}
	r.poll(0, "DR-9")
	r.poll(time.Hour, "DR-9")
	r.want("b1", batchWorking, "DR-1+")
	r.want("b2", batchWaiting, "DR-2")
	r.want("b3", batchWaiting, "DR-3+")
	r.want("b4", batchWaiting, "DR-4")
	r.want("b5", batchWaiting, "DR-5")

	r.live = nil // the session ended; its ticket is not in the backlog
	r.poll(5*time.Minute, "DR-9")
	r.want("b2", batchDone, "DR-2")
}

func TestStaleOffWithRouting(t *testing.T) {
	r := newWorkerRig(t)
	r.cfg.Routing = false
	r.seed(waitingBatch(unstarted("DR-1")))
	r.poll(0, "DR-9")
	r.poll(time.Hour, "DR-9")
	r.want("b1", batchWaiting, "DR-1")
}

// Between the look at the ledger and the locked write, somebody can move a
// ticket, or close it and file it again: that entry is not the one that was seen.
func TestStaleDropsOnlyTheEntryItSaw(t *testing.T) {
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	seen := staleTicket{id: "DR-1", batchID: "b1", filedAt: at}
	ticket := func(filedAt time.Time) batchTicket { return batchTicket{ID: "DR-1", TaskID: "x", FiledAt: filedAt} }
	for name, c := range map[string]struct {
		id   string
		at   time.Time
		drop bool
	}{
		"same":        {"b1", at, true},
		"moved":       {"b2", at, false},
		"filed again": {"b1", at.Add(time.Minute), false},
	} {
		l := batchLedger{NextID: 3, Batches: []ticketBatch{{ID: c.id, Stage: batchWaiting, Tickets: []batchTicket{ticket(c.at)}}}}
		if got := len(l.dropStale([]staleTicket{seen}, nil)) == 1; got != c.drop {
			t.Errorf("%s: dropped %v, want %v", name, got, c.drop)
		}
	}
}

func TestStaleCountStartsAtTheFiling(t *testing.T) {
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	var s batchStale
	look := func(filedAt, now time.Time) int {
		l := batchLedger{Batches: []ticketBatch{waitingBatch(batchTicket{ID: "DR-1", TaskID: "x", FiledAt: filedAt})}}
		return len(s.see(l, batchSnapshot{At: now, Tickets: []clickupTicket{{CustomID: "DR-9"}}}, now))
	}
	look(at.Add(-time.Hour), at)
	if n := look(at.Add(35*time.Minute), at.Add(40*time.Minute)); n != 0 {
		t.Error("a ticket that was filed 5 minutes ago counts from its earlier entry")
	}
}
