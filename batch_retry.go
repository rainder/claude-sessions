package main

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"
)

// What a failed filing run means for the next one. Every run costs money, and
// one ticket can make each run fail that has it. So a failed group is split
// until the ticket is alone, and a ticket that keeps failing alone gets its own
// batch. All of it is in memory: a restart only tries again.

const (
	batchFailedRunsMax = 12 // paid ones in batchFailedRunsIn, then filing pauses
	batchFailedRunsIn  = 24 * time.Hour
	batchGoodRuns      = 3 // in a row, then a group is full size again
	batchAloneTries    = 3
	batchAloneRest     = 6 * time.Hour       // between two runs when more would prove nothing
	batchAloneKeep     = 30 * 24 * time.Hour // then a failure alone is forgotten
)

// batchFailure is why a run filed nothing.
type batchFailure int

const (
	batchNotStarted batchFailure = iota // no program, no login, a usage limit: not about the tickets
	batchNotWritten                     // the answer was good, the ledger write failed
	batchNoResult                       // a timeout or an error: the tickets, or an outage
	batchBadAnswer                      // the run answered, but not in the format
)

func batchFailureOf(err error) batchFailure {
	switch {
	case errors.Is(err, errBatchAnswer):
		return batchBadAnswer
	case errors.Is(err, errBatchLogin), errors.Is(err, errBatchLimit), batchRunCode(err) == "start":
		return batchNotStarted
	}
	return batchNoResult
}

// batchAlone is a ticket whose run failed with no other ticket in it.
type batchAlone struct {
	fails   int
	counted int // of those, the ones that speak against the ticket
	last    time.Time
	proven  bool // a run with other tickets was good since: no outage
}

// rests: it failed often enough, but nothing shows that it is the ticket. To
// ask again soon would only use up the runs that a new ticket needs.
func (a batchAlone) rests(now time.Time) bool {
	return a.fails >= batchAloneTries && !a.proven && now.Sub(a.last) < batchAloneRest
}

// batchRetry is guarded by the filer's mutex.
type batchRetry struct {
	hold     batchBackoff
	size     int                   // of the next group; 0 = batchRunTickets
	goodRuns int                   // in a row since the last split
	failures []time.Time           // of the paid failed runs in batchFailedRunsIn
	alone    map[string]batchAlone // by ClickUp task id
}

func (r *batchRetry) waits(now time.Time) bool {
	r.failures = slices.DeleteFunc(r.failures, func(at time.Time) bool { return now.Sub(at) >= batchFailedRunsIn })
	return r.hold.waits(now) || len(r.failures) >= batchFailedRunsMax
}

func (r *batchRetry) groupSize() int {
	if r.size == 0 {
		return batchRunTickets
	}
	return r.size
}

// good keeps a run that worked. The group grows only after some of them: the bad
// ticket is often still there, and each search for it costs failed runs.
func (r *batchRetry) good(tickets []batchFetched) {
	r.hold = batchBackoff{}
	if r.goodRuns++; r.goodRuns >= batchGoodRuns {
		r.size = 0
	}
	r.forget(tickets)
	for id, a := range r.alone {
		a.proven = true
		r.alone[id] = a
	}
}

func (r *batchRetry) forget(tickets []batchFetched) {
	for _, f := range tickets {
		delete(r.alone, f.Ticket.ID)
	}
}

// failed keeps a failed run of tickets. giveUp: they are one ticket that gets
// its own batch now. An error counts against it only when filing works without
// it; else it can be an outage. A run that is known to be free, or that says
// nothing about the tickets, does not use up the runs of the day.
func (r *batchRetry) failed(why batchFailure, cost float64, tickets []batchFetched, now time.Time) (giveUp bool) {
	r.hold = r.hold.failed(now)
	if why != batchNotStarted && cost != 0 {
		r.failures = append(r.failures, now)
	}
	if why != batchNoResult && why != batchBadAnswer || len(tickets) == 0 {
		return false
	}
	r.size, r.goodRuns = max(1, len(tickets)/2), 0
	if len(tickets) > 1 {
		return false
	}
	if r.alone == nil {
		r.alone = map[string]batchAlone{}
	}
	for id, a := range r.alone {
		if now.Sub(a.last) > batchAloneKeep {
			delete(r.alone, id)
		}
	}
	id := tickets[0].Ticket.ID
	a := r.alone[id]
	a.fails, a.last = a.fails+1, now
	if why == batchBadAnswer || a.proven {
		a.counted++
	}
	r.alone[id] = a
	return a.counted >= batchAloneTries
}

// prune forgets the tickets that need no run any more.
func (r *batchRetry) prune(gone func(id string) bool) {
	maps.DeleteFunc(r.alone, func(id string, _ batchAlone) bool { return gone(id) })
}

// runFailed keeps a failed run, and says so when it was one too many.
func (d *batchDeps) runFailed(why batchFailure, cost float64, tickets []batchFetched) (giveUp bool) {
	now := d.store.clock()
	d.filer.mu.Lock()
	giveUp = d.filer.retry.failed(why, cost, tickets, now)
	paused := len(d.filer.retry.failures) >= batchFailedRunsMax
	d.filer.mu.Unlock()
	if paused {
		d.logf("filing paused: %d failed runs in %.0f h", batchFailedRunsMax, batchFailedRunsIn.Hours())
	}
	return giveUp
}

func (d *batchDeps) runGood(tickets []batchFetched) {
	d.filer.mu.Lock()
	defer d.filer.mu.Unlock()
	d.filer.retry.good(tickets)
}

// batchCostUnknown is the cost of a run that ended before it said one.
const batchCostUnknown = -1

func batchCostText(cost float64) string {
	if cost < 0 {
		return "unknown"
	}
	return fmt.Sprintf("$%.4f", cost)
}
