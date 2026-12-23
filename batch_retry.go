package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// What a failed filing run means for the next one. Every run costs money, and
// one ticket can make each run fail that has it. So a failed group is split
// until the ticket is alone, and a ticket that keeps failing alone gets its own
// batch. All but the count of the failed runs is in memory: a restart only tries
// again.

const (
	batchFailedRunsMax = 12 // paid ones in batchFailedRunsIn, then filing pauses
	batchNewRunsFrom   = 8  // of those; the rest are for tickets that do not rest
	batchFailedRunsIn  = 24 * time.Hour
	batchGoodRuns      = 3 // in a row, then a group is full size again
	batchAloneTries    = 3
	batchAloneKeep     = 30 * 24 * time.Hour // then a failure alone is forgotten
)

// batchAloneRests are the waits of a ticket after its batchAloneTries-th failure
// alone, the next one and any later one: more runs would prove nothing, but an
// outage may have been short.
var batchAloneRests = []time.Duration{30 * time.Minute, 2 * time.Hour, 6 * time.Hour}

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
	fails   int       // but the free ones
	failAt  time.Time // of the last of those
	counted int       // the failures that speak against the ticket
	last    time.Time // of any failure
	proven  bool      // a run with other tickets was good since: no outage
}

// batchRetry is guarded by the filer's mutex.
type batchRetry struct {
	hold     batchBackoff
	size     int                   // of the next group; 0 = batchRunTickets
	goodRuns int                   // in a row since the last split
	alone    map[string]batchAlone // by ClickUp task id

	// The starts of the paid failed runs in batchFailedRunsIn, as in the file. A
	// run that goes on is the last one.
	failures []time.Time
	loaded   bool // the file was read
}

func (r *batchRetry) waits(now time.Time) bool {
	return r.hold.waits(now) || r.failedRuns(now) >= batchFailedRunsMax
}

func (r *batchRetry) failedRuns(now time.Time) int {
	r.failures = slices.DeleteFunc(r.failures, func(at time.Time) bool { return now.Sub(at) >= batchFailedRunsIn })
	return len(r.failures)
}

// rests: the ticket failed often enough, but nothing shows that it is the
// ticket. To ask again soon would only use up the runs that a new ticket needs.
func (r *batchRetry) rests(id string, now time.Time) bool {
	a := r.alone[id]
	if a.fails < batchAloneTries || a.proven {
		return false
	}
	rest := batchAloneRests[min(a.fails-batchAloneTries, len(batchAloneRests)-1)]
	return now.Sub(a.failAt) < rest || r.failedRuns(now) >= batchNewRunsFrom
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
// it; else it can be an outage.
func (r *batchRetry) failed(why batchFailure, cost float64, tickets []batchFetched, now time.Time) (giveUp bool) {
	r.hold = r.hold.failed(now)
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
	a.last = now
	if cost != 0 {
		a.fails, a.failAt = a.fails+1, now
	}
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

// batchFailedRunsPath is the file with the failed runs of a day: a restart must
// not give new ones. It is beside the snapshot, "" with no home directory.
func batchFailedRunsPath() string {
	snapshot := batchSnapshotPath()
	if snapshot == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(snapshot), "batch-failed-runs.json")
}

type batchFailedRuns struct {
	Failed []time.Time `json:"failed"`
}

// loadFailedRuns reads the file once per process. One that cannot be read is an
// empty one.
func (d *batchDeps) loadFailedRuns() {
	r := &d.filer.retry
	d.filer.mu.Lock()
	defer d.filer.mu.Unlock()
	if r.loaded {
		return
	}
	r.loaded = true
	data, err := os.ReadFile(batchFailedRunsPath())
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	var state batchFailedRuns
	if err == nil {
		err = json.Unmarshal(data, &state)
	}
	if err != nil {
		d.logErr("failed runs cannot be read", err)
		return
	}
	now := d.store.clock()
	for _, at := range state.Failed {
		if at.After(now) { // the clock was wrong: it must end some day
			at = now
		}
		r.failures = append(r.failures, at)
	}
}

// saveFailedRunsLocked writes the failed runs. The caller holds the filer's mutex.
func (d *batchDeps) saveFailedRunsLocked() error {
	path := batchFailedRunsPath()
	if path == "" {
		return errors.New("no home directory")
	}
	data, err := json.Marshal(batchFailedRuns{Failed: notNil(d.filer.retry.failures)})
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(data, '\n'), 0o600)
}

// countRun counts a run as failed before it is paid for: the server can end in
// the middle of it. false: it cannot be stored, so it must not start.
func (d *batchDeps) countRun() bool {
	r := &d.filer.retry
	d.filer.mu.Lock()
	defer d.filer.mu.Unlock()
	r.failures = append(r.failures, d.store.clock().UTC())
	if err := d.saveFailedRunsLocked(); err != nil {
		r.failures = r.failures[:len(r.failures)-1]
		d.logErr("failed runs cannot be written", err)
		return false
	}
	return true
}

// uncountRun takes the run of countRun back: it was good, or known to be free,
// or it says nothing about the tickets.
func (d *batchDeps) uncountRun() {
	r := &d.filer.retry
	d.filer.mu.Lock()
	defer d.filer.mu.Unlock()
	if n := len(r.failures); n > 0 {
		r.failures = r.failures[:n-1]
	}
	if err := d.saveFailedRunsLocked(); err != nil {
		d.logErr("failed runs cannot be written", err)
	}
}

// runFailed keeps a failed run, and says so when it was one too many.
func (d *batchDeps) runFailed(why batchFailure, cost float64, tickets []batchFetched) (giveUp bool) {
	if why == batchNotStarted || cost == 0 {
		d.uncountRun()
	}
	now := d.store.clock()
	d.filer.mu.Lock()
	giveUp = d.filer.retry.failed(why, cost, tickets, now)
	paused := d.filer.retry.failedRuns(now) >= batchFailedRunsMax
	d.filer.mu.Unlock()
	if paused {
		d.logf("filing paused: %d failed runs in %.0f h", batchFailedRunsMax, batchFailedRunsIn.Hours())
	}
	return giveUp
}

func (d *batchDeps) runGood(tickets []batchFetched) {
	d.uncountRun()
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
