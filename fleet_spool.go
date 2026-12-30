package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The TUI's half of "no message is dropped". Every Fleet view send (chat,
// card answer, A batch, session chat) goes through fleetSpool: it is written
// to a file first, then posted with a request id, and the server queues it
// and answers at once (fleet_outbox.go). While the server gives no answer the
// spool posts it again, with the same id, until it does; the server knows the
// id, so that never doubles a message. The file outlives the TUI: the next
// one goes on.
//
// An entry stays until the server's outbox shows what became of it. When the
// server refuses or drops it (its card changed, its session ended), what Andy
// typed goes back into the chat box.
const (
	fleetSpoolTry     = 4 * time.Second // one post; the server answers at once
	fleetSpoolEvery   = time.Second
	fleetSpoolMaxWait = 10 * time.Second
	fleetSpoolGiveUp  = 6 * 24 * time.Hour // under fleetOutboxKeepID; then the text comes back
	// fleetSpoolSettle: a state read this long after the server took an entry
	// and without it means the server has forgotten it.
	fleetSpoolSettle = 10 * time.Second
	// fleetCodeSpooled marks a send no server has taken yet.
	fleetCodeSpooled = "spooled"
)

// fleetSpoolDir is where the entries are saved; "" is memory only.
var fleetSpoolDir = func() string {
	if dir := claudeSessionsStateDir(); dir != "" {
		return filepath.Join(dir, "fleet-sends")
	}
	return ""
}

type fleetSpoolCard struct {
	ID        string `json:"id"`
	Hash      string `json:"hash,omitempty"`
	OptionKey string `json:"optionKey,omitempty"`
	Label     string `json:"label,omitempty"`
}

// fleetSpoolEntry is one send. Give is the text Andy gets back when it cannot
// be delivered; "" when nothing in it was typed by hand.
type fleetSpoolEntry struct {
	ID      string           `json:"id"`
	Source  string           `json:"source"` // the service it goes to
	Path    string           `json:"path"`
	Payload json.RawMessage  `json:"payload"`
	Cards   []fleetSpoolCard `json:"cards,omitempty"`
	Target  string           `json:"target,omitempty"` // tmux session; "" is FLEET
	SID     string           `json:"sid,omitempty"`
	Give    string           `json:"give,omitempty"`
	At      time.Time        `json:"at"`
	TakenAt time.Time        `json:"takenAt,omitzero"` // the server has it
	Failed  string           `json:"failed,omitempty"` // why it cannot be delivered
	Lost    bool             `json:"lost,omitempty"`   // its session cannot be opened any more

	tries int
	next  time.Time
	busy  bool // a post runs
}

// queueKey: entries with the same key go out in order.
func (e *fleetSpoolEntry) queueKey() string { return e.Source + "\x00" + e.Target }

type fleetSpool struct {
	src *fleetLocal
	dir string

	mu      sync.Mutex
	entries []*fleetSpoolEntry // oldest first
	rev     int                // counts changes, so the view knows when to look
}

// fleetSpoolUnsure: typed, but nothing shows that it was submitted.
const fleetSpoolUnsure = "delivery not confirmed, check the session before you send it again"

// newFleetSpool loads what an earlier TUI left.
func newFleetSpool(src *fleetLocal, dir string) *fleetSpool {
	p := &fleetSpool{src: src, dir: dir}
	if dir == "" {
		return p
	}
	files, _ := os.ReadDir(dir) // sorted by name, which starts with the time
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, f.Name()))
		var e fleetSpoolEntry
		if err != nil || json.Unmarshal(data, &e) != nil || f.Name() != e.ID+".json" || !fleetRequestIDRe.MatchString(e.ID) {
			continue
		}
		p.entries = append(p.entries, &e)
	}
	return p
}

// newFleetSpoolID is a request id that sorts by time.
func newFleetSpoolID() string {
	return fmt.Sprintf("%013d-%s", time.Now().UnixMilli(), newFleetOutboxID())
}

func (p *fleetSpool) saveLocked(e *fleetSpoolEntry) {
	p.rev++
	if p.dir == "" {
		return
	}
	data, err := json.Marshal(e)
	if err == nil {
		err = os.MkdirAll(p.dir, 0o700)
	}
	if err == nil {
		_ = writeFileAtomic(filepath.Join(p.dir, e.ID+".json"), data, 0o600)
	}
	// A disk error leaves the entry in memory: it is still sent.
}

// removeLocked forgets an entry. false when another TUI removed its file
// first: that one has handled it.
func (p *fleetSpool) removeLocked(e *fleetSpoolEntry) bool {
	p.rev++
	for i, x := range p.entries {
		if x == e {
			p.entries = append(p.entries[:i], p.entries[i+1:]...)
			break
		}
	}
	return p.dir == "" || !errors.Is(os.Remove(filepath.Join(p.dir, e.ID+".json")), os.ErrNotExist)
}

// fleetSpoolVerdict is what one post means for its entry.
type fleetSpoolVerdict int

const (
	fleetSpoolAgain   fleetSpoolVerdict = iota // no usable answer: post it again
	fleetSpoolTaken                            // the server has it
	fleetSpoolRefused                          // it must not be sent
	fleetSpoolOld                              // a server that knows no request ids
)

func fleetSpoolJudge(o fleetSayOutcome) fleetSpoolVerdict {
	switch {
	case o.Unclear, o.Status == 0, o.Status/100 == 5,
		o.Status == http.StatusRequestTimeout, o.Status == http.StatusTooManyRequests,
		o.Result.Code == "outbox_full", o.Result.Code == "save_failed":
		return fleetSpoolAgain
	case o.Status/100 == 2 && o.Result.OK:
		return fleetSpoolTaken
	case o.Status == http.StatusNotFound,
		o.Status == http.StatusBadRequest && (o.Body == "bad json" || o.Result.Code == "bad_json"):
		return fleetSpoolOld
	}
	return fleetSpoolRefused
}

// send saves the entry and posts it once. A post without an answer is a
// success for the caller (Held, Code fleetCodeSpooled): run goes on with it.
// old asks the caller to use the path without request ids.
func (p *fleetSpool) send(e *fleetSpoolEntry) (o fleetSayOutcome, data []byte, moved, old bool) {
	spooled := fleetSayOutcome{Status: http.StatusOK, Result: fleetSayResult{OK: true, Held: true, Code: fleetCodeSpooled}}
	c, moved := p.src.clientFor(e.Source)
	p.mu.Lock()
	waits := false
	for _, x := range p.entries {
		waits = waits || x.queueKey() == e.queueKey() && x.TakenAt.IsZero() && x.Failed == ""
	}
	e.busy = !waits && !moved
	p.entries = append(p.entries, e)
	if moved {
		e.Failed = errFleetMoved.Error()
	}
	p.saveLocked(e)
	p.mu.Unlock()
	if moved {
		p.dropUnlessTyped(e)
		return o, nil, true, false
	}
	if waits {
		return spooled, nil, false, false // behind an older one
	}
	if c == nil {
		o.Unclear = true
	} else {
		o, data = c.postSayWithin(e.Path, e.Payload, fleetSpoolTry)
	}
	switch p.take(e, o, data) {
	case fleetSpoolAgain:
		return spooled, nil, false, false
	case fleetSpoolRefused:
		p.dropUnlessTyped(e)
	case fleetSpoolOld:
		p.mu.Lock()
		p.removeLocked(e)
		p.mu.Unlock()
		return o, nil, false, true
	}
	return o, data, false, false
}

// dropUnlessTyped forgets a failed entry the caller reports itself, unless it
// holds a card answer's typed text: its panel is closed, so only the entry
// still has it. A chat message is still in its box.
func (p *fleetSpool) dropUnlessTyped(e *fleetSpoolEntry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e.Give == "" || len(e.Cards) == 0 {
		p.removeLocked(e)
	}
}

// take applies one post's outcome to its entry.
func (p *fleetSpool) take(e *fleetSpoolEntry, o fleetSayOutcome, data []byte) fleetSpoolVerdict {
	p.mu.Lock()
	defer p.mu.Unlock()
	e.busy = false
	v := fleetSpoolJudge(o)
	switch v {
	case fleetSpoolAgain:
		e.tries++
		e.next = time.Now().Add(min(time.Second<<min(e.tries-1, 4), fleetSpoolMaxWait))
		return v
	case fleetSpoolTaken:
		e.TakenAt = time.Now()
		if results := fleetBatchResults(data, len(e.Cards)); len(e.Cards) > 1 && results != nil {
			var kept []fleetSpoolCard
			for i, r := range results {
				if r.OK {
					kept = append(kept, e.Cards[i])
				}
			}
			e.Cards = kept
		}
	case fleetSpoolRefused:
		e.Failed, _, _ = fleetSendToast(o)
	case fleetSpoolOld:
		e.Failed = "FLEET's server is too old — update it"
	}
	p.saveLocked(e)
	return v
}

// run posts the waiting entries again, forever. One goroutine per TUI.
func (p *fleetSpool) run() {
	for {
		p.retryDue(time.Now())
		time.Sleep(fleetSpoolEvery)
	}
}

// retryDue posts every due entry that is the oldest waiting one for its
// target.
func (p *fleetSpool) retryDue(now time.Time) {
	p.mu.Lock()
	var due []*fleetSpoolEntry
	seen := map[string]bool{}
	for _, e := range p.entries {
		if !e.TakenAt.IsZero() || e.Failed != "" || seen[e.queueKey()] {
			continue
		}
		if !e.busy && now.Sub(e.At) > fleetSpoolGiveUp {
			e.Failed = "no answer from the server for days, check the chat first"
			p.saveLocked(e)
			continue
		}
		seen[e.queueKey()] = true
		if !e.busy && !now.Before(e.next) {
			e.busy = true
			due = append(due, e)
		}
	}
	p.mu.Unlock()
	for _, e := range due {
		c, moved := p.src.clientFor(e.Source)
		if c == nil && !moved {
			// A new TUI has no client yet; finding one can take seconds.
			_, _ = p.src.Client()
			c, moved = p.src.clientFor(e.Source)
		}
		var o fleetSayOutcome
		var data []byte
		switch {
		case moved && !p.src.live.Load():
			// FLEET is not live anywhere: its host may only be down.
			o.Unclear = true
		case moved:
			o = fleetSayOutcome{Status: http.StatusConflict, Body: errFleetMoved.Error()}
		case c == nil:
			o.Unclear = true
		default:
			o, data = c.postSayWithin(e.Path, e.Payload, fleetSayTimeout)
		}
		p.take(e, o, data)
	}
}

// settle reads what became of the taken entries from a state's outbox.
func (p *fleetSpool) settle(v fleetStateView) {
	p.mu.Lock()
	defer p.mu.Unlock()
	byID := map[string]fleetOutboxView{}
	for _, o := range v.Outbox {
		byID[o.ID] = o
	}
	for _, e := range append([]*fleetSpoolEntry(nil), p.entries...) {
		if e.Source != v.Source || e.TakenAt.IsZero() || e.Failed != "" {
			continue
		}
		o, ok := byID[e.ID]
		switch {
		case ok && o.Status == fleetOutboxQueued:
		case ok && o.Status == fleetOutboxDropped:
			e.Failed = fleetDropReason(o.Code)
			e.Lost = e.Target != ""
			p.saveLocked(e)
		case ok && o.Status == fleetOutboxUnconfirmed && e.Give != "" && len(e.Cards) == 0:
			e.Failed = fleetSpoolUnsure // a card shows it itself
			p.saveLocked(e)
		case ok, v.ReadFrom.After(e.TakenAt.Add(fleetSpoolSettle)):
			p.removeLocked(e)
		}
	}
}

// fleetDropReason is why the server gave a queued send back.
func fleetDropReason(code string) string {
	switch code {
	case "card_changed", "card_gone":
		return "the card changed before FLEET could take it"
	case "already_answered":
		return "the card was answered elsewhere"
	case "revoked":
		return "logins were revoked"
	case "gone", "not_session", "not_allowed", "ambiguous", "fleet_self":
		return fleetSessionRefusalText(code)
	}
	return truncateCells(code, 40)
}

// overlay is v with every answer on its way that v does not show yet, as an
// attempt with status "queued". v itself stays as it is.
func (p *fleetSpool) overlay(v fleetStateView) fleetStateView {
	p.mu.Lock()
	defer p.mu.Unlock()
	known := map[string]bool{}
	for _, o := range v.Outbox {
		known[o.ID] = true
	}
	copied := false
	for _, e := range p.entries {
		if e.Source != v.Source || e.Failed != "" || known[e.ID] {
			continue
		}
		for _, c := range e.Cards {
			if !copied {
				m := make(map[string]fleetAnswer, len(v.Answered)+1)
				for id, a := range v.Answered {
					m[id] = a
				}
				v.Answered, copied = m, true
			}
			a := v.Answered[c.ID]
			a.Attempts = append(append([]fleetAttempt(nil), a.Attempts...), fleetAttempt{OptionKey: c.OptionKey, Label: c.Label,
				At: e.At.UTC().Format(time.RFC3339), Status: fleetAttemptQueued})
			a.CardHash, a.CardChanged = c.Hash, false
			v.Answered[c.ID] = a
		}
	}
	return v
}

func (p *fleetSpool) revision() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rev
}

// takeFailed hands out every entry that cannot be delivered and forgets those
// give accepts. One that another TUI claimed first is only forgotten.
func (p *fleetSpool) takeFailed(give func(fleetSpoolEntry) bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, e := range append([]*fleetSpoolEntry(nil), p.entries...) {
		if e.Failed == "" || e.busy {
			continue
		}
		if p.dir != "" {
			if _, err := os.Stat(filepath.Join(p.dir, e.ID+".json")); errors.Is(err, os.ErrNotExist) {
				p.removeLocked(e)
				continue
			}
		}
		if give(*e) {
			p.removeLocked(e)
		}
	}
}

// fleetSpoolPayload is a request body as it is saved and posted.
func fleetSpoolPayload(v any) json.RawMessage {
	data, err := json.Marshal(v)
	if err != nil {
		return nil // strings and bools only: cannot fail
	}
	return data
}

// sayEntry is the entry of a chat message or a card answer.
func (p *fleetSpool) sayEntry(req fleetSayRequest) *fleetSpoolEntry {
	e := &fleetSpoolEntry{ID: newFleetSpoolID(), Source: req.Source, Path: "/fleet/say", At: time.Now()}
	e.Payload = fleetSpoolPayload(struct {
		fleetSayRequest
		RequestID string `json:"requestId"`
	}{req, e.ID})
	if req.CardID == "" {
		if !strings.HasPrefix(req.Text, fleetChatNoticePrefix) {
			e.Give = req.Text
		}
		return e
	}
	c := fleetSpoolCard{ID: req.CardID, Hash: req.CardHash, OptionKey: req.OptionKey, Label: req.OptionKey}
	if req.Other {
		c.Label = fleetOtherLabel
		if req.Text == fleetOtherText(req.CardID, fleetDismissCardText) {
			c.Label = fleetDismissCardLabel
		} else {
			e.Give = req.Text
		}
	} else if strings.Contains(req.Text, fleetCommentMark) {
		e.Give = req.Text
	}
	e.Cards = []fleetSpoolCard{c}
	return e
}

// say sends a chat message or a card answer. old: use the path without ids.
func (p *fleetSpool) say(req fleetSayRequest) (r fleetSendResult, old bool) {
	o, _, moved, old := p.send(p.sayEntry(req))
	return fleetSendResult{CardID: req.CardID, Moved: moved, Out: o}, old
}

// sessionSay sends a message to a session; old as say's.
func (p *fleetSpool) sessionSay(req fleetSessionSayRequest) (r fleetSendResult, old bool) {
	e := &fleetSpoolEntry{ID: newFleetSpoolID(), Source: req.Source, Path: "/fleet/session/say", At: time.Now(),
		Target: req.Target, SID: req.SID, Give: req.Text}
	e.Payload = fleetSpoolPayload(struct {
		fleetSessionSayRequest
		RequestID string `json:"requestId"`
	}{req, e.ID})
	o, _, moved, old := p.send(e)
	return fleetSendResult{Moved: moved, Out: o}, old
}

// batch sends the A panel's answers as one entry. old: use the old path.
func (p *fleetSpool) batch(items []fleetBatchItem) (res fleetBatchResult, old bool) {
	e := &fleetSpoolEntry{ID: newFleetSpoolID(), Source: items[0].Req.Source, Path: "/fleet/say/batch", At: time.Now()}
	reqs := make([]fleetSayRequest, len(items))
	for i, it := range items {
		reqs[i] = it.Req
		e.Cards = append(e.Cards, fleetSpoolCard{ID: it.Req.CardID, Hash: it.Req.CardHash, OptionKey: it.Req.OptionKey, Label: it.Req.OptionKey})
	}
	e.Payload = fleetSpoolPayload(fleetBatchPayload(reqs, e.ID))
	o, data, moved, old := p.send(e)
	if moved {
		return fleetBatchAll(items, fleetSendResult{Moved: true}), false
	}
	res = fleetBatchAll(items, fleetSendResult{Out: o})
	for i, r := range fleetBatchResults(data, len(items)) {
		res.Results[i].Out.Result = r
	}
	return res, old
}

// applySpool puts what could not be delivered back into the box it belongs to,
// behind what is there, and says why. While a chat send runs its box still
// holds that text, so this waits.
func (st *fleetViewState) applySpool(p *fleetSpool, now time.Time) {
	if st.chatSending {
		return
	}
	p.takeFailed(func(e fleetSpoolEntry) bool {
		reason := "not sent: " + fleetDisplayText(e.Failed)
		if e.Failed == fleetSpoolUnsure {
			reason = e.Failed
		}
		if e.Give == "" {
			st.setToast(reason, fleetToastWarn, now)
			return true
		}
		box, where := &st.chatDraft, "f"
		if box.maxBytes == 0 {
			*box = newTextEditor(sendKeysMaxLen)
		}
		if e.Target != "" {
			box, where = st.sessionDraft(fleetChatTarget{Tmux: e.Target, SID: e.SID}.key()), "i on its card"
		}
		text := e.Give
		if e.Lost {
			// No chat opens on that session: FLEET's box is the one within reach.
			box, where = &st.chatDraft, "f"
			text = "(for " + fleetDisplayText(e.Target) + ", not sent) " + text
		}
		if !box.Empty() {
			text = box.Text() + "\n" + text
		}
		if len(text) > box.maxBytes {
			return false // later, when the box has room
		}
		box.SetText(text)
		st.setToast(reason+" — your text is back in the chat ("+where+")", fleetToastWarn, now)
		return true
	})
}
