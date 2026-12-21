package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
)

// GET /fleet/ticket: the page's Ticket button, the TUI's T. The page cannot
// run cu, so the server fetches and summarizes; the request names a card and
// one of that card's own ticket ids (fleetCardTicketIDs), never an arbitrary
// ticket. The route never waits for cu: a first read starts the fetch and
// answers pending, and the page polls.

// fleetTicketFetchTimeout bounds one cu + summarizer run. A live run took
// about 40 s.
const fleetTicketFetchTimeout = 120 * time.Second

var (
	errFleetTicketTimeout = errors.New("fleet ticket: timed out")
	errFleetTicketFetch   = errors.New("fleet ticket: fetch failed")
)

// fleetTicketSummaries is the server's own summary cache, apart from the
// TUI's ticketCache: the server runs cu through clarifyCuPath(), the TUI
// through a bare cu, and one process may hold both. The zero value is ready
// to use; timeout 0 means fleetTicketFetchTimeout.
type fleetTicketSummaries struct {
	once     sync.Once
	cache    *summaryCache
	sem      chan struct{}
	inFlight sync.Map // ticket id -> struct{}
	timeout  time.Duration
}

func (t *fleetTicketSummaries) init() {
	t.once.Do(func() {
		timeout := t.timeout
		if timeout <= 0 {
			timeout = fleetTicketFetchTimeout
		}
		t.cache = newSummaryCache(ticketCacheTTL, ticketCacheFailTTL, timeout, ticketCacheMax)
		t.sem = make(chan struct{}, ticketPrefetchConcurrency)
	})
}

// start fetches id in the background through the cu that cuPath names
// (read only when a fetch starts), as prefetchTicketSummary does for the TUI: nothing when a live entry covers it or a fetch for it is
// queued or running, at most ticketPrefetchConcurrency at once. Each outcome
// is one stderr line with no id and no text.
func (t *fleetTicketSummaries) start(id string, cuPath func() string) {
	t.init()
	if t.cache.fresh(id) {
		return
	}
	if _, queued := t.inFlight.LoadOrStore(id, struct{}{}); queued {
		return
	}
	bin := cuPath()
	go func() {
		defer t.inFlight.Delete(id)
		t.sem <- struct{}{}
		defer func() { <-t.sem }()
		began := time.Now()
		_, err := t.cache.getOrFetch(context.Background(), id, func(ctx context.Context) (PreviewResult, error) {
			r, summarizeErr, err := fleetTicketFetch(ctx, bin, id)
			switch {
			case err != nil && ctx.Err() != nil:
				return PreviewResult{}, errFleetTicketTimeout
			case err != nil:
				return PreviewResult{}, errFleetTicketFetch
			case r.Source == ticketSummaryDegradedSource:
				// The cache's short failTTL, or the summarizer breaker's
				// retry-after when longer, as fetchTicketSummaryCached.
				return r, withRetryAfter(errTicketSummaryDegraded, summarizeErr)
			}
			return r, nil
		})
		outcome := "ready"
		switch {
		case err == nil:
		case errors.Is(err, errTicketSummaryDegraded):
			outcome = "degraded"
		case errors.Is(err, errFleetTicketTimeout):
			outcome = "timeout"
		default:
			outcome = "fetch_failed"
		}
		fmt.Fprintf(os.Stderr, "fleet ticket: %s %dms\n", outcome, time.Since(began).Milliseconds())
	}()
}

// fleetTicketFetch is fetchTicketSummaryDetail for the page: cu through bin,
// then the summarizer. A summarizer failure is the degraded result with a
// fixed note in front of the raw cu text, never the error's text: that
// holds the summarizer's own output, and the page is not this host's
// terminal. summarizeErr is that failure (nil otherwise), returned only so
// start can keep its retry-after.
func fleetTicketFetch(ctx context.Context, bin, id string) (r PreviewResult, summarizeErr, err error) {
	raw, err := cuFetchBinFunc(ctx, bin, id)
	if err != nil {
		return PreviewResult{}, nil, err
	}
	summary, err := summarize(ctx, ticketSummaryInstruction, raw)
	if err != nil {
		content := "[summary unavailable]\n\n" + truncRawBytes(string(raw), ticketRawCap)
		return PreviewResult{Source: ticketSummaryDegradedSource, Label: id, Content: sanitizeTerminalText(content)}, err, nil
	}
	return PreviewResult{Source: "ticket", Label: id, Content: sanitizeTerminalText(strings.TrimSpace(string(summary)))}, nil, nil
}

// fleetTicketResponse is GET /fleet/ticket's 200 body. Text is set when
// State is ready, Reason (timeout, fetch_failed) when it is failed.
type fleetTicketResponse struct {
	Card    string   `json:"card"`
	Ticket  string   `json:"ticket"`
	Tickets []string `json:"tickets"`
	State   string   `json:"state"`
	Text    string   `json:"text"`
	Reason  string   `json:"reason,omitempty"`
}

// fleetTicketCard finds the card with id among every entry of state's cards,
// any kind, decoded as the TUI decodes /fleet/state: fleetCardView, then
// fleetDisplayText on title and summary (fleetStateView.sanitize), so
// fleetCardTicketIDs gives the ids T offers. The first card with the id
// wins, as in fleetDecisionCards.
func fleetTicketCard(state map[string]json.RawMessage, id string) (fleetCardView, bool) {
	var raws []json.RawMessage
	if json.Unmarshal(state["cards"], &raws) != nil {
		return fleetCardView{}, false
	}
	for _, raw := range raws {
		var c fleetCardView
		if json.Unmarshal(raw, &c) != nil || c.ID != id {
			continue
		}
		c.Title, c.Summary = fleetDisplayText(c.Title), fleetDisplayText(c.Summary)
		return c, true
	}
	return fleetCardView{}, false
}

// fleetTicketText is summary text safe for the page: fleetDisplayText, then
// every control character but a newline dropped.
func fleetTicketText(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, fleetDisplayText(s))
}

// fleetTicketGet is GET /fleet/ticket?card=<id>&ticket=<id>. No ticket means
// the card's first id: the page asks that way first and builds its chips
// from the answer's tickets, so a title the server reads differently from
// the page's raw text (control bytes) still opens.
func (s *server) fleetTicketGet(w http.ResponseWriter, r *http.Request) {
	if !s.clarifyGuard(w, r) {
		return
	}
	q := r.URL.Query()
	cardID, ticket := q.Get("card"), q.Get("ticket")
	if !clarifyCardIDOK(cardID) {
		clarifyRefuse(w, http.StatusBadRequest, "bad_request")
		return
	}
	state, _ := s.loadFleetState()
	card, ok := fleetTicketCard(state, cardID)
	if !ok {
		clarifyRefuse(w, http.StatusConflict, "card_gone")
		return
	}
	ids := fleetCardTicketIDs(card)
	if len(ids) == 0 {
		clarifyRefuse(w, http.StatusNotFound, "no_ticket")
		return
	}
	if ticket == "" {
		ticket = ids[0]
	} else if !slices.Contains(ids, ticket) {
		clarifyRefuse(w, http.StatusBadRequest, "bad_ticket")
		return
	}
	out := fleetTicketResponse{Card: cardID, Ticket: ticket, Tickets: ids, State: "pending"}
	t := &s.fleet.ticketSum
	t.init()
	res, err, done := t.cache.peek(ticket)
	switch {
	case !done:
		cuPath := clarifyCuPath
		if s.fleet.clarifyCuPath != nil {
			cuPath = s.fleet.clarifyCuPath
		}
		t.start(ticket, cuPath)
	case err == nil || errors.Is(err, errTicketSummaryDegraded):
		out.State, out.Text = "ready", fleetTicketText(res.Content)
	case errors.Is(err, errFleetTicketTimeout):
		out.State, out.Reason = "failed", "timeout"
	default:
		out.State, out.Reason = "failed", "fetch_failed"
	}
	writeJSON(w, http.StatusOK, out)
}
