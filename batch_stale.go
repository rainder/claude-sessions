package main

import "time"

// A session can take a ticket without a word to the ledger, and a ticket can be
// done elsewhere. Its entry then waits for ever, and filing adds new tickets to
// work that is finished. The backlog poll tells which tickets those are.

const (
	batchStaleAfter = 30 * time.Minute // missing from the backlog for this long
	batchStaleEvery = time.Minute      // the snapshot is read this often
)

// batchStale is what the loop knows of tickets that left the backlog. It is
// gone with a restart; the count then starts again.
type batchStale struct {
	readAt  time.Time            // when the snapshot was read last
	snapAt  time.Time            // the newest snapshot that counted
	missing map[string]time.Time // DR id → the first snapshot without it
}

// see counts one snapshot and returns the waiting tickets that at least two of
// them, batchStaleAfter apart, did not hold. Nil when there is nothing new: an
// old snapshot, one that was seen, or an empty one, which is no real answer.
func (s *batchStale) see(l batchLedger, snap batchSnapshot, now time.Time) []string {
	if len(snap.Tickets) == 0 || now.Sub(snap.At) > batchSnapshotFresh || !snap.At.After(s.snapAt) {
		return nil
	}
	s.snapAt = snap.At
	backlog := newBatchEligibility(snap, batchPolicy{}, now).backlog
	missing := map[string]time.Time{}
	var stale []string
	for _, b := range l.Batches {
		if b.Stage != batchWaiting {
			continue
		}
		for _, t := range b.Tickets {
			// One that was filed after the poll cannot be in it.
			if _, ok := backlog[t.ID]; ok || t.Joined || t.FiledAt.After(snap.At) {
				continue
			}
			first, ok := s.missing[t.ID]
			if !ok {
				first = snap.At
			}
			missing[t.ID] = first
			if snap.At.Sub(first) >= batchStaleAfter {
				stale = append(stale, t.ID)
			}
		}
	}
	s.missing = missing
	return stale
}

// dropStale takes the tickets out of the waiting batches. They go to a closed
// batch, which keeps the record; a ticket that comes back to the backlog is
// filed again. One that a live session is named after stays: new tickets of its
// area reach that session through it. It returns the ids of the batches that
// lost a ticket.
func (l *batchLedger) dropStale(ids []string, sessions []Session) (from []string) {
	for _, id := range ids {
		b := l.openBatchOf(id)
		if b == nil || b.Stage != batchWaiting {
			continue // it started, or was moved, in the meantime
		}
		if _, held := l.namedSession(id, b.ID, sessions); held {
			continue
		}
		var stay, left []batchTicket
		for _, t := range b.Tickets {
			if t.ID == id && !t.Joined {
				left = append(left, t)
			} else {
				stay = append(stay, t)
			}
		}
		if len(left) == 0 {
			continue
		}
		from = append(from, b.ID)
		if len(stay) == 0 {
			b.Stage = batchDone
			continue
		}
		b.Tickets = stay
		l.newBatchFrom(b, left).Stage = batchDone // b is not good after this
	}
	return from
}

// staleTickets reads the snapshot at most once per batchStaleEvery.
func (d *batchDeps) staleTickets(l batchLedger) []string {
	now := d.store.clock()
	if now.Sub(d.stale.readAt) < batchStaleEvery {
		return nil
	}
	d.stale.readAt = now
	snap, err := loadBatchSnapshot()
	if err != nil {
		d.logErr("backlog snapshot cannot be read", err)
		return nil
	}
	return d.stale.see(l, snap, now)
}
