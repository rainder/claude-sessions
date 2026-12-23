package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
)

// Which tickets should be filed into a batch, and what they say. The webhook
// reader (`clickup-tui` webhook/) touches an empty file per ticket that was
// assigned to Andy. The backlog poll finds the tickets that no event brought.
// Each ticket is read from ClickUp once: its text is saved, and what can change
// later comes from the backlog snapshot.
//
// The errors of this file hold no path and no ClickUp id: they can be logged.

const (
	batchGroupWait    = 3 * time.Minute     // a young trigger file holds the others this long
	batchBackupWait   = 2 * time.Minute     // an event has this long to come before the poll's ticket counts
	batchReadRetry    = 15 * time.Minute    // a ticket whose read failed waits this long
	batchTextKeep     = 30 * 24 * time.Hour // then a saved text is removed
	clickupEventsLive = 180 * time.Second   // the reader's heartbeat is younger

	batchBacklogStatus = "backlog"
)

// Seams like the paths in ticket_batches.go; "" with no home directory.
var (
	batchEventsPath = batchEventsPathDefault // the webhook reader's directory
	batchTextPath   = batchTextPathDefault   // the saved ticket texts
)

func batchEventsPathDefault() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".cache", "clickup-events")
}

func batchTextPathDefault() string {
	if dir := claudeSessionsStateDir(); dir != "" {
		return filepath.Join(dir, "batch-text")
	}
	return ""
}

var (
	// batchTaskIDRe is a ClickUp task id. It names files and is an argument of
	// cu, so nothing else ever does.
	batchTaskIDRe = regexp.MustCompile(`^[A-Za-z0-9]{1,32}$`)
	// batchListIDRe finds the id in `<name> (<id>)`. The name can hold
	// parentheses too, so only the last ones count.
	batchListIDRe = regexp.MustCompile(`\(([0-9]+)\)$`)

	errBatchTaskID    = errors.New("not a ClickUp task id")
	errBatchReadLater = errors.New("ClickUp is rate limited or not reachable") // stop reading until the next tick
)

// batchFiler is what the server remembers between two looks for tickets.
type batchFiler struct {
	mu        sync.Mutex
	firstSeen map[string]time.Time // task id -> since when the snapshot has it
	failedAt  map[string]time.Time // task id -> its last failed read
}

// batchFetched is a ticket as it was read. Ticket is scrubbed for the ledger.
// The rest is text that anybody in ClickUp can write.
type batchFetched struct {
	Ticket     clickupTicket
	Status     string    // lower case
	List       string    // name (id), "" from an older cu
	Text       string    // the whole cu fetch output, attachments cut
	TriggerMod time.Time // of the trigger file before the read, zero without one
}

// pathless is err without the path, which can hold a task id.
func pathless(what string, err error) error {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return fmt.Errorf("%s: %w", what, errno)
	}
	return errors.New(what)
}

// saveBatchSnapshot stores the answer of a good backlog poll. at is when the
// poll began: the answer can be that old.
func saveBatchSnapshot(at time.Time, tickets []clickupTicket) error {
	path := batchSnapshotPath()
	if path == "" {
		return errors.New("no home directory")
	}
	data, err := json.Marshal(batchSnapshot{At: at.UTC(), Tickets: notNil(tickets)})
	if err != nil {
		return errors.New("cannot be encoded")
	}
	if err := writeFileAtomic(path, append(data, '\n'), 0o600); err != nil {
		return pathless("cannot be written", err)
	}
	return nil
}

// batchTrigger is one trigger file. The reader deletes them after 24 hours and
// can touch one at any time.
type batchTrigger struct {
	taskID string
	mod    time.Time
}

// batchTriggerDir is the directory of the trigger files, "" when there is none.
// A symlink in its place is not followed.
func batchTriggerDir() string {
	events := batchEventsPath()
	if events == "" {
		return ""
	}
	dir := filepath.Join(events, "assigned")
	if st, err := os.Lstat(dir); err != nil || !st.IsDir() {
		return ""
	}
	return dir
}

// batchTriggers lists the trigger files, the oldest first.
func batchTriggers() ([]batchTrigger, error) {
	dir := batchTriggerDir()
	if dir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var out []batchTrigger
	for _, e := range entries {
		if !batchTaskIDRe.MatchString(e.Name()) {
			continue
		}
		// An error is a file that is gone again.
		if st, err := e.Info(); err == nil && st.Mode().IsRegular() {
			out = append(out, batchTrigger{e.Name(), st.ModTime()})
		}
	}
	slices.SortStableFunc(out, func(a, b batchTrigger) int { return a.mod.Compare(b.mod) })
	return out, nil
}

// findBatchTrigger returns the ticket's trigger file and its mtime, "" and zero
// without one.
func findBatchTrigger(taskID string) (path string, mod time.Time) {
	dir := batchTriggerDir()
	if dir == "" || !batchTaskIDRe.MatchString(taskID) {
		return "", time.Time{}
	}
	path = filepath.Join(dir, taskID)
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() {
		return "", time.Time{}
	}
	return path, st.ModTime()
}

// removeBatchTrigger deletes the trigger file of a ticket that was filed or
// skipped. One that was touched after mod stays: that is a new event.
func removeBatchTrigger(taskID string, mod time.Time) error {
	if !batchTaskIDRe.MatchString(taskID) {
		return errBatchTaskID
	}
	path, now := findBatchTrigger(taskID)
	if path == "" || !now.Equal(mod) {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return pathless("trigger file cannot be removed", err)
	}
	return nil
}

// batchCandidates returns the ClickUp ids of the tickets to read and file now,
// at most once each, those with a trigger file first. It asks ClickUp nothing.
// The trigger file of a ticket that is filed already is deleted here: the queue
// can deliver an event twice.
func (s *server) batchCandidates(now time.Time) []string {
	d := &s.batches
	cfg, err := d.loadConfig()
	if err != nil {
		d.logErr("config cannot be read", err)
	}
	if err != nil || !cfg.Filing {
		return nil
	}
	// Before the ledger: a file touched after this list was made is kept.
	triggers, err := batchTriggers()
	if err != nil {
		d.logErr("trigger files cannot be listed", err)
	}
	l, ok := d.loadLedger()
	if !ok {
		return nil
	}
	policy, err := loadBatchPolicy()
	if err != nil {
		d.logErr("fleet policy cannot be read", err)
		return nil // it says what must not be filed
	}
	snap, snapErr := loadBatchSnapshot()
	if snapErr != nil {
		d.logErr("backlog snapshot cannot be read", snapErr) // the trigger files still count
	}

	filed := l.filedTickets(snap)
	hasTrigger := map[string]bool{}
	var open []batchTrigger
	for _, t := range triggers {
		hasTrigger[t.taskID] = true
		if !filed[t.taskID] {
			open = append(open, t)
		} else if err := removeBatchTrigger(t.taskID, t.mod); err != nil {
			d.logErr("trigger file cannot be removed", err)
		}
	}

	f := &d.filer
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := settledTriggers(open, time.Duration(cfg.SettleSeconds)*time.Second, now)
	if snapErr == nil {
		for _, c := range f.waited(snap, now) {
			if !filed[c.ID] && !hasTrigger[c.ID] && fileFromBacklog(c, snap, policy) {
				ids = append(ids, c.ID)
			}
		}
	}
	return slices.DeleteFunc(ids, func(id string) bool {
		at, failed := f.failedAt[id]
		return failed && now.Sub(at) < batchReadRetry
	})
}

// filedTickets holds the ClickUp ids of the tickets in open batches. A ticket
// can be in the ledger without one; the snapshot may know it.
func (l *batchLedger) filedTickets(snap batchSnapshot) map[string]bool {
	filed, byID := map[string]bool{}, map[string]bool{}
	for _, b := range l.Batches {
		if b.Stage == batchDone {
			continue
		}
		for _, t := range b.Tickets {
			filed[t.TaskID], byID[t.ID] = true, true
		}
	}
	for _, c := range snap.Tickets {
		if byID[strings.ToUpper(c.CustomID)] {
			filed[c.ID] = true
		}
	}
	return filed
}

// settledTriggers returns all tickets or none: tickets that are made together
// belong in one run. A new ticket is still edited in its first seconds, so a
// young file holds the whole group, but not for longer than batchGroupWait.
// triggers is sorted, the oldest first.
func settledTriggers(triggers []batchTrigger, settle time.Duration, now time.Time) []string {
	if len(triggers) == 0 {
		return nil
	}
	oldest, youngest := now.Sub(triggers[0].mod), now.Sub(triggers[len(triggers)-1].mod)
	if youngest < settle && oldest < max(settle, batchGroupWait) {
		return nil
	}
	ids := make([]string, len(triggers))
	for i, t := range triggers {
		ids[i] = t.taskID
	}
	return ids
}

// waited returns the tickets that the snapshot has had for batchBackupWait. It
// forgets a ticket that left the snapshot.
func (f *batchFiler) waited(snap batchSnapshot, now time.Time) []clickupTicket {
	seen := make(map[string]time.Time, len(snap.Tickets))
	var out []clickupTicket
	for _, c := range snap.Tickets {
		if _, twice := seen[c.ID]; twice || !batchTaskIDRe.MatchString(c.ID) {
			continue
		}
		at, known := f.firstSeen[c.ID]
		if !known {
			at = now
		}
		seen[c.ID] = at
		if now.Sub(at) >= batchBackupWait {
			out = append(out, c)
		}
	}
	f.firstSeen = seen
	return out
}

// fileFromBacklog: nothing that is known without ClickUp speaks against filing
// a ticket of the snapshot. Its list is only in a saved text.
func fileFromBacklog(c clickupTicket, snap batchSnapshot, policy batchPolicy) bool {
	if policy.skipReason(batchFetched{Ticket: scrubTicket(c), Status: batchBacklogStatus}) != "" {
		return false
	}
	saved, ok := savedBatchText(c.ID, snap)
	return !ok || policy.skipReason(saved) == ""
}

// batchRead returns the ticket: from its saved text, else from ClickUp. Never
// call it while holding the clickup loop's lock. On errBatchReadLater, read no
// other ticket until the next tick.
func (s *server) batchRead(taskID string) (batchFetched, error) {
	if !batchTaskIDRe.MatchString(taskID) {
		return batchFetched{}, errBatchTaskID
	}
	_, mod := findBatchTrigger(taskID) // before the read: see removeBatchTrigger
	snap, _ := loadBatchSnapshot()     // batchCandidates logs why it cannot be read
	if f, ok := savedBatchText(taskID, snap); ok {
		f.TriggerMod = mod
		return f, nil
	}

	f, err := s.fetchBatchTicket(taskID)
	d := &s.batches
	d.filer.mu.Lock()
	defer d.filer.mu.Unlock()
	delete(d.filer.failedAt, taskID)
	if err != nil {
		if !errors.Is(err, errBatchReadLater) {
			d.filer.fail(taskID, d.store.clock())
		}
		return batchFetched{}, err
	}
	f.TriggerMod = mod
	dropOldBatchTexts(d.store.clock())
	return f, nil
}

// fail notes a failed read, and forgets those that no longer count.
func (f *batchFiler) fail(taskID string, now time.Time) {
	if f.failedAt == nil {
		f.failedAt = map[string]time.Time{}
	}
	for id, at := range f.failedAt {
		if now.Sub(at) >= batchReadRetry {
			delete(f.failedAt, id)
		}
	}
	f.failedAt[taskID] = now
}

// fetchBatchTicket is the one ClickUp call of a ticket. An answer that cannot
// be saved is an error, else the next tick would ask again.
func (s *server) fetchBatchTicket(taskID string) (batchFetched, error) {
	s.clickup.mu.Lock()
	cfg := s.clickup.reloadConfigLocked()
	s.clickup.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), clickupCuTimeout)
	defer cancel()
	out, err := s.fetchTicketStatusOutput(ctx, cfg, taskID)
	if err != nil {
		code := clickupFailCode(err)
		if code == "exit 3" { // cu: rate limited, or a passing network error
			return batchFetched{}, errBatchReadLater
		}
		return batchFetched{}, fmt.Errorf("ticket cannot be read: %s", code)
	}
	text := cutAttachments(plainText(out))
	f, ok := parseBatchText(taskID, text)
	if !ok {
		return batchFetched{}, fmt.Errorf("ticket cannot be read: %w", errClickupBadOutput)
	}
	path := batchTextFile(taskID)
	if path == "" {
		return batchFetched{}, errors.New("ticket text cannot be saved: no home directory")
	}
	if err := writeFileAtomic(path, []byte(text), 0o600); err != nil {
		return batchFetched{}, pathless("ticket text cannot be saved", err)
	}
	return f, nil
}

// batchTextFile is the saved text of a ticket, "" for a bad id.
func batchTextFile(taskID string) string {
	dir := batchTextPath()
	if dir == "" || !batchTaskIDRe.MatchString(taskID) {
		return ""
	}
	return filepath.Join(dir, taskID+".txt")
}

// savedBatchText returns the ticket from its saved text. A newer snapshot knows
// better whether it is in the backlog, and its tags and priority.
func savedBatchText(taskID string, snap batchSnapshot) (batchFetched, bool) {
	path := batchTextFile(taskID)
	st, err := os.Stat(path)
	if err != nil {
		return batchFetched{}, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return batchFetched{}, false
	}
	f, ok := parseBatchText(taskID, string(data))
	if !ok || !snap.At.After(st.ModTime()) {
		return f, ok
	}
	i := slices.IndexFunc(snap.Tickets, func(c clickupTicket) bool { return c.ID == taskID })
	if i < 0 {
		f.Status = "not in the backlog"
		return f, true
	}
	c := scrubTicket(snap.Tickets[i])
	f.Status, f.Ticket.Tags, f.Ticket.Priority = batchBacklogStatus, c.Tags, c.Priority
	return f, true
}

// dropOldBatchTexts removes the texts that were saved long ago.
func dropOldBatchTexts(now time.Time) {
	entries, _ := os.ReadDir(batchTextPath())
	for _, e := range entries {
		id, isText := strings.CutSuffix(e.Name(), ".txt")
		if st, err := e.Info(); isText && err == nil && now.Sub(st.ModTime()) > batchTextKeep {
			if path := batchTextFile(id); path != "" {
				_ = os.Remove(path)
			}
		}
	}
}

// plainText is valid UTF-8 without control characters but newline and tab. Each
// becomes a space, so none can make an empty line.
func plainText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "\uFFFD"))
}

// cutAttachments drops the attachment section of `cu fetch`: names and links
// that the filing run cannot open. The section comes before the description; an
// "Attachments" line inside the description stays.
func cutAttachments(text string) string {
	description := strings.Index(text, "\n\nDescription\n")
	attachments := strings.Index(text, "\n\nAttachments\n")
	if attachments < 0 || description < attachments {
		return text
	}
	return text[:attachments] + text[description:]
}

// parseBatchText reads the output of `cu fetch`: "<id>  <title>", then one
// "Key: value" line per field up to the first empty line. All below that is a
// description, where anybody can write lines that look like fields. Lines end
// at "\n" only, as cu writes them. ok is false when it is not a whole answer.
func parseBatchText(taskID, text string) (f batchFetched, ok bool) {
	header, rest, _ := strings.Cut(text, "\n\n")
	if !strings.Contains("\n\n"+rest, "\n\nDescription\n") {
		return batchFetched{}, false // cu always prints one
	}
	lines := strings.Split(header, "\n")
	id, title, _ := strings.Cut(lines[0], "  ")
	fields := map[string]string{}
	for _, line := range lines[1:] {
		key, value, _ := strings.Cut(line, ":")
		if _, twice := fields[key]; !twice {
			fields[key] = strings.TrimSpace(value)
		}
	}
	if fields["Status"] == "" {
		return batchFetched{}, false
	}
	t := clickupTicket{
		ID:       taskID,
		Name:     title,
		Priority: strings.ToLower(fields["Priority"]),
		Tags:     strings.Split(fields["Tags"], ", "),
		Creator:  fields["Creator"],
	}
	if id != taskID { // cu prints the task id for a ticket without a custom one
		t.CustomID = id
	}
	return batchFetched{
		Ticket: scrubTicket(t),
		Status: strings.ToLower(fields["Status"]),
		List:   fields["List"],
		Text:   text,
	}, true
}

// scrubTicket is the ticket with only what the filing uses, scrubbed as
// batchSnapshot.ticket does it.
func scrubTicket(c clickupTicket) clickupTicket {
	clean := batchTicket{Title: c.Name, Tags: c.Tags}.clean()
	t := clickupTicket{ID: c.ID, Name: clean.Title, Tags: clean.Tags, Creator: scrubIfAny(c.Creator, clickupTitle)}
	if id := strings.ToUpper(c.CustomID); clickupCustomIDRe.MatchString(id) {
		t.CustomID = id
	}
	if p := clickupPriority(c.Priority); p != "none" {
		t.Priority = p
	}
	return t
}

// batchSkipReason says why the ticket is not filed, "" = file it.
func batchSkipReason(f batchFetched) string {
	policy, err := loadBatchPolicy()
	if err != nil {
		return "fleet policy cannot be read" // the poll brings the ticket again
	}
	return policy.skipReason(f)
}

func (p batchPolicy) skipReason(f batchFetched) string {
	tagged := func(want ...string) bool {
		return slices.ContainsFunc(f.Ticket.Tags, func(tag string) bool {
			return slices.Contains(want, strings.ToLower(tag))
		})
	}
	switch {
	case f.Status != batchBacklogStatus:
		return "status is not backlog"
	case tagged("parked", "blocked"):
		return "parked or blocked"
	case tagged("follow-up") && f.Ticket.Priority != "urgent":
		return "follow-up below urgent"
	case p.excludes(f.List) || strings.HasPrefix(f.Ticket.Name, "BIP:"):
		return "excluded list"
	case !tagged("brain"):
		return "no brain tag"
	case !batchTicketRe.MatchString(f.Ticket.CustomID):
		return "no DR id" // the ledger and the launch prompt need one
	}
	return ""
}

// excludes: FLEET's policy keeps the tickets of this list out.
func (p batchPolicy) excludes(list string) bool {
	m := batchListIDRe.FindStringSubmatch(list)
	if m == nil {
		return false
	}
	_, ok := p.ExcludedLists[m[1]]
	return ok
}

// clickupEventsAlive: the webhook reader heard from its queue a moment ago, so
// new tickets come as events and the backlog poll can be slower.
func clickupEventsAlive(now time.Time) bool {
	dir := batchEventsPath()
	if dir == "" {
		return false
	}
	st, err := os.Lstat(filepath.Join(dir, "heartbeat"))
	return err == nil && st.Mode().IsRegular() && now.Sub(st.ModTime()) < clickupEventsLive
}
