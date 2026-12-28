package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Ticket batches: related tickets are worked in one session and shipped in
// one PR. The ledger says which ticket is in which batch. The server and the
// CLI both write it, so every write is one Update: read, change, replace,
// under an exclusive lock.
//
// Errors from this file end up in logs, so they hold no ticket id and no
// title: batch ids and codes only.

const (
	batchLedgerVersion = 1
	batchDoneKeep      = 14 * 24 * time.Hour // a done batch untouched this long is dropped
	batchLockWait      = 3 * time.Second     // then Update gives up
	batchLockRetry     = 10 * time.Millisecond
	batchClaimFresh    = 3 * time.Minute // a launch has this long to bring its session up
	batchClaimStart    = time.Minute     // and must begin to start it in this time
	batchSnapshotFresh = 15 * time.Minute
	batchNotesMax      = 10 // per batch
)

type batchStage string

const (
	batchWaiting  batchStage = "waiting"
	batchStarting batchStage = "starting"
	batchWorking  batchStage = "working"
	batchReview   batchStage = "review"
	batchDone     batchStage = "done"
)

type batchTicket struct {
	ID       string    `json:"id"`     // DR-10346
	TaskID   string    `json:"taskId"` // ClickUp's own id
	Title    string    `json:"title"`
	Cx       string    `json:"cx"` // "cx:high" ... or ""
	Tags     []string  `json:"tags"`
	Priority string    `json:"priority"`
	Creator  string    `json:"creator"` // "" = not known
	FiledBy  string    `json:"filedBy"`
	Reason   string    `json:"reason"`
	Flag     bool      `json:"flag"`    // the run was unsure
	Joined   bool      `json:"joined"`  // handed to the batch's session
	FiledAt  time.Time `json:"filedAt"` // when it entered the ledger
}

// batchNote is what a session wrote for the one that took its tickets over. It
// is another session's text: shown as data, never typed into a session.
type batchNote struct {
	From string    `json:"from"` // batch id
	At   time.Time `json:"at"`
	Text string    `json:"text"`
}

type ticketBatch struct {
	ID        string        `json:"id"` // "b" + counter
	Stage     batchStage    `json:"stage"`
	Area      string        `json:"area"`
	Files     []string      `json:"files"`
	Tickets   []batchTicket `json:"tickets"`
	Notes     []batchNote   `json:"notes"` // oldest first, at most batchNotesMax
	Model     string        `json:"model"` // "" | "Fable" | "Opus" | "Sonnet", set by FLEET
	Tmux      string        `json:"tmux"`
	SessionID string        `json:"sessionId"`
	Tool      string        `json:"tool"` // "" = claude, "grok"
	CWD       string        `json:"cwd"`
	PR        int           `json:"pr"`
	AreaAt    time.Time     `json:"areaAt"` // when its session recorded area and files; zero = a guess from filing
	ClaimedAt time.Time     `json:"claimedAt"`
	UpdatedAt time.Time     `json:"updatedAt"` // set by Update on every change
}

// canJoin: a ticket may still be added. From review on the PR is out.
func (b *ticketBatch) canJoin() bool {
	return b.Stage == batchWaiting || b.Stage == batchStarting || b.Stage == batchWorking
}

// takesFiled: the filing run may add a ticket. Not beside an unsure one that no
// session has yet: it can wait for an answer and would hold the others up. A
// person or FLEET still can, with a move.
func (b *ticketBatch) takesFiled() bool {
	return b.canJoin() && !slices.ContainsFunc(b.Tickets, func(t batchTicket) bool { return t.Flag && !t.Joined })
}

// claimIsFresh: a launch started or resumed the batch's session a moment ago.
// Such a batch counts as live in every started stage: a session list that was
// read before the lock may not have the new session yet.
func (b *ticketBatch) claimIsFresh(now time.Time) bool {
	return b.Stage != batchWaiting && b.Stage != batchDone && now.Sub(b.ClaimedAt) < batchClaimFresh
}

// clean is a copy with its foreign text scrubbed: ClickUp's, the filing run's,
// and whatever an older build or a hand edit left in the ledger.
func (b ticketBatch) clean() ticketBatch {
	b.Area = scrubIfAny(b.Area, batchText)
	files := make([]string, len(b.Files))
	for i, f := range b.Files {
		files[i] = batchFileText(f)
	}
	b.Files = files
	tickets := make([]batchTicket, len(b.Tickets))
	for i, t := range b.Tickets {
		tickets[i] = t.clean()
	}
	b.Tickets = tickets
	notes := make([]batchNote, len(b.Notes))
	for i, n := range b.Notes {
		notes[i] = batchNote{From: noticeText(n.From), At: n.At, Text: batchText(n.Text)}
	}
	b.Notes = notes
	return b
}

// addNotes keeps the newest notes, the oldest of them first.
func (b *ticketBatch) addNotes(notes ...batchNote) {
	b.Notes = append(slices.Clone(b.Notes), notes...)
	slices.SortStableFunc(b.Notes, func(x, y batchNote) int { return x.At.Compare(y.At) })
	b.Notes = b.Notes[max(0, len(b.Notes)-batchNotesMax):]
}

// clean is the same for one ticket. A tag that holds nothing else is dropped.
func (t batchTicket) clean() batchTicket {
	t.Title = scrubIfAny(t.Title, clickupTitle)
	t.Reason = scrubIfAny(t.Reason, batchText)
	t.Creator = scrubIfAny(t.Creator, clickupTitle)
	tags := make([]string, 0, len(t.Tags))
	for _, tag := range t.Tags {
		if tag = idleSanitize(tag); tag != "-" {
			tags = append(tags, tag)
		}
	}
	t.Tags = tags
	return t
}

// scrubIfAny keeps "" as it is; the scrubbers make it "-".
func scrubIfAny(s string, scrub func(string) string) string {
	if s == "" {
		return ""
	}
	return scrub(s)
}

type batchMessage struct {
	BatchID string    `json:"batchId"` // "" = FLEET
	Text    string    `json:"text"`
	At      time.Time `json:"at"`
}

type batchLedger struct {
	Version int            `json:"version"`
	NextID  int            `json:"nextId"`
	Batches []ticketBatch  `json:"batches"`
	Outbox  []batchMessage `json:"outbox"`
}

// openBatchOf returns the batch that holds the ticket, in any stage but done,
// or nil. The pointer is into l.Batches: newBatch may invalidate it.
func (l *batchLedger) openBatchOf(ticketID string) *ticketBatch {
	for i := range l.Batches {
		b := &l.Batches[i]
		if b.Stage == batchDone {
			continue
		}
		for _, t := range b.Tickets {
			if t.ID == ticketID {
				return b
			}
		}
	}
	return nil
}

// batchByID returns the batch, or nil. The pointer rule of openBatchOf holds.
func (l *batchLedger) batchByID(id string) *ticketBatch {
	for i := range l.Batches {
		if l.Batches[i].ID == id {
			return &l.Batches[i]
		}
	}
	return nil
}

// batchSession finds the live session of a batch: the recorded one, else the
// one named after the batch's first ticket. A disabled or a grok row counts
// like any other.
func (l *batchLedger) batchSession(b *ticketBatch, sessions []Session) (Session, bool) {
	if s, ok := b.recordedSession(sessions); ok || len(b.Tickets) == 0 {
		return s, ok
	}
	return l.namedSession(b.Tickets[0].ID, b.ID, sessions)
}

// recordedSession finds the session that the batch records: by session id,
// else by tmux session name (migrate and resume change the name, a /clear
// changes the id).
func (b *ticketBatch) recordedSession(sessions []Session) (Session, bool) {
	if i := slices.IndexFunc(sessions, b.hasIDOf); i >= 0 {
		return sessions[i], true
	}
	if i := slices.IndexFunc(sessions, b.records); i >= 0 {
		return sessions[i], true
	}
	return Session{}, false
}

func (b *ticketBatch) hasIDOf(s Session) bool {
	return b.SessionID != "" && b.SessionID == s.SessionID
}

// records: the row has the batch's session id or its tmux session name.
func (b *ticketBatch) records(s Session) bool {
	name := tmuxSessionPart(s.Tmux)
	return b.hasIDOf(s) || name != "" && tmuxSessionPart(b.Tmux) == name
}

// ownRow is the place of the batch's session in the list, -1 for none. It is
// stricter than recordedSession, which only says that someone is there: a tmux
// session can hold another program beside or after the batch's one. A batch
// with a session id has only the row with that id.
func (l *batchLedger) ownRow(b *ticketBatch, sessions []Session) int {
	if b.SessionID == "" {
		return l.onlyRow(b, sessions, nil)
	}
	return slices.IndexFunc(sessions, b.hasIDOf)
}

// onlyRow is the place of the one row in the batch's tmux session, -1 when
// there are more, or when another open batch records it. A batch that records
// the same session as b is no other one: a session can work on two, and moves
// tells when one of them followed a /clear before the other.
func (l *batchLedger) onlyRow(b *ticketBatch, sessions []Session, moves sessionMoves) int {
	name, at := tmuxSessionPart(b.Tmux), -1
	for i, s := range sessions {
		if name == "" || tmuxSessionPart(s.Tmux) != name {
			continue
		}
		if at >= 0 {
			return -1
		}
		at = i
	}
	if at >= 0 && slices.ContainsFunc(l.Batches, func(o ticketBatch) bool {
		same := tmuxSessionPart(o.Tmux) == name && moves.current(o.SessionID) == moves.current(b.SessionID)
		return o.ID != b.ID && o.Stage != batchDone && !same && o.records(sessions[at])
	}) {
		return -1
	}
	return at
}

// namedSession finds a live session named after the ticket. One that an open
// batch other than batchID records is skipped: it works on that batch, and its
// name can be older than the last change of the tickets.
func (l *batchLedger) namedSession(ticketID, batchID string, sessions []Session) (Session, bool) {
	for _, s := range sessions {
		if !slices.Contains(sessionOwnTickets(s), ticketID) {
			continue
		}
		if !slices.ContainsFunc(l.Batches, func(b ticketBatch) bool {
			return b.ID != batchID && b.Stage != batchDone && b.records(s)
		}) {
			return s, true
		}
	}
	return Session{}, false
}

// namesake finds a live session named after a ticket that a next session of b
// would work on: a joined one, or one of named.
func (l *batchLedger) namesake(b *ticketBatch, named []string, sessions []Session) (ticketID string, s Session, ok bool) {
	for _, t := range b.Tickets {
		if t.Joined || slices.Contains(named, t.ID) {
			if s, ok := l.namedSession(t.ID, b.ID, sessions); ok {
				return t.ID, s, true
			}
		}
	}
	return "", Session{}, false
}

// moveTicket moves the ticket from its open batch to the end of batch toID and
// returns it there, or nil when one of the two does not exist. A batch that
// loses its last ticket is done, and its messages and notes follow that ticket.
func (l *batchLedger) moveTicket(ticketID, toID string) *batchTicket {
	from, to := l.openBatchOf(ticketID), l.batchByID(toID)
	if from == nil || to == nil {
		return nil
	}
	i := slices.IndexFunc(from.Tickets, func(t batchTicket) bool { return t.ID == ticketID })
	t := from.Tickets[i]
	from.Tickets = slices.Delete(from.Tickets, i, i+1)
	to.Tickets = append(to.Tickets, t)
	if len(from.Tickets) == 0 {
		from.Stage = batchDone
		to.addNotes(from.Notes...)
		from.Notes = nil
		l.redirectMessages(from.ID, to.ID)
	} else {
		l.dropLeftJoins(from)
	}
	return &to.Tickets[len(to.Tickets)-1]
}

// batchJoinText is the one line a session gets when tickets join its batch.
// It holds ids only: the session reads the rest from the ledger.
func batchJoinText(batchID string, ticketIDs ...string) string {
	return fmt.Sprintf("Batch %s: %s joined this session. Run: claude-sessions batch show %s",
		batchID, strings.Join(ticketIDs, ", "), batchID)
}

// batchJoinedRe finds the ticket ids in it.
var batchJoinedRe = regexp.MustCompile(`DR-\d+`)

// dropLeftJoins takes the tickets that left a batch out of its join messages,
// and removes a message that names none any more: its session must not start on
// those.
func (l *batchLedger) dropLeftJoins(b *ticketBatch) {
	ids := batchTicketIDs(b)
	l.Outbox = slices.DeleteFunc(l.Outbox, func(m batchMessage) bool {
		return m.BatchID == b.ID && !slices.ContainsFunc(batchJoinedRe.FindAllString(m.Text, -1), func(id string) bool { return slices.Contains(ids, id) })
	})
	for i, m := range l.Outbox {
		named := batchJoinedRe.FindAllString(m.Text, -1)
		if m.BatchID != b.ID || m.Text != batchJoinText(b.ID, named...) {
			continue
		}
		named = slices.DeleteFunc(named, func(id string) bool { return !slices.Contains(ids, id) })
		l.Outbox[i].Text = batchJoinText(b.ID, named...)
	}
}

func (l *batchLedger) queueMessage(batchID, text string, at time.Time) {
	l.Outbox = append(l.Outbox, batchMessage{BatchID: batchID, Text: text, At: at})
}

// absorb moves everything of another open batch into b and closes the other.
func (l *batchLedger) absorb(b, from *ticketBatch) {
	b.Tickets = append(b.Tickets, from.Tickets...)
	b.addNotes(from.Notes...)
	from.Tickets, from.Notes, from.Stage = nil, nil, batchDone
	l.redirectMessages(from.ID, b.ID)
}

// leaveBehind moves the tickets of a waiting batch that may not start now to a
// new waiting batch: not eligible, or worked on by one of the live sessions.
// The named tickets and those a session had before stay. No pointer into
// l.Batches is good after it.
func (l *batchLedger) leaveBehind(batchID string, named []string, e batchEligibility, sessions []Session) {
	b := l.batchByID(batchID)
	var stay, left []batchTicket
	for _, t := range b.Tickets {
		_, held := l.namedSession(t.ID, b.ID, sessions)
		// The id goes into a prompt, and the ledger can be edited by hand.
		if batchTicketRe.MatchString(t.ID) && (t.Joined || slices.Contains(named, t.ID) || !held && e.allows(t)) {
			stay = append(stay, t)
		} else {
			left = append(left, t)
		}
	}
	if len(left) > 0 {
		b.Tickets = stay
		l.newBatchFrom(b, left)
	}
}

// newBatchFrom is newBatch for tickets that leave b, with what b knows of them.
func (l *batchLedger) newBatchFrom(b *ticketBatch, left []batchTicket) *ticketBatch {
	model, notes := b.Model, slices.Clone(b.Notes)
	next := l.newBatch(b.Area, slices.Clone(b.Files), left...)
	next.Model, next.Notes = model, notes
	return next
}

// fillTiers gives a ticket without a cx tier the one from the snapshot. The tag
// is often set after the ticket was filed.
func (b *ticketBatch) fillTiers(snap batchSnapshot) {
	for i := range b.Tickets {
		if t := &b.Tickets[i]; t.Cx == "" {
			t.Cx = snap.ticket(t.ID, "", t.FiledAt).Cx
		}
	}
}

// redirectMessages sends what still waits for a closed batch to the batch that
// has its tickets now.
func (l *batchLedger) redirectMessages(fromID, toID string) {
	for i, m := range l.Outbox {
		if m.BatchID == fromID {
			// The two places where batchJoinText has the id.
			m.Text = strings.Replace(m.Text, "Batch "+fromID+":", "Batch "+toID+":", 1)
			m.Text = strings.Replace(m.Text, "batch show "+fromID, "batch show "+toID, 1)
			m.BatchID = toID
			l.Outbox[i] = m
		}
	}
}

// newBatch adds a waiting batch. The returned pointer, and any other one into
// l.Batches, is good only until the next newBatch: the slice may move.
func (l *batchLedger) newBatch(area string, files []string, tickets ...batchTicket) *ticketBatch {
	l.Batches = append(l.Batches, ticketBatch{
		ID:      fmt.Sprintf("b%d", l.NextID),
		Stage:   batchWaiting,
		Area:    area,
		Files:   files,
		Tickets: tickets,
	})
	l.NextID++
	return &l.Batches[len(l.Batches)-1]
}

// checkOneOpenBatch refuses a ledger with one ticket in two open batches: two
// sessions would work on it.
func (l *batchLedger) checkOneOpenBatch() error {
	in := map[string]string{} // ticket id → batch id
	for _, b := range l.Batches {
		if b.Stage == batchDone {
			continue
		}
		for _, t := range b.Tickets {
			if other, ok := in[t.ID]; ok && other != b.ID {
				return fmt.Errorf("batches %s and %s hold the same ticket", other, b.ID)
			}
			in[t.ID] = b.ID
		}
	}
	return nil
}

var batchIDRe = regexp.MustCompile(`^b([1-9][0-9]{0,8})$`)

// batchNumber is the counter in a batch id, 0 for anything that is not one.
func batchNumber(id string) int {
	m := batchIDRe.FindStringSubmatch(id)
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

// checkIDs refuses a ledger whose ids are not unique, or whose counter would
// give out a used id again. The odd id itself is not in the error: it came
// from the file, and errors are logged.
func (l *batchLedger) checkIDs() error {
	seen := map[int]bool{}
	for _, b := range l.Batches {
		n := batchNumber(b.ID)
		switch {
		case n == 0:
			return errors.New("batch ledger: a batch id is not b<number>")
		case seen[n]:
			return fmt.Errorf("batch ledger: two batches have the id %s", b.ID)
		case n >= l.NextID:
			return fmt.Errorf("batch ledger: nextId is not above %s", b.ID)
		}
		seen[n] = true
	}
	return nil
}

// fillEmpty makes every nil list an empty one, so the file and --json never
// say null, and a nil list never counts as a change.
func (l *batchLedger) fillEmpty() {
	l.Batches = notNil(l.Batches)
	l.Outbox = notNil(l.Outbox)
	for i := range l.Batches {
		b := &l.Batches[i]
		b.Files = notNil(b.Files)
		b.Tickets = notNil(b.Tickets)
		b.Notes = notNil(b.Notes)
		for j := range b.Tickets {
			b.Tickets[j].Tags = notNil(b.Tickets[j].Tags)
		}
	}
}

func notNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// batchKeyError is a key that this build does not know. Its text does not hold
// the key: only a person who typed a batch command sees that.
type batchKeyError string

func (e batchKeyError) Error() string { return "unknown key" }

// batchJSONError says in fixed words what is wrong with a file. The decoder's
// own text quotes the file, and these errors reach stderr and logs.
func batchJSONError(file string, err error) error {
	if err == nil {
		return nil
	}
	if key, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
		if s, err := strconv.Unquote(key); err == nil {
			key = s
		}
		return fmt.Errorf("%s: %w", file, batchKeyError(key))
	}
	return errors.New(file + ": not valid JSON")
}

// decodeBatchLedger is strict: a key this build does not know comes from a
// newer one, and the next Update would erase it.
func decodeBatchLedger(data []byte) (batchLedger, error) {
	var l batchLedger
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&l); err != nil {
		return batchLedger{}, batchJSONError("batch ledger", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return batchLedger{}, errors.New("batch ledger: trailing data after the JSON object")
	}
	if l.Version != batchLedgerVersion {
		return batchLedger{}, fmt.Errorf("batch ledger: version is not %d", batchLedgerVersion)
	}
	// Without the counter a new batch would reuse the id of an old one.
	if l.NextID < 1 {
		return batchLedger{}, errors.New("batch ledger: nextId is missing")
	}
	if err := l.checkIDs(); err != nil {
		return batchLedger{}, err
	}
	l.fillEmpty()
	return l, nil
}

type batchStore struct {
	path string           // "" = the default ledger path
	now  func() time.Time // nil = time.Now

	lockWait time.Duration // how long Update waits for the lock; 0 = batchLockWait
}

func (s *batchStore) file() (string, error) {
	path := s.path
	if path == "" {
		path = batchLedgerPath()
	}
	if path == "" {
		return "", errors.New("batch ledger: no home directory")
	}
	return path, nil
}

func (s *batchStore) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// Load reads the ledger. It takes no lock: Update replaces the file in one
// rename, so a reader sees the old or the new one, never a part. A missing
// file is an empty ledger; a file that does not parse is an error.
func (s *batchStore) Load() (batchLedger, error) {
	path, err := s.file()
	if err != nil {
		return batchLedger{}, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		l := batchLedger{Version: batchLedgerVersion, NextID: 1}
		l.fillEmpty()
		return l, nil
	}
	if err != nil {
		return batchLedger{}, err
	}
	return decodeBatchLedger(data)
}

// lock takes the exclusive lock on f, and gives up after lockWait: a stuck
// process that holds it must never hang a launch.
func (s *batchStore) lock(f *os.File) error {
	wait := s.lockWait
	if wait == 0 {
		wait = batchLockWait
	}
	deadline := time.Now().Add(wait)
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			return fmt.Errorf("batch ledger: lock: %w", err)
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("batch ledger: another process held the lock for %v", wait)
		}
		time.Sleep(batchLockRetry)
	}
}

// Update runs fn on a fresh ledger under the exclusive lock and writes the
// result. An error from fn, a bad ledger file, a lock that stays taken, bad
// batch ids, or a ticket left in two open batches writes nothing.
//
// Never call Update from inside fn: the second lock waits for the first one
// and fails. Keep fn short and off tmux and the network; every other writer
// waits for it.
func (s *batchStore) Update(fn func(*batchLedger) error) error {
	path, err := s.file()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	// The lock is on its own file, because the rename below replaces the
	// ledger: a lock on that would be on a file nobody opens any more. The
	// lock file is never removed, for the same reason.
	f, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := s.lock(f); err != nil {
		return err
	}
	defer func() { _ = unix.Flock(int(f.Fd()), unix.LOCK_UN) }()

	// Two reads, because fn changes slices in place: old stays as it was.
	old, err := s.Load()
	if err != nil {
		return err
	}
	l, err := s.Load()
	if err != nil {
		return err
	}
	if err := fn(&l); err != nil {
		return err
	}
	if err := errors.Join(l.checkIDs(), l.checkOneOpenBatch()); err != nil {
		return err
	}
	l.fillEmpty()
	l.touchAndPrune(old, s.clock().UTC())
	data, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(data, '\n'), 0o600)
}

// touchAndPrune stamps every batch that differs from old, then drops the done
// batches nobody touched for batchDoneKeep.
func (l *batchLedger) touchAndPrune(old batchLedger, now time.Time) {
	before := make(map[string]ticketBatch, len(old.Batches))
	for _, b := range old.Batches {
		before[b.ID] = b
	}
	kept := []ticketBatch{}
	for _, b := range l.Batches {
		if was, ok := before[b.ID]; !ok || !reflect.DeepEqual(was, b) {
			b.UpdatedAt = now
		}
		if b.Stage == batchDone && now.Sub(b.UpdatedAt) > batchDoneKeep {
			continue
		}
		kept = append(kept, b)
	}
	l.Batches = kept
}

type batchConfig struct {
	Filing        bool   `json:"filing"`
	Routing       bool   `json:"routing"`
	Dir           string `json:"dir"`           // default ~/Developer/trecs-brain
	Model         string `json:"model"`         // default "opus"
	Effort        string `json:"effort"`        // default "medium"
	SettleSeconds int    `json:"settleSeconds"` // default 30, allowed 5..600
}

func defaultBatchConfig() batchConfig {
	return batchConfig{Dir: "~/Developer/trecs-brain", Model: "opus", Effort: "medium", SettleSeconds: 30}
}

// parseBatchConfig reads the config over the defaults, as strictly as
// parseClickupConfig: an unknown key or a value out of range is an error.
// Model and effort become arguments of the claude command.
func parseBatchConfig(data []byte) (batchConfig, error) {
	c := defaultBatchConfig()
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return batchConfig{}, batchJSONError("batch config", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return batchConfig{}, errors.New("batch config: trailing data after the JSON object")
	}
	c.Dir = expandTilde(c.Dir)
	if !filepath.IsAbs(c.Dir) || filepath.Clean(c.Dir) != c.Dir {
		return batchConfig{}, errors.New("batch config: dir must be an absolute, clean path")
	}
	if !clarifyModelOK(c.Model) {
		return batchConfig{}, errors.New("batch config: model must be a plain model name")
	}
	if !batchEffortOK(c.Effort) {
		return batchConfig{}, errors.New("batch config: effort must be low, medium, high, xhigh or max")
	}
	if c.SettleSeconds < 5 || c.SettleSeconds > 600 {
		return batchConfig{}, errors.New("batch config: settleSeconds must be 5..600")
	}
	return c, nil
}

func batchEffortOK(effort string) bool {
	return slices.Contains([]string{"low", "medium", "high", "xhigh", "max"}, effort)
}

// loadBatchConfig reads the config file. No file is the defaults, with both
// switches off; an error comes with a zero config, so everything is off too.
func loadBatchConfig() (batchConfig, error) {
	data, err := os.ReadFile(batchConfigPath())
	if errors.Is(err, os.ErrNotExist) {
		data = []byte("{}")
	} else if err != nil {
		return batchConfig{}, fmt.Errorf("batch config: %w", err)
	}
	return parseBatchConfig(data)
}

// batchSnapshot is the newest good answer of the backlog poll.
type batchSnapshot struct {
	At      time.Time       `json:"at"`
	Tickets []clickupTicket `json:"tickets"`
}

// loadBatchSnapshot reads the snapshot. A missing file is a zero value.
func loadBatchSnapshot() (batchSnapshot, error) {
	data, err := os.ReadFile(batchSnapshotPath())
	if errors.Is(err, os.ErrNotExist) {
		return batchSnapshot{}, nil
	}
	if err != nil {
		return batchSnapshot{}, fmt.Errorf("batch snapshot: %w", err)
	}
	var s batchSnapshot
	if err := json.Unmarshal(data, &s); err != nil {
		return batchSnapshot{}, batchJSONError("batch snapshot", err)
	}
	return s, nil
}

// ticket makes the ledger's entry for a ticket. One that the snapshot does not
// hold gets its id only. Its text is scrubbed here, before the ledger has it.
func (s batchSnapshot) ticket(ticketID, filedBy string, now time.Time) batchTicket {
	t := batchTicket{ID: ticketID, FiledBy: filedBy, FiledAt: now}
	for _, c := range s.Tickets {
		if !strings.EqualFold(c.CustomID, ticketID) {
			continue
		}
		t.TaskID, t.Title, t.Tags, t.Creator = c.ID, c.Name, c.Tags, c.Creator
		if p := clickupPriority(c.Priority); p != "none" {
			t.Priority = p
		}
		if i := slices.IndexFunc(c.Tags, clickupCxRe.MatchString); i >= 0 {
			t.Cx = c.Tags[i]
		}
		break
	}
	return t.clean()
}

// batchPolicy is what the batches use of FLEET's policy file. FLEET owns the
// file, so other keys are fine.
type batchPolicy struct {
	PausedCreators []string       `json:"pausedCreators"`
	ExcludedLists  map[string]any `json:"excludedLists"` // by ClickUp list id; the value is its name
}

// loadBatchPolicy reads the policy. A missing file is a zero value.
func loadBatchPolicy() (batchPolicy, error) {
	data, err := os.ReadFile(batchPolicyPath())
	if errors.Is(err, os.ErrNotExist) {
		return batchPolicy{}, nil
	}
	if err != nil {
		return batchPolicy{}, fmt.Errorf("fleet policy: %w", err)
	}
	var p batchPolicy
	if err := json.Unmarshal(data, &p); err != nil {
		return batchPolicy{}, batchJSONError("fleet policy", err)
	}
	return p, nil
}

// batchEligibility says which tickets may start without being named.
type batchEligibility struct {
	backlog map[string]clickupTicket // by DR id; nil = no fresh snapshot
	at      time.Time                // of the snapshot
	paused  []string
}

func newBatchEligibility(snap batchSnapshot, policy batchPolicy, now time.Time) batchEligibility {
	e := batchEligibility{paused: policy.PausedCreators, at: snap.At}
	if now.Sub(snap.At) > batchSnapshotFresh {
		return e
	}
	e.backlog = make(map[string]clickupTicket, len(snap.Tickets))
	for _, t := range snap.Tickets {
		e.backlog[strings.ToUpper(t.CustomID)] = t
	}
	return e
}

// allows: the ticket is in the backlog, not parked, not blocked, and not by a
// paused creator. Without a fresh snapshot, and for a ticket that was filed
// after it was taken, only the stored tags and creator can tell.
func (e batchEligibility) allows(t batchTicket) bool {
	tags, creator := t.Tags, t.Creator
	if e.backlog != nil {
		c, ok := e.backlog[t.ID]
		switch {
		case ok:
			tags, creator = c.Tags, c.Creator
		case !t.FiledAt.After(e.at):
			return false
		}
	}
	if creator != "" && slices.ContainsFunc(e.paused, func(p string) bool { return strings.EqualFold(p, creator) }) {
		return false
	}
	return !slices.ContainsFunc(tags, func(tag string) bool {
		return strings.EqualFold(tag, "parked") || strings.EqualFold(tag, "blocked")
	})
}

// The four paths; "" with no home directory. Seams: TestMain makes them
// refuse the developer's real files.
var (
	batchLedgerPath   = batchLedgerPathDefault
	batchConfigPath   = batchConfigPathDefault
	batchSnapshotPath = batchSnapshotPathDefault
	batchPolicyPath   = batchPolicyPathDefault
)

func batchLedgerPathDefault() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude", "fleet", "batches.json")
}

func batchConfigPathDefault() string {
	if dir := ConfigDir(); dir != "" {
		return filepath.Join(dir, "ticket-batches.json")
	}
	return ""
}

func batchSnapshotPathDefault() string {
	if dir := claudeSessionsStateDir(); dir != "" {
		return filepath.Join(dir, "batch-backlog.json")
	}
	return ""
}

func batchPolicyPathDefault() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude", "fleet", "policy.json")
}
