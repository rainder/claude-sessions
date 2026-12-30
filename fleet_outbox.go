package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// The outbox holds what Andy sent until it is typed. Two ways in:
//
//   - A send with a requestId (the TUI and the page) is always queued: the
//     handler answers at once, without sayMu and without a session list, both
//     of which take many seconds on a loaded host. It may be a chat message, a
//     card answer, an A batch, or a message to another session.
//   - A plain message with no requestId (an older client) that cannot be typed
//     at once: the box held text, a dialog was open, and so on.
//
// A worker (runFleetOutbox) types the items, in order per target, and tries
// again for as long as it takes: nothing expires. An item ends as sent; as
// unconfirmed (typed, and it cannot be told whether it was submitted); or as
// dropped, with its text and a code, when it must not be typed any more: its
// card is gone, changed or already answered, or its session has ended.
//
// The card guards run twice: in the handler, for a quick refusal, and again
// right before typing. Queued items are on disk (0600, text included), so a
// restart loses nothing. The mark "typed" is saved before the first key goes
// out, so no restart can type a text twice.
const (
	fleetOutboxMax      = 200                // queued items; more → outbox_full
	fleetOutboxKeepDone = 10 * time.Minute   // finished items stay visible this long
	fleetOutboxKeepDrop = 7 * 24 * time.Hour // dropped (with their text) and unconfirmed ones
	// How long a finished request id is remembered. A client stops trying an id
	// before that (fleetSpoolGiveUp, the page's SEND_GIVEUP), so a late retry
	// never types a text twice.
	fleetOutboxKeepID    = 7 * 24 * time.Hour
	fleetOutboxEvery     = 2 * time.Second // worker tick
	fleetOutboxSlowAfter = 10              // attempts; then one per fleetOutboxSlow
	fleetOutboxSlow      = 10 * time.Second
	fleetOutboxGoneFor   = 2 * time.Minute // a session missing this long has ended
	fleetOutboxLogEvery  = 10 * time.Minute
)

const (
	fleetOutboxQueued      = "queued"
	fleetOutboxSent        = "sent"
	fleetOutboxUnconfirmed = "unconfirmed"
	fleetOutboxDropped     = "dropped"
)

// fleetRequestIDRe is a client-made request id. It becomes the item's id, so a
// client can post the same send again after a timeout and never double it.
var fleetRequestIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

// fleetOutboxHoldCode reports a fleetTypeInto refusal that holds a plain
// page message instead of refusing it: the session is there, only its box
// is not ready.
func fleetOutboxHoldCode(code string) bool {
	switch code {
	case "input_busy", "dialog", "busy", "pane_mode":
		return true
	}
	return false
}

// fleetQueuedAnswer is one card answer of an item. Label is the answer's
// label when it was queued, for the card's queued line.
type fleetQueuedAnswer struct {
	Text       string `json:"text"`
	CardID     string `json:"cardId"`
	CardHash   string `json:"cardHash,omitempty"`
	OptionKey  string `json:"optionKey,omitempty"`
	Label      string `json:"label,omitempty"`
	Correction bool   `json:"correction,omitempty"`
	Other      bool   `json:"other,omitempty"`
}

func (a fleetQueuedAnswer) sayBody() fleetSayBody {
	return fleetSayBody{Text: a.Text, CardID: a.CardID, CardHash: a.CardHash, OptionKey: a.OptionKey,
		Correction: a.Correction, Other: a.Other}
}

type fleetOutboxItem struct {
	ID       string              `json:"id"`
	Text     string              `json:"text,omitempty"`    // what is typed; card answers join as lines
	Answers  []fleetQueuedAnswer `json:"answers,omitempty"` // card answers; none for a chat message
	Target   string              `json:"target,omitempty"`  // tmux session; "" is FLEET
	SID      string              `json:"sid,omitempty"`     // the session id Target is pinned to
	Desk     string              `json:"desk,omitempty"`
	QueuedAt time.Time           `json:"queuedAt"`
	Attempts int                 `json:"attempts,omitempty"`
	Code     string              `json:"code,omitempty"` // the last refusal
	Status   string              `json:"status"`
	DoneAt   time.Time           `json:"doneAt,omitzero"`
	// Direct: a client with a requestId sent it. Enter then goes into a busy
	// grok turn too, as for any page send. False: held by the old path.
	Direct bool `json:"direct,omitempty"`
	// Cookie: it came from a page login, so a login revoke drops it.
	Cookie bool `json:"cookie,omitempty"`
	// Typed: its keys went out (or were about to when the server stopped). It
	// is never typed again; only Enter may still be pressed on it.
	Typed bool `json:"typed,omitempty"`
	// TypedSID is the session it was typed into.
	TypedSID string    `json:"typedSid,omitempty"`
	TypedAt  time.Time `json:"typedAt,omitzero"`

	// Revoked: a login revoke ran while the worker had it; if that attempt
	// does not submit it, it is dropped. Saved, so a restart drops it too.
	Revoked   bool      `json:"revoked,omitempty"`
	RevokedAt time.Time `json:"revokedAt,omitzero"`

	inflight  bool      // the worker has it now
	nextAt    time.Time // no attempt before this
	goneSince time.Time // its session is missing since
	// seen: this process saw the typed text in the box and pressed Enter on it.
	seen bool
}

// fleetOutboxView is one item in /fleet/state's outbox. Text only on a
// dropped item: a client that lost its own copy can still show it.
type fleetOutboxView struct {
	ID       string   `json:"id"`
	Status   string   `json:"status"`
	Code     string   `json:"code,omitempty"`
	QueuedAt string   `json:"queuedAt"`
	DoneAt   string   `json:"doneAt,omitempty"`
	Attempts int      `json:"attempts"`
	Cards    []string `json:"cards,omitempty"`
	Target   string   `json:"target,omitempty"`
	SID      string   `json:"sid,omitempty"`
	Text     string   `json:"text,omitempty"`
}

// fleetOutbox: mu guards everything below it. Lock order: sayMu, then mu;
// /fleet/state and a queueing handler take mu only.
type fleetOutbox struct {
	path string // "" → memory only; cmdServer sets it before load

	mu    sync.Mutex
	items []*fleetOutboxItem // oldest first
	wake  chan struct{}
	logAt map[string]time.Time // refusal code → last say-log entry (worker only)
}

type fleetOutboxFile struct {
	Items []*fleetOutboxItem `json:"items"`
}

func fleetOutboxPathDefault() string {
	if dir := claudeSessionsStateDir(); dir != "" {
		return filepath.Join(dir, "fleet-outbox.json")
	}
	return ""
}

// load reads the saved items; cmdServer calls it before it serves. A file that
// does not parse is moved aside, never overwritten: it can hold Andy's words.
func (o *fleetOutbox) load() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.path == "" {
		return
	}
	data, err := os.ReadFile(o.path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var f fleetOutboxFile
	if err == nil {
		err = json.Unmarshal(data, &f)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "fleet outbox: cannot read the saved queue; it is kept as fleet-outbox.json.bad")
		_ = os.Rename(o.path, o.path+".bad")
		return
	}
	for _, it := range f.Items {
		if it != nil && it.ID != "" && it.Status != "" {
			o.dropIfRevokedLocked(it)
			o.items = append(o.items, it)
		}
	}
}

func (o *fleetOutbox) saveLocked() error {
	if o.path == "" {
		return nil
	}
	data, err := json.Marshal(fleetOutboxFile{Items: o.items})
	if err == nil {
		err = os.MkdirAll(filepath.Dir(o.path), 0o700)
	}
	if err == nil {
		err = writeFileAtomic(o.path, append(data, '\n'), 0o600)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "fleet outbox: cannot save the queue: %v\n", err)
	}
	return err
}

func (o *fleetOutbox) wakeChan() chan struct{} {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.wake == nil {
		o.wake = make(chan struct{}, 1)
	}
	return o.wake
}

// pruneLocked forgets a finished item once neither its status nor its id is
// needed any more. A queued one stays for as long as it takes.
func (o *fleetOutbox) pruneLocked(now time.Time) {
	keep := o.items[:0]
	for _, it := range o.items {
		if it.Status != fleetOutboxQueued && now.Sub(it.DoneAt) > fleetOutboxKeepID &&
			(it.Status != fleetOutboxDropped || now.Sub(it.DoneAt) > fleetOutboxKeepDrop) {
			continue
		}
		keep = append(keep, it)
	}
	for i := len(keep); i < len(o.items); i++ {
		o.items[i] = nil
	}
	o.items = keep
}

func (o *fleetOutbox) findLocked(id string) *fleetOutboxItem {
	for _, it := range o.items {
		if it.ID == id {
			return it
		}
	}
	return nil
}

func (o *fleetOutbox) has(id string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.findLocked(id) != nil
}

// queuedCount is how many items wait for FLEET itself.
func (o *fleetOutbox) queuedCount(now time.Time) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	for _, it := range o.items {
		if it.Status == fleetOutboxQueued && it.Target == "" {
			n++
		}
	}
	return n
}

// hasQueued reports a chat message to FLEET queued with this exact text.
func (o *fleetOutbox) hasQueued(text string, now time.Time) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, it := range o.items {
		if it.Status == fleetOutboxQueued && it.Target == "" && len(it.Answers) == 0 && it.Text == text {
			return true
		}
	}
	return false
}

func (o *fleetOutbox) hasCardLocked(cardID string) bool {
	for _, it := range o.items {
		if it.Status != fleetOutboxQueued {
			continue
		}
		for _, a := range it.Answers {
			if a.CardID == cardID {
				return true
			}
		}
	}
	return false
}

// hasCard reports an answer to the card that still waits to be typed.
func (o *fleetOutbox) hasCard(cardID string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.hasCardLocked(cardID)
}

// add queues it and returns "" or the refusal code. An id that is known
// already is this very send posted again: accepted, and nothing is added.
func (o *fleetOutbox) add(it *fleetOutboxItem, now time.Time) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.pruneLocked(now)
	if o.findLocked(it.ID) != nil {
		return ""
	}
	n := 0
	for _, old := range o.items {
		if old.Status == fleetOutboxQueued {
			n++
		}
		if it.Direct && old.Status == fleetOutboxQueued && old.Target == it.Target && old.Text == it.Text &&
			now.Sub(old.QueuedAt) < fleetSayDoubleTap && slices.Equal(old.cardIDs(), it.cardIDs()) {
			return "double_tap"
		}
	}
	if n >= fleetOutboxMax {
		return "outbox_full"
	}
	for _, a := range it.Answers {
		if !a.Correction && !a.Other && o.hasCardLocked(a.CardID) {
			return "already_answered"
		}
	}
	it.QueuedAt, it.Status = now, fleetOutboxQueued
	o.items = append(o.items, it)
	if o.saveLocked() != nil {
		// The client keeps the text and tries again.
		o.items = o.items[:len(o.items)-1]
		return "save_failed"
	}
	if o.wake != nil {
		select {
		case o.wake <- struct{}{}:
		default:
		}
	}
	return ""
}

// enqueue adds a plain message of the old path behind the queued items. ""
// when the outbox is full.
func (o *fleetOutbox) enqueue(text, code string, tried bool, now time.Time) string {
	it := &fleetOutboxItem{ID: newFleetOutboxID(), Text: text, Code: code, Cookie: true}
	if tried {
		it.Attempts = 1
	}
	if o.add(it, now) != "" {
		return ""
	}
	return it.ID
}

// targets lists the targets with a queued item, in queue order. The items of
// one target go out in order; one stuck target never holds up another.
func (o *fleetOutbox) targets() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []string
	seen := map[string]bool{}
	for _, it := range o.items {
		if it.Status == fleetOutboxQueued && !seen[it.Target] {
			seen[it.Target] = true
			out = append(out, it.Target)
		}
	}
	return out
}

// next returns a copy of target's oldest queued item and marks it in flight
// until retry, finish or release. false when there is none or it is not due.
func (o *fleetOutbox) next(target string, now time.Time) (fleetOutboxItem, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, it := range o.items {
		if it.Status != fleetOutboxQueued || it.Target != target {
			continue
		}
		if now.Before(it.nextAt) {
			return fleetOutboxItem{}, false
		}
		it.inflight = true
		c := *it
		c.Answers = append([]fleetQueuedAnswer(nil), it.Answers...)
		return c, true
	}
	return fleetOutboxItem{}, false
}

// head is next for FLEET, as id and text.
func (o *fleetOutbox) head(now time.Time) (id, text string, ok bool) {
	it, ok := o.next("", now)
	return it.ID, it.Text, ok
}

// release clears an item's in-flight mark (a tick that panicked).
func (o *fleetOutbox) release(id string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if it := o.findLocked(id); it != nil && it.inflight {
		it.inflight = false
		o.dropIfRevokedLocked(it)
	}
}

// retry records a failed attempt that keeps the item queued.
func (o *fleetOutbox) retry(id, code string, now time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	it := o.findLocked(id)
	if it == nil || it.Status != fleetOutboxQueued {
		return
	}
	it.Attempts++
	it.Code = code
	it.inflight = false
	it.goneSince = time.Time{}
	if it.Attempts >= fleetOutboxSlowAfter {
		it.nextAt = now.Add(fleetOutboxSlow)
	}
	o.dropIfRevokedLocked(it)
}

// gone is retry for a session that cannot take the item (ended, replaced, off
// the list). true once that lasted fleetOutboxGoneFor and the item must end: a
// listing can miss a live session for a moment.
func (o *fleetOutbox) gone(id, code string, now time.Time) bool {
	o.mu.Lock()
	since := now
	if it := o.findLocked(id); it != nil && !it.goneSince.IsZero() {
		since = it.goneSince
	}
	o.mu.Unlock()
	if now.Sub(since) >= fleetOutboxGoneFor {
		return true
	}
	o.retry(id, code, now)
	o.mu.Lock()
	defer o.mu.Unlock()
	if it := o.findLocked(id); it != nil {
		it.goneSince = since
	}
	return false
}

// finish ends an item. Its text stays only on a dropped one.
func (o *fleetOutbox) finish(id, status, code string, at time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if it := o.findLocked(id); it != nil && it.Status == fleetOutboxQueued {
		it.Attempts++
		it.inflight = false
		o.endLocked(it, status, code, at)
	}
	o.saveLocked()
}

func (o *fleetOutbox) endLocked(it *fleetOutboxItem, status, code string, at time.Time) {
	it.Status, it.Code, it.DoneAt = status, code, at
	if status != fleetOutboxDropped || code == "revoked" {
		it.Text = ""
		it.Answers = slices.Clone(it.Answers) // the worker's copy still reads them
		for i := range it.Answers {
			it.Answers[i].Text = ""
		}
	}
}

// keepAnswers sets the answers and the text the worker is about to type. Each
// refused answer becomes a dropped item of its own, so its text is not lost.
func (o *fleetOutbox) keepAnswers(id, text string, kept, refused []fleetQueuedAnswer, codes []string, at time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	it := o.findLocked(id)
	if it == nil {
		return
	}
	it.Answers, it.Text = kept, text
	for i, a := range refused {
		o.items = append(o.items, &fleetOutboxItem{ID: newFleetOutboxID(), Text: a.Text, Answers: []fleetQueuedAnswer{a},
			QueuedAt: it.QueuedAt, Direct: it.Direct, Cookie: it.Cookie, Status: fleetOutboxDropped, Code: codes[i], DoneAt: at})
	}
	o.saveLocked()
}

// setTyped saves that an item's keys are going out, or (false) that tmux took
// none of them.
//
// The code is why the text must not be typed now: its login was revoked, or
// the mark is not on disk, so a restart could type it a second time.
func (o *fleetOutbox) setTyped(id, sid string, typed bool, at time.Time) (code string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	it := o.findLocked(id)
	if it == nil {
		return "gone"
	}
	if typed && it.Revoked {
		return "revoked"
	}
	was, wasSID := it.Typed, it.TypedSID
	it.Typed, it.TypedSID, it.TypedAt = typed, sid, at
	if o.saveLocked() != nil && typed {
		it.Typed, it.TypedSID = was, wasSID
		return "save_failed"
	}
	return ""
}

// dropQueued drops every queued item that came from a page login and is not
// in flight, with code. A login revoke uses it: a message queued by a device
// that was just logged out must not be typed later. An in-flight item is
// flagged instead: if the attempt in progress does not type it, retry or
// release drops it.
func (o *fleetOutbox) dropQueued(code string, at time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, it := range o.items {
		if it.Status != fleetOutboxQueued || !it.Cookie {
			continue
		}
		if it.inflight {
			it.Revoked, it.RevokedAt = true, at
			continue
		}
		o.endLocked(it, fleetOutboxDropped, code, at)
	}
	o.saveLocked()
}

func (o *fleetOutbox) isRevoked(id string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	it := o.findLocked(id)
	return it != nil && it.Status == fleetOutboxDropped && it.Code == "revoked"
}

// dropIfRevokedLocked drops a queued item that a revoke flagged while it was
// in flight. Caller holds o.mu.
func (o *fleetOutbox) dropIfRevokedLocked(it *fleetOutboxItem) {
	if it.Revoked && it.Status == fleetOutboxQueued {
		o.endLocked(it, fleetOutboxDropped, "revoked", it.RevokedAt)
		o.saveLocked()
	}
}

// view is /fleet/state's outbox: every item still shown, oldest first, never
// nil.
func (o *fleetOutbox) view(now time.Time) []fleetOutboxView {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.pruneLocked(now)
	out := make([]fleetOutboxView, 0, len(o.items))
	for _, it := range o.items {
		age := now.Sub(it.DoneAt)
		if it.Status != fleetOutboxQueued && age > fleetOutboxKeepDone && (it.Status == fleetOutboxSent || age > fleetOutboxKeepDrop) {
			continue
		}
		v := fleetOutboxView{ID: it.ID, Status: it.Status, Code: it.Code, Target: it.Target, SID: it.SID,
			QueuedAt: it.QueuedAt.UTC().Format(time.RFC3339), Attempts: it.Attempts}
		if !it.DoneAt.IsZero() {
			v.DoneAt = it.DoneAt.UTC().Format(time.RFC3339)
		}
		for _, a := range it.Answers {
			v.Cards = append(v.Cards, a.CardID)
		}
		if it.Status == fleetOutboxDropped {
			v.Text = it.Text
		}
		out = append(out, v)
	}
	return out
}

// mergeQueued adds the answers that still wait to be typed to answered, the
// store's view, as attempts with status "queued", so every client shows the
// card as answered at once.
func (o *fleetOutbox) mergeQueued(answered map[string]fleetAnswer) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, it := range o.items {
		if it.Status != fleetOutboxQueued {
			continue
		}
		for _, a := range it.Answers {
			e := answered[a.CardID]
			e.Attempts = append(e.Attempts, fleetAttempt{OptionKey: a.OptionKey, Label: a.Label,
				At: it.QueuedAt.UTC().Format(time.RFC3339), Status: fleetAttemptQueued})
			if n := len(e.Attempts); n > fleetAnsweredMaxAttempts {
				e.Attempts = e.Attempts[n-fleetAnsweredMaxAttempts:]
			}
			e.CardHash, e.CardChanged = a.CardHash, false
			answered[a.CardID] = e
		}
	}
}

// logGate lets one say-log entry per refusal code through per
// fleetOutboxLogEvery, so a box that stays busy for an hour does not write
// one entry per tick.
func (o *fleetOutbox) logGate(code string, now time.Time) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if at, ok := o.logAt[code]; ok && now.Sub(at) < fleetOutboxLogEvery {
		return false
	}
	if o.logAt == nil {
		o.logAt = map[string]time.Time{}
	}
	o.logAt[code] = now
	return true
}

func newFleetOutboxID() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand does not fail on supported platforms
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// fleetHold answers a plain page message of the old path that goes to the
// outbox: 200 {ok, held, outboxId}, or outbox_full. code is what held it
// ("queued" when it only waits behind earlier items); tried says a typing
// attempt already ran. Caller holds sayMu.
func (s *server) fleetHold(w http.ResponseWriter, text, code string, tried bool, now time.Time) {
	if code == "queued" {
		code = ""
	}
	id := s.fleet.outbox.enqueue(text, code, tried, now)
	if id == "" {
		writeJSON(w, http.StatusOK, fleetQueueRefusal("outbox_full"))
		return
	}
	writeJSON(w, http.StatusOK, fleetSayResult{OK: true, Held: true, OutboxID: id})
}

func fleetQueueRefusal(code string) fleetSayResult {
	msg := map[string]string{
		"outbox_full":      "Too many queued messages. Wait until FLEET reads them.",
		"double_tap":       "same text is already queued",
		"already_answered": "Already answered.",
		"card_gone":        "The card is no longer open.",
		"card_changed":     "The card changed.",
		"save_failed":      "The server could not save the message.",
		"revoked":          "Unauthorized",
	}[code]
	return fleetSayResult{Code: code, Error: msg}
}

// fleetQueue puts it in the outbox and is the whole answer to a send with a
// requestId. It takes no sayMu and reads no session list.
//
// login is the page login it came with. It is compared with the secret under
// the lock a revoke holds: a revoke is either before this (refused) or after
// it (the item is dropped).
func (s *server) fleetQueue(it *fleetOutboxItem, login string) fleetSayResult {
	it.Direct, it.Cookie = true, login != ""
	if it.Cookie {
		s.fleet.secretMu.Lock()
		defer s.fleet.secretMu.Unlock()
		if subtle.ConstantTimeCompare([]byte(login), []byte(s.fleet.secret)) != 1 {
			return fleetQueueRefusal("revoked")
		}
	}
	if code := s.fleet.outbox.add(it, s.fleetNow()); code != "" {
		return fleetQueueRefusal(code)
	}
	return fleetSayResult{OK: true, Held: true, OutboxID: it.ID}
}

// fleetAnswerCheck runs the card guards on one answer: the refusal code, or ""
// with the card.
func (s *server) fleetAnswerCheck(a fleetQueuedAnswer, cards map[string]fleetDecisionCard) (fleetDecisionCard, string) {
	card, ok := cards[a.CardID]
	if !ok {
		return card, "card_gone"
	}
	if a.CardHash != "" && a.CardHash != card.Hash {
		return card, "card_changed"
	}
	prev, has := s.fleet.answered.get(a.CardID)
	if fleetAnswerRefused(prev, has, card.Hash, a.Correction || a.Other) {
		return card, "already_answered"
	}
	return card, ""
}

// fleetQueueStatus: 401 for a login revoked meanwhile, as for any other request
// with it.
func fleetQueueStatus(res fleetSayResult) int {
	if res.Code == "revoked" {
		return http.StatusUnauthorized
	}
	return http.StatusOK
}

// fleetQueueLogin is the page login a request came with, "" for the bearer.
func fleetQueueLogin(r *http.Request, kind fleetAuthKind) string {
	if kind != fleetAuthCookie {
		return ""
	}
	c, err := r.Cookie(fleetCookieName)
	if err != nil {
		return "none" // not reached: fleetAuth found it
	}
	return c.Value
}

// fleetQueueAnswers queues card answers as one item, and returns one result
// per answer. A refused one stays out. A state.json that cannot be read
// refuses nothing: the worker checks again before it types.
func (s *server) fleetQueueAnswers(id, login string, answers []fleetQueuedAnswer) []fleetSayResult {
	out := make([]fleetSayResult, len(answers))
	accepted := fleetSayResult{OK: true, Held: true, OutboxID: id}
	if s.fleet.outbox.has(id) {
		for i := range out {
			out[i] = accepted
		}
		return out
	}
	state, stateErr := s.loadFleetState()
	cards := fleetDecisionCards(state)
	var kept []fleetQueuedAnswer
	var at []int
	for i, a := range answers {
		card, code := s.fleetAnswerCheck(a, cards)
		if code == "" && !a.Correction && !a.Other && s.fleet.outbox.hasCard(a.CardID) {
			code = "already_answered"
		}
		if code != "" && stateErr == "" {
			out[i] = fleetQueueRefusal(code)
			continue
		}
		if a.CardHash == "" {
			a.CardHash = card.Hash // the question as it is now is the one answered
		}
		a.Label = fleetAttemptFor(card, a.sayBody(), a.Text).Label
		kept, at = append(kept, a), append(at, i)
	}
	if len(kept) == 0 {
		return out
	}
	res := s.fleetQueue(&fleetOutboxItem{ID: id, Text: fleetAnswersText(kept), Answers: kept}, login)
	for _, i := range at {
		out[i] = res
	}
	return out
}

// fleetAnswersText is what several answers are typed as: one per line.
func fleetAnswersText(answers []fleetQueuedAnswer) string {
	lines := make([]string, len(answers))
	for i, a := range answers {
		lines[i] = a.Text
	}
	return strings.Join(lines, "\n")
}

// fleetOutboxTick tries the first due item of every target once. true when one
// ended and more wait, so the caller goes on without the usual pause.
func (s *server) fleetOutboxTick() bool {
	ended := false
	for _, target := range s.fleet.outbox.targets() {
		if s.fleetOutboxSend(target) {
			ended = true
		}
	}
	return ended && len(s.fleet.outbox.targets()) > 0
}

// fleetOutboxSend tries target's oldest item once, under sayMu: the say gap,
// a freshly resolved session, the card guards, then fleetTypeInto. A text that
// was typed before is never typed again: only Enter is pressed on it, by
// fleetTypeInto's leftover checks. true when the item ended.
func (s *server) fleetOutboxSend(target string) bool {
	f := &s.fleet
	f.sayMu.Lock()
	defer f.sayMu.Unlock()
	ob := &f.outbox
	now := s.fleetNow()
	it, ok := ob.next(target, now)
	if !ok {
		return false
	}
	defer func() {
		ob.release(it.ID)
		if ob.isRevoked(it.ID) {
			f.forgetPageLeftoversLocked()
		}
	}()
	if !f.lastSayAt.IsZero() && now.Sub(f.lastSayAt) < fleetSayGap {
		ob.delay(it.ID, f.lastSayAt.Add(fleetSayGap)) // not an attempt
		return false
	}

	gen := f.revokes.Load()
	row, who, code, gone := s.fleetOutboxTarget(it)
	if row == nil {
		switch {
		case !gone:
			ob.retry(it.ID, code, now)
		case !ob.gone(it.ID, code, now):
		case it.Typed:
			return s.fleetOutboxEnd(it, false, code)
		default:
			ob.finish(it.ID, fleetOutboxDropped, code, now)
			return true
		}
		return false
	}
	who.logGate = func(code string) bool { return ob.logGate(target+"\x00"+code, s.fleetNow()) }
	who.refuseBusyGrok = !it.Direct
	who.ownLoop, who.cookie, who.gen = true, it.Cookie, gen
	key := tmuxSessionPart(row.Tmux)

	if it.Typed {
		return s.fleetOutboxSubmit(it, *row, key, who)
	}

	if len(it.Answers) > 0 {
		state, stateErr := s.loadFleetState()
		if stateErr != "" {
			ob.retry(it.ID, "state_unreadable", now)
			return false
		}
		cards := fleetDecisionCards(state)
		var kept, refused []fleetQueuedAnswer
		var codes []string
		for _, a := range it.Answers {
			if _, code := s.fleetAnswerCheck(a, cards); code != "" {
				refused, codes = append(refused, a), append(codes, code)
			} else {
				kept = append(kept, a)
			}
		}
		if len(kept) == 0 {
			ob.finish(it.ID, fleetOutboxDropped, codes[0], now)
			return true
		}
		if len(refused) > 0 {
			it.Answers, it.Text = kept, fleetAnswersText(kept)
			ob.keepAnswers(it.ID, it.Text, kept, refused, codes, now)
		}
		// The tag check folds line breaks: it must see the text as typed.
		if fleetHasEventTag(it.Text) {
			ob.finish(it.ID, fleetOutboxDropped, "reserved_tag", now)
			return true
		}
	}

	who.beforeType = func() string { return ob.setTyped(it.ID, row.SessionID, true, s.fleetNow()) }
	res := s.fleetTypeInto(*row, it.Text, who)
	switch {
	case res.OK:
		return s.fleetOutboxEnd(it, true, "")
	case res.Code == "send_failed":
		// tmux took no Enter, so nothing was submitted. The next attempt types
		// it into an empty box, or finds it there as our leftover.
		ob.setTyped(it.ID, "", false, time.Time{})
	}
	if res.Code == "not_submitted" && f.leftover[key].box != "" {
		ob.markSeen(it.ID)
	}
	ob.retry(it.ID, res.Code, s.fleetNow())
	return false
}

// forgetPageLeftoversLocked makes the server press no Enter any more on texts
// a page login had it type: a revoke ended those logins. They stay in the box
// as a stranger's text would. Caller holds sayMu.
func (f *fleetDeps) forgetPageLeftoversLocked() {
	for key, lo := range f.leftover {
		if lo.cookie {
			delete(f.leftover, key)
		}
	}
}

// fleetOutboxTarget resolves the session an item goes to. nil with the code
// that keeps it queued; gone says the session cannot take it any more.
func (s *server) fleetOutboxTarget(it fleetOutboxItem) (row *Session, who fleetSayWho, code string, gone bool) {
	if it.Target == "" {
		row, code, _ := s.fleetSendTarget()
		if row == nil && code == "" {
			code = "list_failed"
		}
		return row, fleetSayFLEET, code, false
	}
	sessions, err := s.collectLocal()
	if err != nil {
		return nil, fleetSayOther, "list_failed", false
	}
	sess, _, rerr := s.fleetResolveSession(it.Target, sessions)
	if rerr == nil && it.Desk != "" {
		rerr = fleetDeskPin(it.Target, it.Desk, sessions)
	}
	if rerr == nil {
		rerr = fleetSessionPin(sess, it.SID)
	}
	if rerr != nil {
		return nil, fleetSayOther, rerr.code, rerr.code != "ambiguous"
	}
	return &sess, fleetSayOther, "", false
}

// fleetOutboxSubmit goes on with an item whose keys went out before: press
// Enter while the box still holds exactly our text, and find out what became
// of it once it does not. Caller holds sayMu.
func (s *server) fleetOutboxSubmit(it fleetOutboxItem, row Session, key string, who fleetSayWho) bool {
	f := &s.fleet
	text := it.Text
	if row.IsGrok() {
		text = sendKeysFlatten(text)
	}
	if it.TypedSID != row.SessionID {
		return s.fleetOutboxEnd(it, false, "session_changed")
	}
	if it.Cookie && who.gen != f.revokes.Load() {
		return false // release drops it
	}
	if !it.TypedAt.IsZero() && s.fleetNow().Sub(it.TypedAt) > fleetLeftoverTTL {
		// Checked here first: fleetLeftoverTick forgets the leftover too, and
		// a missing one reads as submitted below.
		delete(f.leftover, key)
		return s.fleetOutboxEnd(it, false, "not_submitted")
	}
	lo, ok := f.leftover[key]
	if (!ok || lo.text != text) && it.seen {
		// Another send found the box empty, or submitted our text on its way.
		return s.fleetOutboxEnd(it, true, "")
	}
	if !ok || lo.text != text {
		// The server restarted since. Not seen in the box yet: only the whole
		// text there gets an Enter.
		if f.leftover == nil {
			f.leftover = map[string]fleetLeftover{}
		}
		lo = fleetLeftover{text: text, at: s.fleetNow(), sid: row.SessionID, noLoop: true, cookie: it.Cookie, gen: who.gen}
		f.leftover[key] = lo
	}
	who.leftoverOnly = true
	res := s.fleetTypeInto(row, text, who)
	if res.OK {
		return s.fleetOutboxEnd(it, true, "")
	}
	if it.Cookie && who.gen != f.revokes.Load() {
		return false
	}
	after, still := f.leftover[key]
	if res.Code == "no_leftover" && !still {
		// The box is empty. When our text was in it and Enter was pressed on
		// it, that Enter took, only later than the server waited.
		return s.fleetOutboxEnd(it, lo.box != "" || lo.tries > 0, "not_submitted")
	}
	if !still {
		return s.fleetOutboxEnd(it, false, "not_submitted") // past fleetLeftoverTTL
	}
	now := s.fleetNow()
	s.fleet.outbox.retry(it.ID, res.Code, now)
	s.fleet.outbox.delay(it.ID, now.Add(min(fleetLeftoverEvery<<min(after.tries, 4), 30*time.Second)))
	return false
}

func (o *fleetOutbox) markSeen(id string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if it := o.findLocked(id); it != nil {
		it.seen = true
	}
}

func (o *fleetOutbox) delay(id string, until time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if it := o.findLocked(id); it != nil {
		it.nextAt = until
	}
}

// fleetOutboxEnd records a typed item's end: sent, or unconfirmed with code.
// The answer store first and the item after it, so a card never reads as
// unanswered in between. Caller holds sayMu.
func (s *server) fleetOutboxEnd(it fleetOutboxItem, sent bool, code string) bool {
	status := fleetOutboxSent
	key := it.Text
	if it.Target != "" {
		key = it.Target + "\x00" + it.Text
	}
	at := s.fleetNow()
	if sent {
		at = s.fleetSayDoneLocked(key)
		code = ""
	} else {
		status = fleetOutboxUnconfirmed
	}
	if len(it.Answers) > 0 {
		state, stateErr := s.loadFleetState()
		cards := fleetDecisionCards(state)
		prune := cards
		if stateErr != "" {
			prune = nil
		}
		for _, a := range it.Answers {
			card, ok := cards[a.CardID]
			if !ok && stateErr == "" {
				continue // FLEET read it and closed the card
			}
			if a.CardHash != "" {
				card.Hash = a.CardHash // the question that was answered
			}
			s.fleetRecordAnswer(a.CardID, card, prune, a.sayBody(), a.Text, sent)
		}
	}
	s.fleet.outbox.finish(it.ID, status, code, at)
	s.logFleetOutboxEnd(it, sent, at)
	return true
}

func (s *server) logFleetOutboxEnd(it fleetOutboxItem, sent bool, at time.Time) {
	if it.Target != "" {
		if sent {
			s.logFleetSessionSend(at, it.Target, it.Text)
		} else if path := s.fleetSayLogPath(); path != "" {
			appendFleetSayLog(path, fmt.Sprintf("%s unconfirmed target=%s len=%d\n",
				at.UTC().Format(time.RFC3339), it.Target, utf8.RuneCountInString(it.Text)))
		}
		return
	}
	lines := it.Answers
	if len(lines) == 0 {
		lines = []fleetQueuedAnswer{{Text: it.Text}}
	}
	for _, a := range lines {
		e := fleetLogEntry{At: at.UTC().Format(time.RFC3339), Type: "web-say", Text: a.Text, CardID: a.CardID}
		if !sent {
			e.Type, e.Text = "note", "web-say typed but not submitted"
		}
		if err := s.appendFleetLog(e); err != nil {
			fmt.Fprintf(os.Stderr, "fleet: web-say log append failed: %v\n", err)
		}
	}
}

// runFleetOutbox ticks forever, every fleetOutboxEvery and at once when an
// item is queued; started by cmdServer. A panic in one tick is logged and
// the loop goes on.
func (s *server) runFleetOutbox() {
	wake := s.fleet.outbox.wakeChan()
	for {
		more := false
		func() {
			defer func() {
				if r := recover(); r != nil {
					fmt.Fprintf(os.Stderr, "fleet outbox: tick failed: %v\n", r)
				}
			}()
			more = s.fleetOutboxTick()
		}()
		if more {
			time.Sleep(fleetSayGap + 10*time.Millisecond)
			continue
		}
		select {
		case <-wake:
		case <-time.After(fleetOutboxEvery):
		}
	}
}

func (it *fleetOutboxItem) cardIDs() []string {
	ids := make([]string, len(it.Answers))
	for i, a := range it.Answers {
		ids[i] = a.CardID
	}
	return ids
}
