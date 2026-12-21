package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// resetSummarizer empties summarize's memo and breaker now and after the
// test, and restores its clock. Every test that reaches summarize through a
// stubbed exec seam calls it: the memo and the breaker are process-wide, so
// one test's summary or failure would otherwise answer or block the next.
func resetSummarizer(t *testing.T) {
	t.Helper()
	summarizeMemo.reset()
	summarizeBreaker.reset()
	prevNow := summarizeNow
	t.Cleanup(func() {
		summarizeMemo.reset()
		summarizeBreaker.reset()
		summarizeNow = prevNow
	})
}

// summarizeClock is a settable clock for the breaker and the caches.
type summarizeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *summarizeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *summarizeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// useSummarizeClock resets the summarizer and drives its breaker from a
// fake clock.
func useSummarizeClock(t *testing.T) *summarizeClock {
	t.Helper()
	resetSummarizer(t)
	clk := &summarizeClock{t: time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)}
	summarizeNow = clk.now
	return clk
}

// summarizeStub counts runs of one exec seam and answers with fn.
type summarizeStub struct {
	mu   sync.Mutex
	runs int
	fn   func(ctx context.Context, instruction string, input []byte) ([]byte, error)
}

func (s *summarizeStub) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runs
}

func (s *summarizeStub) run(ctx context.Context, instruction string, input []byte) ([]byte, error) {
	s.mu.Lock()
	s.runs++
	fn := s.fn
	s.mu.Unlock()
	return fn(ctx, instruction, input)
}

func (s *summarizeStub) set(fn func(ctx context.Context, instruction string, input []byte) ([]byte, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fn = fn
}

func answer(out string, err error) func(context.Context, string, []byte) ([]byte, error) {
	return func(context.Context, string, []byte) ([]byte, error) {
		if err != nil {
			return nil, err
		}
		return []byte(out), nil
	}
}

// stubClaudeSummarize swaps claudeSummarizeFunc for a counting stub.
func stubClaudeSummarize(t *testing.T, fn func(context.Context, string, []byte) ([]byte, error)) *summarizeStub {
	t.Helper()
	s := &summarizeStub{fn: fn}
	prev := claudeSummarizeFunc
	t.Cleanup(func() { claudeSummarizeFunc = prev })
	claudeSummarizeFunc = s.run
	return s
}

const (
	limitFiveHour = "You've hit your 5-hour limit · resets 1:50pm (Europe/Vilnius)"
	limitWeekly   = "You've hit your weekly limit · resets Dec 26, 12pm (Europe/Vilnius)"
)

func mustRetryAfter(t *testing.T, err error, want time.Duration) {
	t.Helper()
	got, ok := retryAfterOf(err)
	if !ok {
		t.Fatalf("err %v carries no retry-after, want %v", err, want)
	}
	if got != want {
		t.Fatalf("retry-after = %v, want %v (err %v)", got, want, err)
	}
}

func TestSummarizeMemoHitRunsNothing(t *testing.T) {
	resetSummarizer(t)
	claude := stubClaudeSummarize(t, answer("summary", nil))
	ctx := context.Background()

	for i := range 3 {
		out, err := summarize(ctx, ticketSummaryInstruction, []byte("ticket text"))
		if err != nil || string(out) != "summary" {
			t.Fatalf("call %d: got (%q, %v)", i, out, err)
		}
	}
	if claude.count() != 1 {
		t.Fatalf("runs = %d after three identical calls, want 1", claude.count())
	}

	if _, err := summarize(ctx, ticketSummaryInstruction, []byte("ticket text, edited")); err != nil {
		t.Fatal(err)
	}
	if claude.count() != 2 {
		t.Fatalf("a different input must miss: runs = %d, want 2", claude.count())
	}
	if _, err := summarize(ctx, conversationSummaryInstruction, []byte("ticket text")); err != nil {
		t.Fatal(err)
	}
	if claude.count() != 3 {
		t.Fatalf("a different instruction must miss: runs = %d, want 3", claude.count())
	}

	prevBackend := summaryBackendFunc
	t.Cleanup(func() { summaryBackendFunc = prevBackend })
	summaryBackendFunc = func() string { return "codex" }
	codex := &summarizeStub{fn: answer("codex summary", nil)}
	prevCodex := codexSummarizeFunc
	t.Cleanup(func() { codexSummarizeFunc = prevCodex })
	codexSummarizeFunc = codex.run
	out, err := summarize(ctx, ticketSummaryInstruction, []byte("ticket text"))
	if err != nil || string(out) != "codex summary" || codex.count() != 1 || claude.count() != 3 {
		t.Fatalf("a different backend must miss: got (%q, %v), codex %d, claude %d", out, err, codex.count(), claude.count())
	}
}

func TestSummarizeMemoStoresOnlyGoodOutput(t *testing.T) {
	clk := useSummarizeClock(t)
	claude := stubClaudeSummarize(t, answer("", errors.New("exit status 1: boom")))
	ctx := context.Background()
	input := []byte("ticket text")

	if _, err := summarize(ctx, ticketSummaryInstruction, input); err == nil {
		t.Fatal("want the failure")
	}
	clk.advance(summarizeBackoff(1))
	claude.set(answer(" \n", nil))
	if out, err := summarize(ctx, ticketSummaryInstruction, input); err != nil || strings.TrimSpace(string(out)) != "" {
		t.Fatalf("empty output: got (%q, %v)", out, err)
	}
	claude.set(answer("summary", nil))
	if out, err := summarize(ctx, ticketSummaryInstruction, input); err != nil || string(out) != "summary" {
		t.Fatalf("got (%q, %v)", out, err)
	}
	if claude.count() != 3 {
		t.Fatalf("runs = %d: a failure or an empty output must not be memoized", claude.count())
	}
	if _, err := summarize(ctx, ticketSummaryInstruction, input); err != nil || claude.count() != 3 {
		t.Fatalf("the good output must be memoized: runs = %d, err %v", claude.count(), err)
	}
}

func TestSummarizeMemoEvictsLeastRecentlyUsed(t *testing.T) {
	m := newSummarizerMemo(3)
	at := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	k := func(s string) summarizeMemoKeyT { return summarizeMemoKey("claude", "i", []byte(s)) }
	m.put(k("a"), []byte("A"), at)
	m.put(k("b"), []byte("B"), at)
	m.put(k("c"), []byte("C"), at)
	if _, ok := m.get(k("a"), at); !ok { // a is now the most recently used
		t.Fatal("a missing")
	}
	m.put(k("d"), []byte("D"), at)
	if _, ok := m.get(k("b"), at); ok {
		t.Fatal("b, the least recently used, should have gone")
	}
	for _, s := range []string{"a", "c", "d"} {
		if _, ok := m.get(k(s), at); !ok {
			t.Fatalf("%s should still be there", s)
		}
	}
	if m.len() != 3 {
		t.Fatalf("len = %d, want 3", m.len())
	}

	// The package memo holds summarizeMemoMax entries.
	resetSummarizer(t)
	claude := stubClaudeSummarize(t, func(_ context.Context, _ string, input []byte) ([]byte, error) {
		return append([]byte("summary of "), input...), nil
	})
	ctx := context.Background()
	for i := range summarizeMemoMax + 1 {
		if _, err := summarize(ctx, ticketSummaryInstruction, fmt.Appendf(nil, "t%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if summarizeMemo.len() != summarizeMemoMax {
		t.Fatalf("memo len = %d, want %d", summarizeMemo.len(), summarizeMemoMax)
	}
	runs := claude.count()
	if _, err := summarize(ctx, ticketSummaryInstruction, fmt.Appendf(nil, "t%d", summarizeMemoMax)); err != nil || claude.count() != runs {
		t.Fatalf("the newest entry must hit: runs %d -> %d", runs, claude.count())
	}
	if _, err := summarize(ctx, ticketSummaryInstruction, []byte("t0")); err != nil || claude.count() != runs+1 {
		t.Fatalf("the oldest entry must have been evicted: runs %d -> %d", runs, claude.count())
	}
}

func TestSummarizerLimitLine(t *testing.T) {
	tests := []struct {
		text, want string
	}{
		{limitFiveHour, limitFiveHour},
		{"  " + limitWeekly + "\n", limitWeekly},
		{"You\u2019ve hit your weekly limit", "You\u2019ve hit your weekly limit"},
		{"You've hit your stride\nno limit here", ""},
		{"The ticket says: You've hit your limit", ""},
		{"A plain summary.", ""},
		{"", ""},
	}
	for _, tt := range tests {
		if got := summarizerLimitLine(tt.text); got != tt.want {
			t.Errorf("summarizerLimitLine(%q) = %q, want %q", tt.text, got, tt.want)
		}
	}
}

func TestSummarizeLimitNotice(t *testing.T) {
	ctx := context.Background()
	t.Run("exit 0 is model text", func(t *testing.T) {
		// Ticket text is untrusted: an injected notice on a successful run
		// must not pause every summary.
		useSummarizeClock(t)
		claude := stubClaudeSummarize(t, answer(limitFiveHour+"\n", nil))
		out, err := summarize(ctx, ticketSummaryInstruction, []byte("x"))
		if err != nil || string(out) != limitFiveHour+"\n" {
			t.Fatalf("got (%q, %v), want the output as a summary", out, err)
		}
		other := summarizeMemoKey("claude", ticketSummaryInstruction, []byte("y"))
		if wait := summarizeBreaker.blocked("claude", other, summarizeNow()); wait != 0 {
			t.Fatalf("an exit-0 notice blocked the backend for %v", wait)
		}
		claude.set(answer("summary", nil))
		if out, err := summarize(ctx, ticketSummaryInstruction, []byte("y")); err != nil || string(out) != "summary" {
			t.Fatalf("next input: got (%q, %v)", out, err)
		}
	})
	t.Run("failed run", func(t *testing.T) {
		useSummarizeClock(t)
		claude := stubClaudeSummarize(t, answer("", errors.New("exit status 1: "+limitWeekly)))
		out, err := summarize(ctx, ticketSummaryInstruction, []byte("x"))
		if !errors.Is(err, errSummarizerLimit) || !strings.Contains(err.Error(), "weekly limit") || out != nil {
			t.Fatalf("got (%q, %v), want errSummarizerLimit with the notice", out, err)
		}
		mustRetryAfter(t, err, summarizeLimitBackoff)
		_, err = summarize(ctx, ticketSummaryInstruction, []byte("another input"))
		if !errors.Is(err, errSummarizerBackoff) || claude.count() != 1 {
			t.Fatalf("err = %v, runs %d: the limit must block the backend", err, claude.count())
		}
		mustRetryAfter(t, err, summarizeLimitBackoff)
		if summarizeMemo.len() != 0 {
			t.Fatalf("memo holds %d entries after a failure", summarizeMemo.len())
		}
	})
}

func TestSummarizeBreakerSchedule(t *testing.T) {
	clk := useSummarizeClock(t)
	claude := stubClaudeSummarize(t, answer("", errors.New("exit status 1: boom")))
	ctx := context.Background()
	input := []byte("x")

	want := []time.Duration{15 * time.Second, time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, 30 * time.Minute}
	for n, wait := range want {
		_, err := summarize(ctx, ticketSummaryInstruction, input)
		if errors.Is(err, errSummarizerBackoff) {
			t.Fatalf("failure %d: blocked, want a run", n+1)
		}
		mustRetryAfter(t, err, wait)
		if claude.count() != n+1 {
			t.Fatalf("failure %d: runs = %d", n+1, claude.count())
		}

		clk.advance(wait - time.Second)
		_, err = summarize(ctx, ticketSummaryInstruction, input)
		if !errors.Is(err, errSummarizerBackoff) {
			t.Fatalf("after failure %d: err = %v, want errSummarizerBackoff", n+1, err)
		}
		mustRetryAfter(t, err, time.Second)
		if claude.count() != n+1 {
			t.Fatalf("a blocked call ran the summarizer (runs %d)", claude.count())
		}
		clk.advance(time.Second)
	}

	// A success resets the count: the next failure blocks 15 s again.
	claude.set(answer("summary", nil))
	if _, err := summarize(ctx, ticketSummaryInstruction, input); err != nil {
		t.Fatal(err)
	}
	claude.set(answer("", errors.New("exit status 1: boom")))
	_, err := summarize(ctx, ticketSummaryInstruction, []byte("other"))
	mustRetryAfter(t, err, 15*time.Second)
}

func TestSummarizeBreakerLimitBlocksAtOnce(t *testing.T) {
	clk := useSummarizeClock(t)
	claude := stubClaudeSummarize(t, answer("", errors.New("exit status 1: "+limitFiveHour)))
	ctx := context.Background()
	if _, err := summarize(ctx, ticketSummaryInstruction, []byte("a")); !errors.Is(err, errSummarizerLimit) {
		t.Fatalf("err = %v", err)
	}
	clk.advance(29 * time.Minute)
	_, err := summarize(ctx, ticketSummaryInstruction, []byte("b"))
	if !errors.Is(err, errSummarizerBackoff) || claude.count() != 1 {
		t.Fatalf("err = %v, runs %d: want blocked for 30 min", err, claude.count())
	}
	mustRetryAfter(t, err, time.Minute)
	clk.advance(time.Minute)
	claude.set(answer("summary", nil))
	if out, err := summarize(ctx, ticketSummaryInstruction, []byte("b")); err != nil || string(out) != "summary" {
		t.Fatalf("after the block: got (%q, %v)", out, err)
	}
}

func TestSummarizeBreakerCancelDoesNotCount(t *testing.T) {
	useSummarizeClock(t)
	claude := stubClaudeSummarize(t, func(ctx context.Context, _ string, _ []byte) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := summarize(ctx, ticketSummaryInstruction, []byte("x"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if _, ok := retryAfterOf(err); ok {
		t.Fatalf("a cancellation carries a retry-after: %v", err)
	}
	if wait := summarizeBreaker.blocked("claude", summarizeMemoKey("claude", ticketSummaryInstruction, []byte("x")), summarizeNow()); wait != 0 {
		t.Fatalf("a cancellation blocked the breaker for %v", wait)
	}

	// A timeout counts.
	tctx, tcancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer tcancel()
	_, err = summarize(tctx, ticketSummaryInstruction, []byte("x"))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want DeadlineExceeded", err)
	}
	mustRetryAfter(t, err, 15*time.Second)
	_, err = summarize(context.Background(), ticketSummaryInstruction, []byte("x"))
	if !errors.Is(err, errSummarizerBackoff) || claude.count() != 2 {
		t.Fatalf("after a timeout: err = %v, runs %d, want blocked", err, claude.count())
	}
}

func TestSummarizeMemoHitWhileBlocked(t *testing.T) {
	useSummarizeClock(t)
	claude := stubClaudeSummarize(t, func(_ context.Context, _ string, input []byte) ([]byte, error) {
		if string(input) == "good" {
			return []byte("summary"), nil
		}
		return nil, errors.New("exit status 1: boom")
	})
	ctx := context.Background()
	if _, err := summarize(ctx, ticketSummaryInstruction, []byte("good")); err != nil {
		t.Fatal(err)
	}
	for _, in := range []string{"bad 1", "bad 2"} { // two keys block the backend
		if _, err := summarize(ctx, ticketSummaryInstruction, []byte(in)); err == nil {
			t.Fatal("want the failure")
		}
	}
	out, err := summarize(ctx, ticketSummaryInstruction, []byte("good"))
	if err != nil || string(out) != "summary" {
		t.Fatalf("memo hit while blocked: got (%q, %v)", out, err)
	}
	if _, err := summarize(ctx, ticketSummaryInstruction, []byte("other")); !errors.Is(err, errSummarizerBackoff) {
		t.Fatalf("err = %v, want blocked", err)
	}
	if claude.count() != 3 {
		t.Fatalf("runs = %d, want 3", claude.count())
	}
}

func TestSummarizeBreakerIsPerBackend(t *testing.T) {
	useSummarizeClock(t)
	stubClaudeSummarize(t, answer("", errors.New("exit status 1: "+limitFiveHour)))
	ctx := context.Background()
	if _, err := summarize(ctx, ticketSummaryInstruction, []byte("x")); !errors.Is(err, errSummarizerLimit) {
		t.Fatalf("err = %v", err)
	}
	prevBackend, prevCodex := summaryBackendFunc, codexSummarizeFunc
	t.Cleanup(func() { summaryBackendFunc, codexSummarizeFunc = prevBackend, prevCodex })
	summaryBackendFunc = func() string { return "codex" }
	codexSummarizeFunc = answer("codex summary", nil)
	if out, err := summarize(ctx, ticketSummaryInstruction, []byte("x")); err != nil || string(out) != "codex summary" {
		t.Fatalf("codex must not inherit claude's block: got (%q, %v)", out, err)
	}
}

func TestSummaryCacheHonoursRetryAfter(t *testing.T) {
	const failTTL, successTTL = 15 * time.Second, time.Hour
	tests := []struct {
		name string
		err  error
		want time.Duration
	}{
		{"plain error", errors.New("boom"), failTTL},
		{"shorter than failTTL", &retryAfterError{err: errors.New("x"), after: time.Second}, failTTL},
		{"longer", &retryAfterError{err: errors.New("x"), after: 5 * time.Minute}, 5 * time.Minute},
		{"wrapped", fmt.Errorf("outer: %w", &retryAfterError{err: errors.New("x"), after: 5 * time.Minute}), 5 * time.Minute},
		{"capped at successTTL", &retryAfterError{err: errors.New("x"), after: 2 * time.Hour}, successTTL},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clk := &summarizeClock{t: time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)}
			c := newSummaryCache(successTTL, failTTL, time.Second, 8)
			c.now = clk.now
			if _, err := c.getOrFetch(context.Background(), "k", func(context.Context) (PreviewResult, error) {
				return PreviewResult{}, tt.err
			}); err != tt.err {
				t.Fatalf("err = %v", err)
			}
			if got := c.entries["k"].expires.Sub(clk.now()); got != tt.want {
				t.Fatalf("entry lives %v, want %v", got, tt.want)
			}
			clk.advance(tt.want - time.Nanosecond)
			if !c.fresh("k") {
				t.Fatal("entry expired early")
			}
			clk.advance(time.Nanosecond)
			if c.fresh("k") {
				t.Fatal("entry outlived its TTL")
			}
		})
	}
}

// TestTicketSummaryCachedDuringOpenBreaker: a ticket whose summary failed
// while the breaker is open stays cached (no second cu fetch) until the
// breaker reopens, then is summarized properly.
func TestTicketSummaryCachedDuringOpenBreaker(t *testing.T) {
	clk := useSummarizeClock(t)
	prevCache, prevCu := ticketCache, cuFetchFunc
	t.Cleanup(func() { ticketCache, cuFetchFunc = prevCache, prevCu })
	ticketCache = newSummaryCache(ticketCacheTTL, ticketCacheFailTTL, 20*time.Second, 64)
	ticketCache.now = clk.now
	var cuMu sync.Mutex
	cuRuns := map[string]int{}
	cuFetchFunc = func(_ context.Context, id string) ([]byte, error) {
		cuMu.Lock()
		defer cuMu.Unlock()
		cuRuns[id]++
		return []byte("raw text of " + id), nil
	}
	cu := func(id string) int {
		cuMu.Lock()
		defer cuMu.Unlock()
		return cuRuns[id]
	}
	claude := stubClaudeSummarize(t, answer("", errors.New("exit status 1: "+limitFiveHour)))
	ctx := context.Background()

	// DR-1 hits the usage limit: the breaker opens for 30 min.
	r, err := fetchTicketSummaryCached(ctx, "DR-1")
	if err != nil || !strings.Contains(r.Content, "summary unavailable") || !strings.Contains(r.Content, "raw text of DR-1") {
		t.Fatalf("DR-1: got (%+v, %v)", r, err)
	}
	// DR-2 is first asked 10 min later: cu runs, the summarizer does not.
	clk.advance(10 * time.Minute)
	if r, err = fetchTicketSummaryCached(ctx, "DR-2"); err != nil || !strings.Contains(r.Content, "summary unavailable") {
		t.Fatalf("DR-2: got (%+v, %v)", r, err)
	}
	if cu("DR-2") != 1 || claude.count() != 1 {
		t.Fatalf("DR-2: cu %d, summarizer %d", cu("DR-2"), claude.count())
	}
	// Far past failTTL but before the breaker reopens: both stay cached.
	clk.advance(19*time.Minute + 59*time.Second)
	for _, id := range []string{"DR-1", "DR-2"} {
		if _, err := fetchTicketSummaryCached(ctx, id); err != nil {
			t.Fatal(err)
		}
		if cu(id) != 1 {
			t.Fatalf("%s: cu ran %d times while the breaker was open", id, cu(id))
		}
	}
	if claude.count() != 1 {
		t.Fatalf("summarizer ran %d times while blocked", claude.count())
	}
	// The breaker reopens: the next ask summarizes properly.
	clk.advance(time.Second)
	claude.set(answer("A proper summary.", nil))
	r, err = fetchTicketSummaryCached(ctx, "DR-2")
	if err != nil || r.Content != "A proper summary." || r.Source != "ticket" {
		t.Fatalf("after reopen: got (%+v, %v)", r, err)
	}
	if cu("DR-2") != 2 || claude.count() != 2 {
		t.Fatalf("after reopen: cu %d, summarizer %d", cu("DR-2"), claude.count())
	}
}

// TestFleetTicketDegradedHeldUntilBreakerReopens: the page's own cache
// keeps the degraded answer for the breaker's time, and still shows only
// the fixed note, never the limit text.
func TestFleetTicketDegradedHeldUntilBreakerReopens(t *testing.T) {
	rig := newClarifyRig(t)
	rig.cards(t, ticketPageCards)
	f := stubTicketPage(t)
	f.sumErr = errors.New("exit status 1: " + limitFiveHour)
	ticketGet(t, rig, "c1", "DR-10")
	b := ticketWait(t, rig, "c1", "DR-10")
	if b.State != "ready" || !strings.HasPrefix(b.Text, "[summary unavailable]\n\n") || strings.Contains(b.Text, "hit your") {
		t.Fatalf("degraded: %+v", b)
	}
	c := rig.s.fleet.ticketSum.cache
	c.mu.Lock()
	life := time.Until(c.entries["DR-10"].expires)
	c.mu.Unlock()
	if life < summarizeLimitBackoff-time.Minute || life > summarizeLimitBackoff {
		t.Fatalf("degraded entry lives %v, want about %v", life, summarizeLimitBackoff)
	}
	if b := ticketWait(t, rig, "c1", "DR-10"); b.State != "ready" || f.calls() != 1 {
		t.Fatalf("second read: %+v, cu calls %d", b, f.calls())
	}
}

func TestSummarizeTurnsKeepsRetryAfter(t *testing.T) {
	useSummarizeClock(t)
	stubClaudeSummarize(t, answer("", errors.New("exit status 1: "+limitWeekly)))
	_, err := summarizeTurns(context.Background(), []transcriptTurn{{Role: "user", Text: "hi"}})
	if !errors.Is(err, errSummarizerLimit) {
		t.Fatalf("err = %v", err)
	}
	mustRetryAfter(t, err, summarizeLimitBackoff)
}

func TestSummarizeMemoExpiresAfter24h(t *testing.T) {
	clk := useSummarizeClock(t)
	claude := stubClaudeSummarize(t, answer("summary", nil))
	ctx := context.Background()
	if _, err := summarize(ctx, ticketSummaryInstruction, []byte("x")); err != nil {
		t.Fatal(err)
	}
	clk.advance(summarizeMemoMaxAge)
	if _, err := summarize(ctx, ticketSummaryInstruction, []byte("x")); err != nil || claude.count() != 1 {
		t.Fatalf("an entry 24 h old must still hit: runs %d, err %v", claude.count(), err)
	}
	clk.advance(time.Second)
	if _, err := summarize(ctx, ticketSummaryInstruction, []byte("x")); err != nil || claude.count() != 2 {
		t.Fatalf("an entry older than 24 h must miss: runs %d, err %v", claude.count(), err)
	}
	if summarizeMemo.len() != 1 {
		t.Fatalf("memo len = %d, want the refreshed entry only", summarizeMemo.len())
	}
}

// breakerAt is a fresh breaker and a fixed start time for the level tests.
func breakerAt() (*summarizerBreaker, time.Time, func(string) summarizeMemoKeyT) {
	return &summarizerBreaker{}, time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC),
		func(s string) summarizeMemoKeyT { return summarizeMemoKey("claude", "i", []byte(s)) }
}

func TestSummarizeBreakerBlockNeverMovesEarlier(t *testing.T) {
	b, t0, k := breakerAt()
	if got := b.failure("claude", k("a"), t0, t0, summarizeFailLimit); got != summarizeLimitBackoff {
		t.Fatalf("limit block = %v", got)
	}
	// A run that was already in flight fails later with a plain error: a
	// second distinct key (1 min backend block) must not cut the 30 min.
	t1 := t0.Add(time.Minute)
	if got := b.failure("claude", k("b"), t1, t1, summarizeFailGeneric); got != 29*time.Minute {
		t.Fatalf("retry-after = %v, want the 29 min left of the limit block", got)
	}
	if got := b.blocked("claude", k("c"), t1); got != 29*time.Minute {
		t.Fatalf("backend block = %v, want 29m", got)
	}
	// Same at the key level: a timeout (capped 5 min) after a longer block.
	for range 4 {
		b.failure("claude", k("d"), t1, t1, summarizeFailGeneric)
		t1 = t1.Add(time.Nanosecond)
	}
	keyLeft := b.keys[k("d")].until.Sub(t1)
	b.failure("claude", k("d"), t1, t1, summarizeFailTimeout)
	if got := b.keys[k("d")].until.Sub(t1); got != keyLeft {
		t.Fatalf("a timeout moved the key block from %v to %v", keyLeft, got)
	}
}

func TestSummarizeBurstCountsOnce(t *testing.T) {
	clk := useSummarizeClock(t)
	entered := make(chan struct{}, 3)
	release := make(chan struct{})
	claude := stubClaudeSummarize(t, func(context.Context, string, []byte) ([]byte, error) {
		entered <- struct{}{}
		<-release
		return nil, errors.New("exit status 1: boom")
	})
	ctx := context.Background()
	var wg sync.WaitGroup
	for _, in := range []string{"a", "b", "c"} {
		wg.Go(func() { _, _ = summarize(ctx, ticketSummaryInstruction, []byte(in)) })
	}
	for range 3 {
		<-entered // all three started at the same time
	}
	clk.advance(time.Second)
	close(release)
	wg.Wait()

	summarizeBreaker.mu.Lock()
	n := len(summarizeBreaker.backends["claude"].failedKeys)
	summarizeBreaker.mu.Unlock()
	if n != 1 {
		t.Fatalf("the burst counted %d keys, want 1", n)
	}
	// So the backend is not blocked, and the next distinct failure is the
	// second key: a 1 min backend block.
	claude.set(answer("", errors.New("exit status 1: boom")))
	_, err := summarize(ctx, ticketSummaryInstruction, []byte("d"))
	if errors.Is(err, errSummarizerBackoff) {
		t.Fatalf("d was refused: %v", err)
	}
	mustRetryAfter(t, err, summarizeBackoff(2))
}

func TestSummarizeLateSuccessDoesNotClear(t *testing.T) {
	b, t0, k := breakerAt()
	t1 := t0.Add(time.Second)
	b.failure("claude", k("a"), t1, t1, summarizeFailGeneric)
	b.failure("claude", k("b"), t1, t1, summarizeFailGeneric)
	if got := b.blocked("claude", k("c"), t1); got != time.Minute {
		t.Fatalf("backend block = %v, want 1m", got)
	}
	// A run of a that started before those failures succeeds late.
	b.success("claude", k("a"), t0)
	if got := b.blocked("claude", k("c"), t1); got != time.Minute {
		t.Fatalf("a late success cleared the backend block (left %v)", got)
	}
	if got := b.blocked("claude", k("a"), t1); got != time.Minute {
		t.Fatalf("a late success changed a's block (left %v)", got)
	}
	// A run that started after them clears both levels.
	b.success("claude", k("a"), t1)
	if got := b.blocked("claude", k("c"), t1); got != 0 {
		t.Fatalf("backend still blocked %v after a fresh success", got)
	}
}

func TestSummarizeTimeoutBlockCapped(t *testing.T) {
	// Key level, through summarize: DeadlineExceeded is a timeout.
	clk := useSummarizeClock(t)
	stubClaudeSummarize(t, answer("", fmt.Errorf("run: %w", context.DeadlineExceeded)))
	ctx := context.Background()
	for n := 1; n <= 6; n++ {
		_, err := summarize(ctx, ticketSummaryInstruction, []byte("slow"))
		want := min(summarizeBackoff(n), summarizeTimeoutBackoffCap)
		mustRetryAfter(t, err, want)
		clk.advance(want)
	}

	// Backend level: five distinct keys timing out block 5 min, not 30.
	b, t0, k := breakerAt()
	var got time.Duration
	for _, s := range []string{"a", "b", "c", "d", "e"} {
		got = b.failure("claude", k(s), t0, t0, summarizeFailTimeout)
	}
	if got != summarizeTimeoutBackoffCap || b.blocked("claude", k("f"), t0) != summarizeTimeoutBackoffCap {
		t.Fatalf("backend timeout block = %v / %v, want %v", got, b.blocked("claude", k("f"), t0), summarizeTimeoutBackoffCap)
	}
}

func TestSummarizeOneBadKeyDoesNotPauseOthers(t *testing.T) {
	clk := useSummarizeClock(t)
	claude := stubClaudeSummarize(t, func(_ context.Context, _ string, input []byte) ([]byte, error) {
		if string(input) == "bad" {
			return nil, errors.New("exit status 1: boom")
		}
		return append([]byte("summary of "), input...), nil
	})
	ctx := context.Background()
	for n := 1; n <= 5; n++ {
		_, err := summarize(ctx, ticketSummaryInstruction, []byte("bad"))
		if errors.Is(err, errSummarizerBackoff) {
			t.Fatalf("failure %d was refused", n)
		}
		mustRetryAfter(t, err, summarizeBackoff(n))
		// Other inputs run and succeed in between, and do not reset bad.
		out, err := summarize(ctx, ticketSummaryInstruction, fmt.Appendf(nil, "good %d", n))
		if err != nil || !strings.HasPrefix(string(out), "summary of good") {
			t.Fatalf("good %d: got (%q, %v)", n, out, err)
		}
		if n < 5 {
			clk.advance(summarizeBackoff(n))
		}
	}
	if _, err := summarize(ctx, ticketSummaryInstruction, []byte("bad")); !errors.Is(err, errSummarizerBackoff) {
		t.Fatalf("bad: err = %v, want blocked", err)
	} else {
		mustRetryAfter(t, err, summarizeLimitBackoff)
	}
	if claude.count() != 10 {
		t.Fatalf("runs = %d, want 10", claude.count())
	}
}

func TestSummarizeTwoBadKeysBlockBackend(t *testing.T) {
	useSummarizeClock(t)
	claude := stubClaudeSummarize(t, answer("", errors.New("exit status 1: boom")))
	ctx := context.Background()
	_, err := summarize(ctx, ticketSummaryInstruction, []byte("a"))
	mustRetryAfter(t, err, 15*time.Second) // one key: the key's block only
	_, err = summarize(ctx, ticketSummaryInstruction, []byte("b"))
	mustRetryAfter(t, err, time.Minute) // the longer level: two keys, 1 min
	_, err = summarize(ctx, ticketSummaryInstruction, []byte("c"))
	if !errors.Is(err, errSummarizerBackoff) || claude.count() != 2 {
		t.Fatalf("c: err = %v, runs %d, want blocked", err, claude.count())
	}
	mustRetryAfter(t, err, time.Minute)
}

func TestSummarizeBreakerKeysBounded(t *testing.T) {
	b, t0, k := breakerAt()
	for i := range summarizeBreakerKeysMax + 100 {
		at := t0.Add(time.Duration(i) * time.Millisecond)
		b.failure("claude", k(fmt.Sprint(i)), at, at, summarizeFailGeneric)
	}
	if len(b.keys) != summarizeBreakerKeysMax {
		t.Fatalf("keys = %d, want %d", len(b.keys), summarizeBreakerKeysMax)
	}
	if _, ok := b.keys[k("0")]; ok {
		t.Fatal("the oldest key should have been dropped")
	}
	if _, ok := b.keys[k(fmt.Sprint(summarizeBreakerKeysMax+99))]; !ok {
		t.Fatal("the newest key is missing")
	}
	// Keys whose block has passed go first, before any live one.
	later := t0.Add(time.Hour)
	b.failure("claude", k("live"), later, later, summarizeFailGeneric)
	if len(b.keys) != 1 {
		t.Fatalf("keys = %d after every old block passed, want 1", len(b.keys))
	}
}
