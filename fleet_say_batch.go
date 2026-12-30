package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// POST /fleet/say/batch: the TUI's A. Several card answers typed into FLEET
// as one message, one answer per line, so FLEET reads every pick in a
// single turn instead of one turn per card. Each answer gets /fleet/say's
// card guards (gone, changed, already answered) under sayMu right before
// typing; a refused card is left out of the message and reported on its own.

// fleetSayBatchMax caps the answers in one batch; fleetSayBatchMaxLen the
// bytes typed as one message (a chat message's cap is sendKeysMaxLen).
const (
	fleetSayBatchMax    = 50
	fleetSayBatchMaxLen = 4 * sendKeysMaxLen
)

// fleetSayBatchAnswer is one card answer of a batch: the option R would send.
// Every field is required; a batch carries no corrections and no Other.
type fleetSayBatchAnswer struct {
	Text      string `json:"text"`
	CardID    string `json:"cardId"`
	CardHash  string `json:"cardHash"`
	OptionKey string `json:"optionKey"`
}

// fleetSayBatchResult is the batch answer: the typing's own outcome (ok, or
// the refusal that stopped it) and one result per answer, in request order.
// An answer refused by its card guard carries that code; every other answer
// carries the typing's outcome.
type fleetSayBatchResult struct {
	fleetSayResult
	Results []fleetSayResult `json:"results"`
}

// decodeFleetSayBatch reads one strict {"answers": [...]} object and cleans
// each answer's text as a card answer (one line). The error text is the 400
// body; code is "reserved_tag" when that is why.
func decodeFleetSayBatch(w http.ResponseWriter, r *http.Request) (answers []fleetSayBatchAnswer, requestID, code, msg string) {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10))
	dec.DisallowUnknownFields()
	var body *struct {
		Answers   []fleetSayBatchAnswer `json:"answers"`
		RequestID *string               `json:"requestId"`
	}
	if err := dec.Decode(&body); err != nil || body == nil {
		return nil, "", "", "bad json"
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, "", "", "bad json"
	}
	if len(body.Answers) == 0 || len(body.Answers) > fleetSayBatchMax {
		return nil, "", "", "bad answers"
	}
	if body.RequestID != nil {
		if requestID = *body.RequestID; !fleetRequestIDRe.MatchString(requestID) {
			return nil, "", "", "bad requestId"
		}
	}
	seen := map[string]bool{}
	for i, a := range body.Answers {
		switch {
		case a.CardID == "" || len(a.CardID) > 200 || seen[a.CardID]:
			return nil, "", "", "bad cardId"
		case a.OptionKey == "" || len(a.OptionKey) > 100:
			return nil, "", "", "bad optionKey"
		case a.CardHash == "" || len(a.CardHash) > 64:
			return nil, "", "", "bad cardHash"
		}
		seen[a.CardID] = true
		text, c, m := fleetCleanSayText(a.Text)
		if m != "" {
			return nil, "", c, m
		}
		body.Answers[i].Text = text
	}
	return body.Answers, requestID, "", ""
}

// fleetQueueBatch queues a batch as one outbox item, typed as one message.
func (s *server) fleetQueueBatch(w http.ResponseWriter, id, login string, answers []fleetSayBatchAnswer) {
	qs := make([]fleetQueuedAnswer, len(answers))
	for i, a := range answers {
		qs[i] = fleetQueuedAnswer{Text: a.Text, CardID: a.CardID, CardHash: a.CardHash, OptionKey: a.OptionKey}
	}
	text := fleetAnswersText(qs)
	refusal := fleetSayResult{}
	if fleetHasEventTag(text) {
		refusal = fleetSayResult{Code: "reserved_tag", Error: fleetReservedTagMsg}
	} else if len(text) > fleetSayBatchMaxLen {
		refusal = fleetSayResult{Code: "too_long", Error: "The answers are too long for one message."}
	}
	out := fleetSayBatchResult{Results: make([]fleetSayResult, len(answers))}
	if refusal.Code != "" {
		out.fleetSayResult = refusal
		for i := range out.Results {
			out.Results[i] = refusal
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	out.Results = s.fleetQueueAnswers(id, login, qs)
	out.fleetSayResult = fleetSayResult{Code: "no_cards", Error: "No card in the batch is still open."}
	for _, r := range out.Results {
		if r.OK {
			out.fleetSayResult = r
			break
		}
		if r.Code == "outbox_full" || r.Code == "save_failed" || r.Code == "revoked" {
			out.fleetSayResult = r // the client keeps the batch
		}
	}
	writeJSON(w, fleetQueueStatus(out.fleetSayResult), out)
}

func (s *server) fleetSayBatch(w http.ResponseWriter, r *http.Request) {
	kind := s.fleetAuth(r)
	if kind == fleetAuthNone {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if kind == fleetAuthCookie && !sameOrigin(r) {
		writeJSON(w, http.StatusForbidden, fleetSayResult{Error: "origin mismatch", Code: "origin"})
		return
	}
	answers, requestID, code, msg := decodeFleetSayBatch(w, r)
	if code == "reserved_tag" {
		writeJSON(w, http.StatusBadRequest, fleetSayResult{Code: code, Error: msg})
		return
	}
	if msg != "" {
		http.Error(w, msg, http.StatusBadRequest)
		return
	}

	if requestID != "" {
		s.fleetQueueBatch(w, requestID, fleetQueueLogin(r, kind), answers)
		return
	}

	f := &s.fleet
	f.sayMu.Lock()
	defer f.sayMu.Unlock()
	out := fleetSayBatchResult{Results: make([]fleetSayResult, len(answers))}
	// refuseAll answers a refusal that is about FLEET or the send gate, not
	// a card: every answer carries it.
	refuseAll := func(res fleetSayResult) {
		out.fleetSayResult = res
		for i := range out.Results {
			out.Results[i] = res
		}
		writeJSON(w, http.StatusOK, out)
	}

	// The gate key is the whole batch: a second A on the same cards within
	// 10 s is a double tap, as one card's resend is.
	texts := make([]string, len(answers))
	for i, a := range answers {
		texts[i] = a.Text
	}
	key := strings.Join(texts, "\n")
	if res := s.fleetSayGateLocked(key); res != nil {
		refuseAll(*res)
		return
	}
	fresh, code, msg := s.fleetSendTarget()
	if fresh == nil {
		refuseAll(fleetSayResult{Code: code, Error: msg})
		return
	}

	// The card guards of /fleet/say, per answer, on one fresh state.json.
	state, stateErr := s.loadFleetState()
	cards := fleetDecisionCards(state)
	var kept []int
	for i, a := range answers {
		card, ok := cards[a.CardID]
		switch {
		case !ok:
			out.Results[i] = fleetSayResult{Code: "card_gone", Error: "The card is no longer open."}
		case a.CardHash != card.Hash:
			out.Results[i] = fleetSayResult{Code: "card_changed", Error: "The card changed."}
		default:
			if prev, has := f.answered.get(a.CardID); fleetAnswerRefused(prev, has, card.Hash, false) || f.outbox.hasCard(a.CardID) {
				out.Results[i] = fleetSayResult{Code: "already_answered", Error: "Already answered."}
				continue
			}
			kept = append(kept, i)
		}
	}
	if len(kept) == 0 {
		out.fleetSayResult = fleetSayResult{Code: "no_cards", Error: "No card in the batch is still open."}
		writeJSON(w, http.StatusOK, out)
		return
	}
	pruneCards := cards
	if stateErr != "" {
		pruneCards = nil // a bad state.json prunes nothing
	}

	lines := make([]string, len(kept))
	for j, i := range kept {
		lines[j] = answers[i].Text
	}
	text := strings.Join(lines, "\n")
	// The tag check folds line breaks, so it must see the text as typed: a
	// tag split across two kept answers would pass each answer's own check.
	if fleetHasEventTag(text) {
		refuseAll(fleetSayResult{Code: "reserved_tag", Error: fleetReservedTagMsg})
		return
	}
	if len(text) > fleetSayBatchMaxLen {
		refuseAll(fleetSayResult{Code: "too_long", Error: "The answers are too long for one message."})
		return
	}
	who := fleetSayFLEET
	who.cookie, who.gen = kind == fleetAuthCookie, f.revokes.Load()
	res := s.fleetTypeInto(*fresh, text, who)
	out.fleetSayResult = res
	for _, i := range kept {
		a := answers[i]
		out.Results[i] = res
		if res.OK || res.Code == "not_submitted" {
			body := fleetSayBody{Text: a.Text, CardID: a.CardID, CardHash: a.CardHash, OptionKey: a.OptionKey}
			s.fleetRecordAnswer(a.CardID, cards[a.CardID], pruneCards, body, a.Text, res.OK)
		}
	}
	if !res.OK {
		if res.Code == "not_submitted" {
			now := s.fleetNow().UTC().Format(time.RFC3339)
			for _, i := range kept {
				_ = s.appendFleetLog(fleetLogEntry{At: now, Type: "note",
					Text: "web-say typed but not submitted", CardID: answers[i].CardID})
			}
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	done := s.fleetSayDoneLocked(key).UTC().Format(time.RFC3339)
	for _, i := range kept {
		if err := s.appendFleetLog(fleetLogEntry{At: done, Type: "web-say", Text: answers[i].Text, CardID: answers[i].CardID}); err != nil {
			fmt.Fprintf(os.Stderr, "fleet: web-say log append failed: %v\n", err)
		}
	}
	writeJSON(w, http.StatusOK, out)
}
