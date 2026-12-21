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
	k := func(s string) summarizeMemoKeyT { return summarizeMemoKey("claude", "i", []byte(s)) }
	m.put(k("a"), []byte("A"))
	m.put(k("b"), []byte("B"))
	m.put(k("c"), []byte("C"))
	if _, ok := m.get(k("a")); !ok { // a is now the most recently used
		t.Fatal("a missing")
	}
	m.put(k("d"), []byte("D"))
	if _, ok := m.get(k("b")); ok {
		t.Fatal("b, the least recently used, should have gone")
	}
	for _, s := range []string{"a", "c", "d"} {
		if _, ok := m.get(k(s)); !ok {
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

func TestSummarizeLimitIsAFailure(t *testing.T) {
	ctx := context.Background()
	t.Run("exit 0", func(t *testing.T) {
		useSummarizeClock(t)
		claude := stubClaudeSummarize(t, answer(limitFiveHour+"\n", nil))
		out, err := summarize(ctx, ticketSummaryInstruction, []byte("x"))
		if !errors.Is(err, errSummarizerLimit) || out != nil {
			t.Fatalf("got (%q, %v), want errSummarizerLimit", out, err)
		}
		if !strings.Contains(err.Error(), "5-hour limit") {
			t.Errorf("err %q should carry the notice", err)
		}
		mustRetryAfter(t, err, summarizeLimitBackoff)
		if summarizeMemo.len() != 0 || claude.count() != 1 {
			t.Fatalf("memo %d, runs %d", summarizeMemo.len(), claude.count())
		}
	})
	t.Run("non-zero exit", func(t *testing.T) {
		useSummarizeClock(t)
		stubClaudeSummarize(t, answer("", errors.New("exit status 1: "+limitWeekly)))
		_, err := summarize(ctx, ticketSummaryInstruction, []byte("x"))
		if !errors.Is(err, errSummarizerLimit) || !strings.Contains(err.Error(), "weekly limit") {
			t.Fatalf("err = %v, want errSummarizerLimit with the notice", err)
		}
		mustRetryAfter(t, err, summarizeLimitBackoff)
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
	claude := stubClaudeSummarize(t, answer(limitFiveHour, nil))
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
	if wait := summarizeBreaker.blocked("claude", summarizeNow()); wait != 0 {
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
	if _, err := summarize(ctx, ticketSummaryInstruction, []byte("bad")); err == nil {
		t.Fatal("want the failure")
	}
	out, err := summarize(ctx, ticketSummaryInstruction, []byte("good"))
	if err != nil || string(out) != "summary" {
		t.Fatalf("memo hit while blocked: got (%q, %v)", out, err)
	}
	if _, err := summarize(ctx, ticketSummaryInstruction, []byte("other")); !errors.Is(err, errSummarizerBackoff) {
		t.Fatalf("err = %v, want blocked", err)
	}
	if claude.count() != 2 {
		t.Fatalf("runs = %d, want 2", claude.count())
	}
}

func TestSummarizeBreakerIsPerBackend(t *testing.T) {
	useSummarizeClock(t)
	stubClaudeSummarize(t, answer("", errors.New("exit status 1: boom")))
	ctx := context.Background()
	if _, err := summarize(ctx, ticketSummaryInstruction, []byte("x")); err == nil {
		t.Fatal("want the failure")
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
	claude := stubClaudeSummarize(t, answer(limitFiveHour, nil))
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
	f.summary = limitFiveHour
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
	stubClaudeSummarize(t, answer(limitWeekly, nil))
	_, err := summarizeTurns(context.Background(), []transcriptTurn{{Role: "user", Text: "hi"}})
	if !errors.Is(err, errSummarizerLimit) {
		t.Fatalf("err = %v", err)
	}
	mustRetryAfter(t, err, summarizeLimitBackoff)
}
