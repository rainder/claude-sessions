package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The launch check: a launch that picks up tickets asks the batch ledger first,
// so that one batch gets one session. The HTTP path, `claude-sessions new` and
// the new-session screen share it. Anything that cannot be read lets the launch
// go on as if there were no batches; only a refusal stops one.

const batchPickupCommand = "/pickup-next-ticket"

const (
	launchAsIs    = "asis"    // start Request, no batch is involved
	launchStart   = "start"   // start Request for the batch
	launchJoined  = "joined"  // the live session gets the ticket
	launchAlready = "already" // the live session has the ticket
	launchResume  = "resume"  // resume the batch's old conversation
	launchRefuse  = "refuse"  // Notice says why
)

type batchLaunchRequest struct {
	CWD, Name, Prompt string
	Preset            string // preset name, or ""
	Cmd               string // --cmd binary, or ""
	CmdArgs           []string
	Alone             bool
	Suffix            string // tmux suffix the caller wants, "" = random
}

type batchLaunch struct {
	Action  string // one of the launch constants
	BatchID string
	Request batchLaunchRequest // what to launch, for asis and start
	Suffix  string             // tmux suffix fixed before the claim
	Tmux    string             // the live session, for joined and already
	Notice  string
	Err     error // what could not be read, for the log

	tickets []string    // what a start works on
	model   string      // what a start needs at least, "" = no matter
	old     ticketBatch // the batch before the claim, for a failed start or resume
	claimed time.Time
}

// batchDeps is what a launch check needs from the host. The zero value is
// production; the snapshot and policy files have package seams.
type batchDeps struct {
	store  batchStore
	config func() (batchConfig, error)                       // nil = loadBatchConfig
	resume func(tool, sessionID, cwd string) (string, error) // nil = resumeSessionAt
}

// decide is decideLaunch with the host's config. Only a pickup reads it.
func (d *batchDeps) decide(live func() ([]Session, error), req batchLaunchRequest) batchLaunch {
	asis := batchLaunch{Action: launchAsIs, Request: req, Suffix: req.Suffix}
	if _, _, ok := pickupTickets(req.Prompt); !ok {
		return asis
	}
	load := d.config
	if load == nil {
		load = loadBatchConfig
	}
	cfg, err := load()
	if err != nil {
		asis.Err = err
		return asis
	}
	return decideLaunch(&d.store, cfg, live, req)
}

// run carries the decision out and returns the tmux session name. start is
// called for asis and start only. An error in logged is for the log: it does
// not change what happened.
func (d *batchDeps) run(l batchLaunch, start func(req batchLaunchRequest, suffix string) (string, error)) (tmux string, err, logged error) {
	switch l.Action {
	case launchRefuse:
		return "", batchRefusal(l.Notice), l.Err
	case launchJoined, launchAlready:
		return l.Tmux, nil, l.Err
	case launchResume:
		resume := d.resume
		if resume == nil {
			resume = resumeSessionAt
		}
		if tmux, err = resume(l.old.Tool, l.old.SessionID, l.old.CWD); err != nil {
			err = fmt.Errorf("could not resume the batch's session: %w", err)
		}
	default:
		tmux, err = start(l.Request, l.Suffix)
	}
	return tmux, err, errors.Join(l.Err, finishLaunch(&d.store, l, tmux, err))
}

// pickupTickets reads the tickets of a pickup prompt: ids alone, or the pickup
// command with ids and any further text, which is rest. spawn.sh puts one line
// before every prompt.
func pickupTickets(prompt string) (ids []string, rest string, ok bool) {
	rest = strings.TrimSpace(prompt)
	if first, after, _ := strings.Cut(rest, "\n"); strings.TrimSpace(first) == "New worktree." {
		rest = strings.TrimSpace(after)
	}
	word, after := cutWord(rest)
	command := word == batchPickupCommand
	if command {
		rest = after
	}
	for rest != "" {
		word, after = cutWord(rest)
		id := batchTicketArg(word)
		if id == "" {
			break
		}
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
		rest = after
	}
	if len(ids) == 0 || rest != "" && !command {
		return nil, "", false
	}
	return ids, rest, true
}

// cutWord splits off the first word of a trimmed text.
func cutWord(s string) (word, rest string) {
	if i := strings.IndexAny(s, " \t\r\n"); i >= 0 {
		return s[:i], strings.TrimSpace(s[i:])
	}
	return s, ""
}

// decideLaunch decides one launch and claims the batch it starts or resumes.
// live reports this host's sessions; an error means "asis".
func decideLaunch(store *batchStore, cfg batchConfig, live func() ([]Session, error), req batchLaunchRequest) batchLaunch {
	asis := batchLaunch{Action: launchAsIs, Request: req, Suffix: req.Suffix}
	ids, rest, ok := pickupTickets(req.Prompt)
	if !ok || !cfg.Routing || !sameDir(req.CWD, cfg.Dir) {
		return asis
	}
	// All reads are done before the lock is taken.
	sessions, err := live()
	if err != nil {
		asis.Err = err
		return asis
	}
	snap, snapErr := loadBatchSnapshot()
	policy, policyErr := loadBatchPolicy()
	unread := errors.Join(snapErr, policyErr)

	suffix := req.Suffix
	if suffix == "" {
		suffix = randomSlug()
	}
	var l batchLaunch
	err = store.Update(func(ledger *batchLedger) error {
		now := store.clock().UTC()
		q := launchQuery{ids: ids, sessions: sessions, snap: snap, now: now,
			eligible: newBatchEligibility(snap, policy, now), tmux: MakeTmuxName(req.CWD, suffix, req.Name)}
		var err error
		if req.Alone {
			l, err = ledger.launchAlone(q)
		} else {
			l, err = ledger.launch(q)
		}
		return err
	})
	var refusal batchRefusal
	switch {
	case errors.As(err, &refusal):
		return batchLaunch{Action: launchRefuse, Notice: string(refusal), Err: unread}
	case err != nil:
		asis.Err = errors.Join(unread, err)
		return asis
	}
	l.Err = unread
	if l.Action != launchStart {
		return l
	}
	l.Suffix, l.Request = suffix, req
	l.Request.Prompt = batchPickupCommand + " " + strings.Join(l.tickets, " ")
	if rest != "" {
		l.Request.Prompt += "\n" + rest
	}
	presets, err := LoadCommandPresets()
	l.Err = errors.Join(l.Err, err)
	l.Request = raiseModel(l.Request, l.model, presets)
	return l
}

// sameDir: both paths are one directory, also through a symlink.
func sameDir(a, b string) bool {
	a = expandTilde(a)
	if filepath.Clean(a) == b {
		return true
	}
	sa, errA := os.Stat(a)
	sb, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(sa, sb)
}

// launchQuery is one launch, with everything that was read before the lock.
type launchQuery struct {
	ids      []string // the named tickets, never empty
	sessions []Session
	snap     batchSnapshot
	eligible batchEligibility
	tmux     string // the name a start will use
	now      time.Time
}

// launch decides for the named tickets. A refusal is an error, so it writes
// nothing.
func (l *batchLedger) launch(q launchQuery) (batchLaunch, error) {
	var in, unfiled []string // the open batches of the tickets, once each
	for _, id := range q.ids {
		if b := l.openBatchOf(id); b == nil {
			unfiled = append(unfiled, id)
		} else if !slices.Contains(in, b.ID) {
			in = append(in, b.ID)
		}
	}
	if len(in) > 1 && slices.ContainsFunc(in, func(id string) bool {
		b := l.batchByID(id)
		_, live := l.liveSession(b, q.ids, q)
		return live || b.Stage != batchWaiting
	}) {
		return batchLaunch{}, refuseBatch("the tickets are in different batches: %s", strings.Join(in, ", "))
	}
	if len(in) == 0 {
		in = []string{l.newBatch("", nil).ID}
	}
	b := l.batchByID(in[0])
	s, live := l.liveSession(b, q.ids, q)
	switch {
	case b.Stage == batchReview && live:
		held := slices.IndexFunc(q.ids, func(id string) bool { return !slices.Contains(unfiled, id) })
		return batchLaunch{}, refuseBatch("%s is in review in %s", q.ids[held], noticeText(tmuxSessionPart(s.Tmux)))
	case b.Stage == batchReview && len(unfiled) > 0:
		return batchLaunch{}, batchClosed(b)
	}
	for _, id := range unfiled {
		b.Tickets = append(b.Tickets, q.snap.ticket(id, "launch"))
	}
	if live {
		return l.joinLive(b, s, len(unfiled) == len(q.ids), q)
	}
	if b.Stage != batchWaiting && b.SessionID != "" {
		notice := "resumed the " + batchLead(b) + " session"
		l.joinNamed(b, q)
		return b.claim(launchResume, resumeTmuxName(b.Tool, b.SessionID, b.CWD), notice, q.now), nil
	}
	for _, id := range in {
		l.leaveBehind(id, q.ids, q.eligible, q.sessions)
	}
	b = l.batchByID(in[0])
	l.mergeAll(b, in, q.snap)
	return b.start(q), nil
}

// launchAlone gives the named tickets a batch of their own and starts it,
// unless a live session works on one of them.
func (l *batchLedger) launchAlone(q launchQuery) (batchLaunch, error) {
	own := ""
	for _, id := range q.ids {
		b := l.openBatchOf(id)
		s, live := Session{}, false
		if b == nil {
			s, live = l.namedSession(id, "", q.sessions)
		} else {
			// Filed into a started batch but not joined: its session does not
			// work on the ticket.
			i := slices.Index(batchTicketIDs(b), id)
			if b.Stage != batchWaiting && b.Tickets[i].Joined {
				s, live = l.liveSession(b, []string{id}, q)
			} else {
				s, live = l.namedSession(id, b.ID, q.sessions)
			}
			if b.Stage == batchWaiting && !slices.ContainsFunc(batchTicketIDs(b), func(t string) bool { return !slices.Contains(q.ids, t) }) {
				own = b.ID // it holds nothing else
			}
		}
		if live {
			return batchLaunch{}, alreadyIn(id, s)
		}
	}
	if own == "" {
		own = l.newBatch("", nil).ID
	}
	for _, id := range q.ids {
		if from := l.openBatchOf(id); from == nil {
			b := l.batchByID(own)
			b.Tickets = append(b.Tickets, q.snap.ticket(id, "launch"))
		} else if from.ID != own {
			l.moveTicket(id, own)
		}
	}
	b := l.batchByID(own)
	b.fillTiers(q.snap)
	return b.start(q), nil
}

// liveSession finds the live session of a batch: the recorded one, else the one
// a launch is bringing up, else one named after a ticket in ids or after the
// batch's first ticket.
func (l *batchLedger) liveSession(b *ticketBatch, ids []string, q launchQuery) (Session, bool) {
	if s, ok := b.recordedSession(q.sessions); ok {
		return s, true
	}
	if b.claimIsFresh(q.now) {
		return Session{Tmux: b.Tmux, SessionID: b.SessionID, Tool: b.Tool, CWD: b.CWD}, true
	}
	for _, id := range ids {
		if s, ok := l.namedSession(id, b.ID, q.sessions); ok {
			return s, true
		}
	}
	return l.batchSession(b, q.sessions)
}

// joinLive hands the named tickets to the batch's live session and records
// that session. unfiled: no batch held any of the tickets.
func (l *batchLedger) joinLive(b *ticketBatch, s Session, unfiled bool, q launchQuery) (batchLaunch, error) {
	tmux := tmuxSessionPart(s.Tmux)
	if tmux == "" {
		return batchLaunch{}, alreadyIn(q.ids[0], s)
	}
	b.Tmux = tmux
	if s.SessionID != "" { // a session that just came up has none yet
		b.SessionID, b.Tool, b.CWD = s.SessionID, s.Tool, s.CWD
	}
	if b.Stage == batchWaiting {
		// It works on the tickets in its name, and never registered.
		b.Stage, b.ClaimedAt = batchWorking, q.now
		for i := range b.Tickets {
			if t := &b.Tickets[i]; slices.Contains(sessionOwnTickets(s), t.ID) {
				t.Joined = true
			}
		}
	}
	for _, t := range b.Tickets {
		if t.Joined || !slices.Contains(q.ids, t.ID) {
			continue
		}
		if o, ok := l.namedSession(t.ID, b.ID, q.sessions); ok && tmuxSessionPart(o.Tmux) != tmux {
			return batchLaunch{}, alreadyIn(t.ID, o)
		}
	}
	out := batchLaunch{Action: launchAlready, BatchID: b.ID, Tmux: tmux}
	session := "the " + batchLead(b) + " session"
	if added := l.joinNamed(b, q); len(added) > 0 {
		out.Action, out.Notice = launchJoined, strings.Join(added, ", ")+" joined "+session
		return out, nil
	}
	if unfiled {
		session = noticeText(tmux)
	}
	verb := " is"
	if len(q.ids) > 1 {
		verb = " are"
	}
	out.Notice = strings.Join(q.ids, ", ") + verb + " already in " + session
	return out, nil
}

// joinNamed marks the named tickets of b as joined and leaves one message for
// the session about those that were not.
func (l *batchLedger) joinNamed(b *ticketBatch, q launchQuery) (added []string) {
	for i := range b.Tickets {
		if t := &b.Tickets[i]; !t.Joined && slices.Contains(q.ids, t.ID) {
			t.Joined = true
			added = append(added, t.ID)
		}
	}
	if len(added) > 0 {
		l.queueMessage(b.ID, batchJoinText(b.ID, added...), q.now)
	}
	return added
}

// start claims the batch for a new session that works on all its tickets.
func (b *ticketBatch) start(q launchQuery) batchLaunch {
	ids := batchTicketIDs(b)
	notice := "started " + ids[0]
	if len(ids) > 1 {
		notice = fmt.Sprintf("started %d tickets", len(ids))
	}
	out := b.claim(launchStart, q.tmux, notice, q.now)
	out.tickets, out.model = ids, b.wantedModel()
	for i := range b.Tickets {
		b.Tickets[i].Joined = true
	}
	b.SessionID, b.Tool, b.CWD = "", "", ""
	if b.Stage != batchReview { // the PR stays open
		b.Stage = batchStarting
	}
	return out
}

// claim records the tmux session that is about to start, before it starts.
func (b *ticketBatch) claim(action, tmux, notice string, now time.Time) batchLaunch {
	out := batchLaunch{Action: action, BatchID: b.ID, Notice: notice, old: *b, claimed: now}
	b.Tmux, b.ClaimedAt = tmux, now
	return out
}

// finishLaunch records how a claimed launch ended: the batch works, a failed
// start waits again, and a failed resume, or a failed start of a batch in
// review, is as before the claim. A claim that is not this launch's any more
// is left alone.
func finishLaunch(store *batchStore, l batchLaunch, tmux string, err error) error {
	if l.Action != launchStart && l.Action != launchResume {
		return nil
	}
	return store.Update(func(ledger *batchLedger) error {
		b := ledger.batchByID(l.BatchID)
		switch {
		case b == nil || b.Stage == batchDone || !b.ClaimedAt.Equal(l.claimed):
		case err == nil:
			b.Tmux = tmux
			if b.Stage == batchStarting {
				b.Stage = batchWorking
			}
		case l.Action == launchResume || b.Stage == batchReview:
			b.Tmux, b.ClaimedAt = l.old.Tmux, l.old.ClaimedAt
		default:
			b.Stage, b.Tmux, b.ClaimedAt = batchWaiting, "", time.Time{}
			for i := range b.Tickets {
				b.Tickets[i].Joined = false
			}
		}
		return nil
	})
}

// batchLead names a batch's session in a notice: its first joined ticket.
func batchLead(b *ticketBatch) string {
	i := max(0, slices.IndexFunc(b.Tickets, func(t batchTicket) bool { return t.Joined }))
	return noticeText(b.Tickets[i].ID)
}

// noticeText scrubs a name from the ledger or the session list for a notice.
func noticeText(s string) string {
	return scrubEventField(s, idleLabelRe, 100)
}

// alreadyIn refuses a ticket that another live session works on.
func alreadyIn(ticketID string, s Session) error {
	if tmux := tmuxSessionPart(s.Tmux); tmux != "" {
		return refuseBatch("%s is already in %s", ticketID, noticeText(tmux))
	}
	return refuseBatch("%s is already in a session outside tmux", ticketID)
}

// batchEfforts[i] is grok's effort where claude runs batchModels[i].
var batchEfforts = []string{"low", "medium", "high"}

// raiseModel moves the launch up to the wanted model when the caller chose a
// lower one. The program stays: grok gets a higher effort instead, and any
// other binary is left alone. So is a model it does not know.
func raiseModel(req batchLaunchRequest, want string, presets []CommandPreset) batchLaunchRequest {
	if req.Cmd != "" {
		if words, ok := raiseWords(append([]string{req.Cmd}, req.CmdArgs...), want); ok {
			req.CmdArgs = words[1:]
		}
		return req
	}
	preset, ok := findCommandPreset(presets, req.Preset)
	if req.Preset == "" && len(presets) > 0 {
		preset, ok = presets[0], true
	}
	if !ok {
		return req
	}
	words := strings.Fields(preset.Command)
	raised, ok := raiseWords(words, want)
	if !ok {
		return req
	}
	for _, p := range presets {
		w := strings.Fields(p.Command)
		// A claude preset is found by the model's name, a grok one by its
		// command: the effort is the only difference.
		if len(w) > 0 && w[0] == words[0] && (words[0] == "claude" && p.Name == want || slices.Equal(w, raised)) {
			req.Preset = p.Name
			break
		}
	}
	return req
}

var batchModelRe = regexp.MustCompile(`(?i)haiku|sonnet|opus|fable`)

// raiseWords replaces the model of a claude command or the effort of a grok
// one, false when there is nothing to raise.
func raiseWords(words []string, want string) ([]string, bool) {
	level := slices.Index(batchModels, want)
	if level < 0 || len(words) == 0 {
		return nil, false
	}
	var flag, value string
	var rank func(string) (int, bool)
	switch words[0] {
	case "claude":
		flag, value = "--model", strings.ToLower(want)
		rank = func(s string) (int, bool) {
			name := batchModelRe.FindString(s)
			// Haiku is not in batchModels: -1, below all of them.
			return slices.IndexFunc(batchModels, func(m string) bool { return strings.EqualFold(m, name) }), name != ""
		}
	case toolGrok:
		flag, value = "--reasoning-effort", batchEfforts[level]
		rank = func(s string) (int, bool) { i := slices.Index(batchEfforts, s); return i, i >= 0 }
	default:
		return nil, false
	}
	for i, w := range words {
		prefix, now := "", ""
		switch {
		case w == flag && i+1 < len(words):
			i++
			now = words[i]
		case strings.HasPrefix(w, flag+"="):
			prefix, now = flag+"=", w[len(flag)+1:]
		default:
			continue
		}
		if at, ok := rank(now); !ok || at >= level {
			return nil, false
		}
		words = slices.Clone(words)
		words[i] = prefix + value
		return words, true
	}
	return nil, false
}
