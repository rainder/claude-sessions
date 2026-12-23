package main

import (
	"errors"
	"fmt"
	"slices"
	"time"
)

// What a failed filing run means for the next one. Every run costs money, and
// one ticket can make each run fail that has it. So a failed group is split
// until the ticket is alone, and a ticket that keeps failing alone gets its own
// batch. All of it is in memory: a restart only tries again.

const (
	batchFailedRunsMax = 12 // in batchFailedRunsIn, then filing pauses
	batchFailedRunsIn  = 24 * time.Hour
	batchAloneTries    = 3
	batchAloneKeep     = 30 * 24 * time.Hour // then a failure alone is forgotten
)

// batchFailure is why a run filed nothing.
type batchFailure int

const (
	batchNotStarted batchFailure = iota // no program or no login: not about the tickets
	batchNotWritten                     // the answer was good, the ledger write failed
	batchNoResult                       // a timeout or an error: the tickets, or an outage
	batchBadAnswer                      // the run answered, but not in the format
)

func batchFailureOf(err error) batchFailure {
	switch {
	case errors.Is(err, errBatchAnswer):
		return batchBadAnswer
	case errors.Is(err, errBatchLogin), batchRunCode(err) == "start":
		return batchNotStarted
	}
	return batchNoResult
}

// batchAlone is a ticket whose run failed with no other ticket in it.
type batchAlone struct {
	fails, badAnswers int
	last              time.Time
	proven            bool // a run with other tickets was good since: no outage
}

// batchRetry is guarded by the filer's mutex.
type batchRetry struct {
	hold     batchBackoff
	size     int                   // of the next group; 0 = batchRunTickets
	failures []time.Time           // of the failed runs in batchFailedRunsIn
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

func (r *batchRetry) good(tickets []batchFetched) {
	r.hold, r.size = batchBackoff{}, 0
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
// it; else it can be a usage limit.
func (r *batchRetry) failed(why batchFailure, tickets []batchFetched, now time.Time) (giveUp bool) {
	r.hold = r.hold.failed(now)
	r.failures = append(r.failures, now)
	if why != batchNoResult && why != batchBadAnswer || len(tickets) == 0 {
		return false
	}
	r.size = max(1, len(tickets)/2)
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
	if why == batchBadAnswer {
		a.badAnswers++
	}
	r.alone[id] = a
	return a.badAnswers >= batchAloneTries || a.fails >= batchAloneTries && a.proven
}

// runFailed keeps a failed run, and says so when it was one too many.
func (d *batchDeps) runFailed(why batchFailure, tickets []batchFetched) (giveUp bool) {
	now := d.store.clock()
	d.filer.mu.Lock()
	giveUp = d.filer.retry.failed(why, tickets, now)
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
