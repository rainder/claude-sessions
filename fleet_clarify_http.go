package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// FLEET Clarify routes and the worker that runs a fork for them. The store
// (fleet_clarify.go) keeps the chats; the runner (fleet_clarify_run.go)
// builds the argv and runs claude. Every refusal is JSON {code}; a fork's
// error text and any path go to the server's stderr only, never into a
// response or a stored turn.

const (
	clarifyQuestionMax       = 4000     // runes
	clarifyAnswerMax         = 32 << 10 // bytes of a stored answer or draft
	clarifyBodyMax           = 32 << 10
	clarifyRetryDelayDefault = 5 * time.Second

	clarifyErrIsError = "the fork answered with an error"
	clarifyErrUsage   = "this host's Claude account hit its usage limit; switch accounts, then ask again"
	clarifyErrLimited = "Claude is rate limiting this host; ask again later"
	clarifyErrTimeout = "no answer within 5 minutes"
	clarifyErrMidStep = "FLEET is mid-step; ask again in a moment"
	clarifyErrFailed  = "the fork failed; see the server log"
)

// clarifyDraftPrompt is the fixed question a draft asks the fork. The draft
// is FLEET's only way to hear about the chat, so it carries every action Andy
// asked for in full. It is sent as one line of at most sendKeysMaxLen bytes
// with "Andy decides on <id>: " in front; longer text is cut.
func clarifyDraftPrompt(cardID string) string {
	return "Write the decision I reached in this chat about card " + cardID +
		" as one message addressed to FLEET. Start with the decision in a sentence or two. " +
		"Then list every action I asked for in this chat, each with what FLEET needs to do it without seeing this chat: " +
		"for a ticket, where it goes, its title and its body. " +
		"No greeting, no preamble: output only the message. It is sent as one line, so number the actions inline rather than relying on line breaks, " +
		"and keep it under 3500 characters."
}

// clarifyChatResponse is GET /fleet/clarify. Turns is never null.
type clarifyChatResponse struct {
	Card    string          `json:"card"`
	Tool    string          `json:"tool"`
	Turns   []clarifyTurn   `json:"turns"`
	Pending *clarifyPending `json:"pending"`
	Draft   *clarifyDraft   `json:"draft"`
}

func clarifyRefuse(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"code": code})
}

// clarifyGuard is the shared auth check: fleet auth, and same origin for a
// cookie POST. It writes the refusal and returns false.
func (s *server) clarifyGuard(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "no-store")
	kind := s.fleetAuth(r)
	if kind == fleetAuthNone {
		clarifyRefuse(w, http.StatusUnauthorized, "unauthorized")
		return false
	}
	if r.Method == http.MethodPost && kind == fleetAuthCookie && !sameOrigin(r) {
		clarifyRefuse(w, http.StatusForbidden, "origin")
		return false
	}
	return true
}

// clarifyCardIDRe is fleet-state.py's own card id rule.
var clarifyCardIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

func clarifyCardIDOK(id string) bool {
	return clarifyCardIDRe.MatchString(id)
}

// fleetClarifyGet is GET /fleet/clarify?card=<id>: the card's chat, or an
// empty one for a card with none.
func (s *server) fleetClarifyGet(w http.ResponseWriter, r *http.Request) {
	if !s.clarifyGuard(w, r) {
		return
	}
	id := r.URL.Query().Get("card")
	if !clarifyCardIDOK(id) {
		clarifyRefuse(w, http.StatusBadRequest, "bad_request")
		return
	}
	e, _ := s.fleet.clarify.get(id)
	out := clarifyChatResponse{Card: id, Tool: e.Tool, Turns: e.Turns, Pending: e.Pending, Draft: e.Draft}
	if out.Turns == nil {
		out.Turns = []clarifyTurn{}
	}
	writeJSON(w, http.StatusOK, out)
}

// clarifyTextOK refuses invalid UTF-8 and any control character but a
// newline or a tab: a NUL fails the exec, and the retry would then answer
// "FLEET is mid-step".
func clarifyTextOK(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return false
		}
	}
	return true
}

// fleetClarifyAsk is POST /fleet/clarify/ask {cardId, text}.
func (s *server) fleetClarifyAsk(w http.ResponseWriter, r *http.Request) {
	if !s.clarifyGuard(w, r) {
		return
	}
	var body *struct {
		CardID string `json:"cardId"`
		Text   string `json:"text"`
	}
	if err := decodeStrictJSONLimit(w, r, &body, clarifyBodyMax); err != nil || body == nil || !clarifyCardIDOK(body.CardID) {
		clarifyRefuse(w, http.StatusBadRequest, "bad_request")
		return
	}
	if !clarifyTextOK(body.Text) {
		clarifyRefuse(w, http.StatusBadRequest, "bad_text")
		return
	}
	text := strings.TrimSpace(body.Text)
	if text == "" {
		clarifyRefuse(w, http.StatusBadRequest, "empty")
		return
	}
	if utf8.RuneCountInString(text) > clarifyQuestionMax {
		clarifyRefuse(w, http.StatusBadRequest, "too_long")
		return
	}
	e, code, status := s.clarifyStart(body.CardID, clarifyKindAsk, text)
	if code != "" {
		clarifyRefuse(w, status, code)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"pending": e.Pending})
}

// fleetClarifyDraft is POST /fleet/clarify/draft: {cardId} asks the fork for
// a draft answer; {cardId, discard: true} drops the draft there is.
func (s *server) fleetClarifyDraft(w http.ResponseWriter, r *http.Request) {
	if !s.clarifyGuard(w, r) {
		return
	}
	var body *struct {
		CardID  string `json:"cardId"`
		Discard bool   `json:"discard"`
	}
	if err := decodeStrictJSONLimit(w, r, &body, clarifyBodyMax); err != nil || body == nil || !clarifyCardIDOK(body.CardID) {
		clarifyRefuse(w, http.StatusBadRequest, "bad_request")
		return
	}
	if body.Discard {
		if !s.fleet.clarify.discardDraft(body.CardID) {
			clarifyRefuse(w, http.StatusNotFound, "not_found")
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	e, code, status := s.clarifyStart(body.CardID, clarifyKindDraft, "")
	if code != "" {
		clarifyRefuse(w, status, code)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"pending": e.Pending})
}

// clarifyStart checks the card, begins a fork in the store and hands it to
// the worker. It returns the entry as begun, or a refusal code and its HTTP
// status. Discovery runs only for a card with no chat yet: a later question
// resumes the chat's own fork and needs no live FLEET.
func (s *server) clarifyStart(cardID, kind, question string) (clarifyEntry, string, int) {
	state, stateErr := s.loadFleetState()
	if stateErr != "" {
		return clarifyEntry{}, "card_gone", http.StatusConflict
	}
	card, ok := fleetDecisionCards(state)[cardID]
	if !ok {
		return clarifyEntry{}, "card_gone", http.StatusConflict
	}
	var init *clarifyEntry
	if _, has := s.fleet.clarify.get(cardID); !has && kind == clarifyKindAsk {
		sessions, err := s.collectLocal()
		if err != nil {
			fmt.Fprintf(os.Stderr, "clarify: card %s: session list failed: %v\n", cardID, err)
			return clarifyEntry{}, "not_live", http.StatusConflict
		}
		sess, reason := findFleet(sessions)
		switch {
		case reason == "ambiguous":
			return clarifyEntry{}, "ambiguous", http.StatusConflict
		case reason != "":
			return clarifyEntry{}, "not_live", http.StatusConflict
		case sess.Tool == toolGrok:
			return clarifyEntry{}, "unsupported_tool", http.StatusConflict
		case !validFleetSessionID(sess.SessionID):
			// It becomes an argv value: never anything a flag could hide in.
			return clarifyEntry{}, "not_live", http.StatusConflict
		}
		model := sess.Model
		if !clarifyModelOK(model) {
			model = "" // <synthetic> and the like: run opus
		}
		init = &clarifyEntry{Tool: "", FleetSessionID: sess.SessionID, Model: model, CardHash: card.Hash, Cwd: s.clarifyCwd(sess)}
	}
	ctx, cancel := context.WithTimeout(context.Background(), clarifyTimeout)
	e, token, code := s.fleet.clarify.begin(cardID, kind, init, question, cancel, s.fleetNow())
	if code != "" {
		cancel()
		status := http.StatusConflict
		if code == "empty" {
			status = http.StatusBadRequest
		}
		return clarifyEntry{}, code, status
	}
	if kind == clarifyKindDraft {
		question = clarifyDraftPrompt(cardID)
	} else {
		question = clarifyAskPrompt(card.Card, e.ForkID == "", question)
	}
	preamble := clarifyPreamble(card.Card)
	run := func() { s.clarifyWork(ctx, cancel, cardID, kind, token, e, preamble, question) }
	if s.fleet.clarifyGo != nil {
		s.fleet.clarifyGo(run)
	} else {
		go run()
	}
	return e, "", 0
}

// clarifyCwd is FLEET's transcript folder: the cwd in the transcript head,
// as a resume start reads it, else the session's own cwd. A claude transcript
// is keyed to the folder it started in, so --resume finds it only there.
func (s *server) clarifyCwd(sess Session) string {
	if home, err := s.fleetHome(); err == nil {
		if p := findTranscript(home, sess.SessionID); p != "" {
			if head, _ := readResumableHeadFn(p); head.cwd != "" {
				return head.cwd
			}
		}
	}
	return sess.CWD
}

func (s *server) clarifyRunFork(ctx context.Context, cwd string, argv []string) (clarifyRunResult, error) {
	if s.fleet.clarifyRun != nil {
		return s.fleet.clarifyRun(ctx, cwd, argv)
	}
	bin := clarifyClaudeBin()
	if bin == "" {
		fmt.Fprintln(os.Stderr, "clarify: no claude binary on PATH")
		return clarifyRunResult{}, errClarifyExit
	}
	return runClarifyFork(ctx, bin, cwd, argv)
}

// clarifyWork runs one fork and records its outcome. A first question (no
// fork id yet) forks FLEET's session; a later one resumes the fork. A first
// question that fails to run is retried once after a pause: FLEET is often
// mid-step, and the fork of an unfinished turn can fail where a moment later
// it would not. finish is a no-op when the chat was pruned meanwhile.
func (s *server) clarifyWork(ctx context.Context, cancel context.CancelFunc, cardID, kind string, token uint64, e clarifyEntry, preamble, question string) {
	defer cancel()
	// A panic must not leave the chat pending for good, nor take the
	// server down.
	defer func() {
		if v := recover(); v != nil {
			fmt.Fprintf(os.Stderr, "clarify: card %s: panic: %v\n", cardID, v)
			at := s.fleetNow().UTC().Format(time.RFC3339)
			s.fleet.clarify.finish(cardID, token, "", &clarifyTurn{Role: clarifyRoleError, Text: clarifyErrFailed, At: at}, nil, s.fleetNow())
		}
	}()
	cuPath := clarifyCuPath
	if s.fleet.clarifyCuPath != nil {
		cuPath = s.fleet.clarifyCuPath
	}
	cu := cuPath()
	p := clarifyRunParams{Model: e.Model, CuPath: cu, Preamble: preamble + clarifyToolsNote(cu), Question: question}
	first := e.ForkID == ""
	if first {
		p.ResumeID, p.Fork = e.FleetSessionID, true
	} else {
		p.ResumeID = e.ForkID
	}
	var res clarifyRunResult
	var err error
	retried := false
	switch {
	case first && kind == clarifyKindDraft:
		// begin refuses this; a draft from a fresh fork of FLEET would
		// know nothing of the chat.
		err = errors.New("draft with no fork")
	case p.ResumeID == "":
		err = errors.New("no session to resume")
	default:
		argv := clarifyArgv(p)
		res, err = s.clarifyRunFork(ctx, e.Cwd, argv)
		if err != nil && first && (errors.Is(err, errClarifyExit) || errors.Is(err, errClarifyBadOutput)) {
			fmt.Fprintf(os.Stderr, "clarify: card %s: %v; retrying once\n", cardID, err)
			retried = true
			delay := s.fleet.clarifyRetryDelay
			if delay <= 0 {
				delay = clarifyRetryDelayDefault
			}
			t := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				t.Stop()
				err = ctx.Err()
			case <-t.C:
				res, err = s.clarifyRunFork(ctx, e.Cwd, argv)
			}
		}
	}

	at := s.fleetNow().UTC().Format(time.RFC3339)
	turn := func(role, text string) *clarifyTurn { return &clarifyTurn{Role: role, Text: text, At: at} }
	var t *clarifyTurn
	var d *clarifyDraft
	switch {
	case err == nil && res.IsError:
		fmt.Fprintf(os.Stderr, "clarify: card %s: the fork answered is_error (api_error %q, status %d)\n", cardID, res.APIError, res.APIStatus)
		t = turn(clarifyRoleError, clarifyIsErrorText(res))
	case err == nil && kind == clarifyKindDraft:
		text := truncBytesHead(strings.TrimSpace(res.Text), clarifyAnswerMax)
		if text == "" {
			fmt.Fprintf(os.Stderr, "clarify: card %s: the fork wrote an empty draft\n", cardID)
			t = turn(clarifyRoleError, clarifyErrIsError)
		} else {
			d = &clarifyDraft{Text: text, At: at}
		}
	case err == nil:
		t = turn(clarifyRoleFleet, truncBytesHead(res.Text, clarifyAnswerMax))
	case errors.Is(err, errClarifyTimeout) || errors.Is(err, context.DeadlineExceeded):
		fmt.Fprintf(os.Stderr, "clarify: card %s: %v\n", cardID, err)
		t = turn(clarifyRoleError, clarifyErrTimeout)
	case retried && (errors.Is(err, errClarifyExit) || errors.Is(err, errClarifyBadOutput)):
		fmt.Fprintf(os.Stderr, "clarify: card %s: %v\n", cardID, err)
		t = turn(clarifyRoleError, clarifyErrMidStep)
	default:
		// Cancelled lands here too: a prune cancelled it and finish is a
		// no-op. Anything else gets the plain failure turn.
		fmt.Fprintf(os.Stderr, "clarify: card %s: %v\n", cardID, err)
		t = turn(clarifyRoleError, clarifyErrFailed)
	}
	// Only a fresh session id is stored as the fork. FLEET's own id would
	// make the next question resume FLEET itself, without --fork-session.
	forkID := res.SessionID
	if forkID != "" && (!validFleetSessionID(forkID) || forkID == e.FleetSessionID) {
		fmt.Fprintf(os.Stderr, "clarify: card %s: fork returned an unusable session id\n", cardID)
		forkID = ""
	}
	s.fleet.clarify.finish(cardID, token, forkID, t, d, s.fleetNow())
}

// clarifyIsErrorText is the turn for an is_error fork result. The result
// text itself is never shown (it can hold paths); a usage limit or a rate
// limit gets a fixed message that says what to do.
func clarifyIsErrorText(res clarifyRunResult) string {
	switch {
	case res.APIError == "usage_limit_reached":
		return clarifyErrUsage
	case res.APIStatus == http.StatusTooManyRequests:
		return clarifyErrLimited
	}
	return clarifyErrIsError
}
