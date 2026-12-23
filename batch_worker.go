package main

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"syscall"
	"time"
)

// The server's batch loop. Each tick writes into the ledger what the live
// sessions of the started batches are called now, and types the waiting
// messages into them. The messages live in the ledger's outbox, so a restart
// loses none.

const batchTickEvery = 15 * time.Second

// batchLogPath is a seam like the four paths in ticket_batches.go.
var batchLogPath = batchLogPathDefault

func batchLogPathDefault() string {
	if dir := claudeSessionsStateDir(); dir != "" {
		return filepath.Join(dir, "ticket-batches.log")
	}
	return ""
}

// logf appends one line to the batch log: batch ids and codes only.
func (d *batchDeps) logf(format string, args ...any) {
	if path := batchLogPath(); path != "" {
		appendFleetSayLog(path, d.store.clock().UTC().Format(time.RFC3339)+" "+fmt.Sprintf(format, args...)+"\n")
	}
}

// logOnce is logf for what every tick would repeat: one line per key per
// idleLogEvery.
func (d *batchDeps) logOnce(key, format string, args ...any) {
	now := d.store.clock()
	if at, ok := d.logAt[key]; ok && now.Sub(at) < idleLogEvery {
		return
	}
	if d.logAt == nil {
		d.logAt = map[string]time.Time{}
	}
	d.logAt[key] = now
	d.logf(format, args...)
}

// logErr logs a failed read or write in fixed words: the error of a file that
// cannot be decoded quotes it, and a ledger error can name a ticket.
func (d *batchDeps) logErr(what string, err error) {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		what += ": " + errno.Error()
	}
	d.logOnce(what, "%s", what)
}

// loadLedger reads the ledger and logs why it cannot.
func (d *batchDeps) loadLedger() (batchLedger, bool) {
	l, err := d.store.Load()
	var file *fs.PathError
	switch {
	case errors.As(err, &file):
		d.logErr("ledger cannot be read", err)
	case err != nil:
		d.logErr("ledger cannot be decoded", err)
	}
	return l, err == nil
}

// runBatches ticks forever; started by cmdServer. A panic in one tick is
// logged and the loop goes on: it must never take the server down. It sleeps
// first: a second server fails on the port before it types anything.
func (s *server) runBatches() {
	sleep := s.batches.sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	for {
		sleep(batchTickEvery)
		func() {
			defer func() {
				if recover() != nil {
					s.batches.logOnce("panic", "tick panicked")
				}
			}()
			s.batchTick()
		}()
	}
}

// errNoBatchChange ends an Update that has nothing to write.
var errNoBatchChange = errors.New("no change")

// batchTick is one pass. Only runBatches calls it, one at a time. With routing
// off it does nothing. Without a started batch or a message it costs one read
// of the ledger, and a tick that changes nothing writes nothing.
func (s *server) batchTick() {
	d := &s.batches
	lost := d.lost
	d.lost = nil // only two ticks in a row count
	cfg, err := d.loadConfig()
	if err != nil {
		d.logErr("config cannot be read", err)
	}
	if err != nil || !cfg.Routing {
		return
	}
	// Read before the session list: see followSessions.
	seen, ok := d.loadLedger()
	if !ok {
		return
	}
	if len(seen.Outbox) == 0 && !slices.ContainsFunc(seen.Batches, func(b ticketBatch) bool { return b.started() }) {
		return
	}
	sessions, err := s.collectLocal()
	if err != nil {
		d.logOnce("list", "session list failed")
		return
	}

	// A batch whose session id is missing for the second time may get another.
	gone := map[string]bool{}
	d.lost = map[string]string{}
	for i := range seen.Batches {
		if b := &seen.Batches[i]; b.started() && b.SessionID != "" && !slices.ContainsFunc(sessions, b.hasIDOf) {
			d.lost[b.ID] = b.SessionID
			gone[b.ID] = lost[b.ID] == b.SessionID
		}
	}

	// update runs change under the lock. Another process may have made it by now.
	update := func(change func(l *batchLedger) bool) bool {
		err := d.store.Update(func(l *batchLedger) error {
			if !change(l) {
				return errNoBatchChange
			}
			return nil
		})
		if err == nil || errors.Is(err, errNoBatchChange) {
			return true
		}
		d.logErr("ledger cannot be written", err)
		return false
	}
	settle := func(l *batchLedger) bool {
		followed := l.followSessions(seen, sessions, gone)
		return l.dropMessages(d.sent) || followed
	}
	if settle(&seen) && !update(settle) {
		return // nothing is sent while the ledger cannot be written
	}
	d.sent = nil

	told := map[string]bool{}
	for {
		// Read again before each send: a handover may have moved the message.
		now, ok := d.loadLedger()
		if !ok {
			return
		}
		m, target, ok := now.nextMessage(sessions, told)
		if !ok {
			return
		}
		// Outside the lock: this can take seconds.
		code, _ := s.idleDeliver(target, m.Text)
		if code != "sent" && code != "not_submitted" {
			d.logOnce("refused:"+code, "refused code=%s batch=%s", code, orDash(m.BatchID))
			continue
		}
		// not_submitted counts as sent: the text is in the box, and typing it
		// again would double it.
		d.logf("%s batch=%s", code, orDash(m.BatchID))
		d.sent = []batchMessage{m}
		if !update(func(l *batchLedger) bool { return l.dropMessages(d.sent) }) {
			return // the next tick drops it before it sends anything
		}
		d.sent = nil
		s.fleetPaneSeams().sleep(fleetSayGap) // the next send has to keep it
	}
}

// started: a session works on the batch, or did.
func (b *ticketBatch) started() bool { return b.Stage != batchWaiting && b.Stage != batchDone }

// record stores which session works on the batch. What the row cannot tell
// stays: a new session has no id yet, and tmux may not have answered.
func (b *ticketBatch) record(s Session) {
	if tmux := tmuxSessionPart(s.Tmux); tmux != "" {
		b.Tmux = tmux
	}
	if s.SessionID != "" {
		b.SessionID, b.Tool, b.CWD = s.SessionID, s.Tool, s.CWD
	}
}

// followSessions records the live session of each started batch: a rename or a
// migrate changes its tmux name, a /clear its id. gone holds the batches whose
// stored id may be replaced: the only row in the tmux session is the new one. A
// batch that changed after seen was loaded is left for the next tick: the
// session list, read right after seen, may be older than what the batch says
// now.
func (l *batchLedger) followSessions(seen batchLedger, sessions []Session, gone map[string]bool) (changed bool) {
	// All rows first: a batch changed here must not count against the next one.
	rows := make([]int, len(l.Batches))
	for i := range l.Batches {
		b := &l.Batches[i]
		if gone[b.ID] {
			rows[i] = l.onlyRow(b, sessions)
		} else {
			rows[i] = l.ownRow(b, sessions)
		}
	}
	for i, row := range rows {
		b := &l.Batches[i]
		was := seen.batchByID(b.ID)
		if row < 0 || !b.started() || was == nil || !was.UpdatedAt.Equal(b.UpdatedAt) {
			continue
		}
		s := sessions[row]
		stage, tmux, id, tool, cwd := b.Stage, b.Tmux, b.SessionID, b.Tool, b.CWD
		b.record(s)
		if b.Stage == batchStarting { // the launch may never have reported back
			b.Stage = batchWorking
		}
		if b.Stage != stage || b.Tmux != tmux || b.SessionID != id || b.Tool != tool || b.CWD != cwd {
			changed = true
		}
	}
	return changed
}

// dropMessages removes the sent messages, once each, and those for a batch that
// is done or missing.
func (l *batchLedger) dropMessages(sent []batchMessage) (changed bool) {
	for _, m := range sent {
		// A handover may have given it to another batch since.
		if i := slices.IndexFunc(l.Outbox, func(o batchMessage) bool { return o.At.Equal(m.At) && o.Text == m.redirected(o.BatchID).Text }); i >= 0 {
			l.Outbox = slices.Delete(l.Outbox, i, i+1)
			changed = true
		}
	}
	before := len(l.Outbox)
	l.Outbox = slices.DeleteFunc(l.Outbox, func(m batchMessage) bool {
		b := l.batchByID(m.BatchID)
		return m.BatchID != "" && (b == nil || b.Stage == batchDone)
	})
	return changed || len(l.Outbox) != before
}

// nextMessage is the oldest message for a live session that is not in told,
// and adds that session to told. target is for idleDeliver, where "" is FLEET:
// so a session without an id and a tmux name is never one.
func (l *batchLedger) nextMessage(sessions []Session, told map[string]bool) (m batchMessage, target string, ok bool) {
	for _, m := range l.Outbox {
		target, key := "", ""
		if m.BatchID != "" {
			b := l.batchByID(m.BatchID)
			if b == nil || !b.started() {
				continue
			}
			at := l.ownRow(b, sessions)
			if at < 0 {
				continue
			}
			s := sessions[at]
			if target = s.SessionID; target == "" {
				target = tmuxSessionPart(s.Tmux)
			}
			if target == "" {
				continue
			}
			key = idleKey(s)
		}
		if !told[key] {
			told[key] = true
			return m, target, true
		}
	}
	return batchMessage{}, "", false
}

// overlayTickets sets each row's Tickets from the ledger: the joined tickets of
// the open batches it works on. A ledger that cannot be read gives none; the
// loop logs why.
func (s *server) overlayTickets(sessions []Session) {
	for i := range sessions {
		sessions[i].Tickets = nil // a second overlay must not add them twice
	}
	l, err := s.batches.store.Load()
	if err != nil {
		return
	}
	for i := range l.Batches {
		b := &l.Batches[i]
		if b.Stage == batchDone {
			continue
		}
		at := l.ownRow(b, sessions)
		if at < 0 {
			continue
		}
		for _, t := range b.Tickets {
			if t.Joined && batchTicketRe.MatchString(t.ID) {
				sessions[at].Tickets = append(sessions[at].Tickets, t.ID)
			}
		}
	}
}
