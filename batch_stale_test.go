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

func waitingBatch(tickets ...batchTicket) ticketBatch {
	return ticketBatch{Stage: batchWaiting, Area: "Brain SB list", Tickets: tickets}
}

func TestStaleTicketLeavesItsWaitingBatch(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(waitingBatch(filed("DR-1"), filed("DR-2"), filed("DR-3")), waitingBatch(filed("DR-4")))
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
			r.seed(waitingBatch(filed("DR-1"), filed("DR-2")))
			polls(r)
			r.want("b1", batchWaiting, "DR-1 DR-2")
		})
	}
}

func TestStaleKeepsWhatASessionHas(t *testing.T) {
	r := newWorkerRig(t)
	r.seed(
		ticketBatch{Stage: batchWorking, Tmux: "other", SessionID: "s9", Tickets: []batchTicket{joined("DR-1")}},
		waitingBatch(filed("DR-2")),  // a live session is named after it
		waitingBatch(joined("DR-3")), // a session had it
		waitingBatch(batchTicket{ID: "DR-4", FiledAt: r.now.Add(24 * time.Hour)}),
	)
	r.live = []Session{{SessionID: "s2", Tmux: "DR-2-fix:0.0"}}
	r.poll(0, "DR-9")
	r.poll(time.Hour, "DR-9")
	r.want("b1", batchWorking, "DR-1+")
	r.want("b2", batchWaiting, "DR-2")
	r.want("b3", batchWaiting, "DR-3+")
	r.want("b4", batchWaiting, "DR-4")

	r.live = nil // the session ended; its ticket is not in the backlog
	r.poll(5*time.Minute, "DR-9")
	r.want("b2", batchDone, "DR-2")
}

func TestStaleOffWithRouting(t *testing.T) {
	r := newWorkerRig(t)
	r.cfg.Routing = false
	r.seed(waitingBatch(filed("DR-1")))
	r.poll(0, "DR-9")
	r.poll(time.Hour, "DR-9")
	r.want("b1", batchWaiting, "DR-1")
}
