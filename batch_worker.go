package main

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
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
	d.logMu.Lock()
	defer d.logMu.Unlock()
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

// batchTick is one pass. Only runBatches calls it, one at a time. Filing has a
// switch of its own; with routing off the tick does nothing else. Without a
// started batch or a message it costs one read of the ledger, and a tick that
// changes nothing writes nothing.
func (s *server) batchTick() {
	d := &s.batches
	cfg, err := d.loadConfig()
	if err != nil {
		d.logErr("config cannot be read", err)
	}
	if err != nil {
		return
	}
	s.startFiling(cfg)
	if !cfg.Routing {
		return
	}
	// Read before the session list: see followSessions.
	seen, ok := d.loadLedger()
	if !ok {
		return
	}
	stale := d.staleTickets(seen)
	prs, whole := d.shippedPRs(seen, cfg)
	if len(stale) == 0 && len(seen.Outbox) == 0 && len(d.stuck) == 0 && !slices.ContainsFunc(seen.Batches, func(b ticketBatch) bool { return b.started() }) {
		return
	}
	sessions, err := s.collectLocal()
	if err != nil {
		d.logOnce("list", "session list failed")
		return
	}

	// The live sessions, and those the started batches record.
	pids, moves := map[string]int{}, sessionMoves{}
	for i := range seen.Batches {
		if b := &seen.Batches[i]; b.started() {
			pids[b.SessionID] = d.pids[b.SessionID]
			if id := d.moves.current(b.SessionID); id != b.SessionID {
				moves[b.SessionID] = id
			}
		}
	}
	for _, s := range sessions {
		pids[s.SessionID] = s.PID
	}
	delete(pids, "") // no id is no conversation
	d.pids, d.moves = pids, moves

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
	var moved sessionMoves
	settle := func(l *batchLedger) (changed bool) {
		changed, moved = l.followSessions(seen, sessions, pids, moves)
		return l.dropMessages(d.sent) || changed
	}
	if settle(&seen) && !update(settle) {
		return // nothing is sent while the ledger cannot be written
	}
	d.sent = nil
	for from, to := range moved { // written now
		delete(moves, to) // back to an earlier conversation: no cycle
		moves[from] = to
	}

	if len(stale) > 0 {
		var from []string
		if update(func(l *batchLedger) bool { from = l.dropStale(stale, sessions); return len(from) > 0 }) && len(from) > 0 {
			d.logf("stale tickets=%d batches=%s", len(from), strings.Join(from, ","))
		}
	}
	if len(prs) > 0 {
		var ids []string
		follow := func(l *batchLedger) bool { ids = l.followPRs(prs, d.store.clock().UTC()); return len(ids) > 0 }
		if update(follow) {
			d.prsRead = d.prsRead || whole
			if len(ids) > 0 {
				d.logf("pull requests moved batches=%s", strings.Join(ids, ","))
			}
		}
	}

	s.submitStuck(sessions)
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
		who := fleetSayIdle
		who.ownLoop = true // submitStuck checks the batch first
		code, _ := s.idleDeliverAs(target, m.Text, who)
		if code != "sent" && code != "not_submitted" {
			d.logOnce("refused:"+code, "refused code=%s batch=%s", code, orDash(m.BatchID))
			continue
		}
		// not_submitted counts as sent: the text is in the box, and typing it
		// again would double it.
		d.logf("%s batch=%s", code, orDash(m.BatchID))
		if code == "not_submitted" {
			if d.stuck == nil {
				d.stuck = map[string]batchStuck{}
			}
			d.stuck[target] = batchStuck{batchID: m.BatchID, text: m.Text, at: s.fleetNow()}
		}
		d.sent = []batchMessage{m}
		if !update(func(l *batchLedger) bool { return l.dropMessages(d.sent) }) {
			return // the next tick drops it before it sends anything
		}
		d.sent = nil
		s.fleetPaneSeams().sleep(fleetSayGap) // the next send has to keep it
	}
}

// batchStuck is a typed message whose Enter did not take.
type batchStuck struct {
	batchID string // "" = FLEET
	text    string
	at      time.Time
}

// submitStuck presses Enter on the messages that are still in the box of their
// session: no other send may come to do it. It types nothing. One whose batch is
// closed, or has another session now, says what is not true any more: it is
// forgotten.
func (s *server) submitStuck(sessions []Session) {
	d := &s.batches
	if len(d.stuck) == 0 {
		return
	}
	now, ok := d.loadLedger()
	if !ok {
		return
	}
	for target, lo := range d.stuck {
		if lo.batchID != "" {
			b := now.batchByID(lo.batchID)
			if b == nil || !b.started() {
				delete(d.stuck, target)
				continue
			}
			// A session can be missing from one list.
			if at := now.ownRow(b, sessions); at >= 0 && sessions[at].SessionID != target && tmuxSessionPart(sessions[at].Tmux) != target {
				delete(d.stuck, target)
				continue
			}
		}
		who := fleetSayIdle
		who.leftoverOnly, who.ownLoop = true, true
		code, _ := s.idleDeliverAs(target, lo.text, who)
		if code == "sent" || code == "no_leftover" || s.fleetNow().Sub(lo.at) > fleetLeftoverTTL {
			delete(d.stuck, target)
		}
		if code == "sent" {
			d.logf("submitted a leftover")
			s.fleetPaneSeams().sleep(fleetSayGap)
		}
	}
}

// sessionMoves maps a session id to the one that replaced it in the ledger, for
// the ids that a batch still records. It never holds a cycle.
type sessionMoves map[string]string

// current is the id that id was last replaced by, id itself when it was not.
func (m sessionMoves) current(id string) string {
	for next, ok := m[id]; ok; next, ok = m[id] {
		id = next
	}
	return id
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
// migrate changes its tmux name, a /clear its id. A /clear keeps the process:
// the only row in the tmux session replaces a stored id when it has the PID
// that pids holds for that id. Without a known PID the batch keeps its record.
// A batch that changed after seen was loaded is left for the next tick: the
// session list, read right after seen, may be older than what the batch says
// now. moved holds the replaced ids.
func (l *batchLedger) followSessions(seen batchLedger, sessions []Session, pids map[string]int, moves sessionMoves) (changed bool, moved sessionMoves) {
	moved = sessionMoves{}
	// All rows first: a batch changed here must not count against the next one.
	rows := make([]int, len(l.Batches))
	for i := range l.Batches {
		b := &l.Batches[i]
		rows[i] = l.ownRow(b, sessions)
		if pid := pids[b.SessionID]; rows[i] < 0 && pid != 0 {
			if at := l.onlyRow(b, sessions, moves); at >= 0 && sessions[at].PID == pid {
				rows[i] = at
			}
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
		if id != "" && b.SessionID != id {
			moved[id] = b.SessionID
		}
	}
	return changed, moved
}

// dropMessages removes the sent messages, once each, and those for a batch that
// is done or missing. One that went to another batch while it was typed stays:
// that batch's session has not seen it.
func (l *batchLedger) dropMessages(sent []batchMessage) (changed bool) {
	for _, m := range sent {
		if i := slices.IndexFunc(l.Outbox, func(o batchMessage) bool { return o.BatchID == m.BatchID && o.At.Equal(m.At) && o.Text == m.Text }); i >= 0 {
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
// the open batches it works on. sessions is the full list: a filtered one can
// hide the row that makes a match unsure. A ledger that cannot be read gives
// none and false; the loop logs why. With routing off, or a config that cannot
// be read, the ledger says nothing about any session: none, and true.
func (s *server) overlayTickets(sessions []Session) (known bool) {
	for i := range sessions {
		sessions[i].Tickets = nil // a second overlay must not add them twice
	}
	if cfg, err := s.batches.loadConfig(); err != nil || !cfg.Routing {
		return true
	}
	l, err := s.batches.store.Load()
	if err != nil {
		return false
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
	return true
}
