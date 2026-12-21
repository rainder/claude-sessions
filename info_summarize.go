package main

import (
	"container/list"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// summarize is the one entry point for every summarizer call (ticket
// summary, FLEET ticket page, conversation summary). It runs the configured
// backend's exec seam (resolveSummarizeFunc) behind two guards:
//
//   - a content memo: the same (backend, instruction, input) returns the
//     output it gave before without running anything. `cu fetch` of an
//     unchanged ticket is byte-identical, so the hourly ticket refresh costs
//     a cu fetch only unless the ticket text changed.
//   - a circuit breaker per backend: after a failure, new runs are refused
//     (errSummarizerBackoff, with a RetryAfter) until the backoff passes.
//     Before it, a failed summary was retried every 15 s (the caches'
//     failTTL): at the account's usage limit that was 76,228 rejected calls
//     in a week.
//
// A memo hit is served even while the breaker blocks. instruction follows
// claudeSummarizeFunc's rule: always one of this package's fixed constants.
func summarize(ctx context.Context, instruction string, input []byte) ([]byte, error) {
	backend := summaryBackendName(summaryBackendFunc())
	key := summarizeMemoKey(backend, instruction, input)
	if out, ok := summarizeMemo.get(key); ok {
		return out, nil
	}
	if wait := summarizeBreaker.blocked(backend, summarizeNow()); wait > 0 {
		return nil, &retryAfterError{
			err:   fmt.Errorf("%w (%s): next try in %s", errSummarizerBackoff, backend, wait.Round(time.Second)),
			after: wait,
		}
	}
	out, err := summarizeFuncFor(backend)(ctx, instruction, input)
	if err == nil {
		if line := summarizerLimitLine(string(out)); line != "" {
			err = summarizerLimitErr(line)
		}
	} else if line := summarizerLimitInError(err); line != "" {
		err = summarizerLimitErr(line)
	}
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
			// The caller gave up; says nothing about the backend.
			return nil, err
		}
		wait := summarizeBreaker.failure(backend, summarizeNow(), errors.Is(err, errSummarizerLimit))
		return nil, &retryAfterError{err: err, after: wait}
	}
	summarizeBreaker.success(backend)
	if len(strings.TrimSpace(string(out))) > 0 {
		summarizeMemo.put(key, out)
	}
	return out, nil
}

var (
	// errSummarizerBackoff is what summarize returns, without running
	// anything, while the breaker blocks the backend.
	errSummarizerBackoff = errors.New("summarizer paused after failures")
	// errSummarizerLimit marks the CLI's usage-limit notice ("You've hit
	// your 5-hour limit · resets …"): never a summary, whatever the exit
	// code.
	errSummarizerLimit = errors.New("summarizer at its usage limit")
)

// summarizeNow is the breaker's clock. Package-var seam for tests.
var summarizeNow = time.Now

// summarizerLimitPrefixes are the openings of the CLI's usage-limit notice,
// straight and typographic apostrophe.
var summarizerLimitPrefixes = []string{"You've hit your", "You\u2019ve hit your"}

// summarizerLimitLine returns the first line of text when text (trimmed)
// is the CLI's usage-limit notice: it opens with "You've hit your" and its
// first line says "limit". "" otherwise.
func summarizerLimitLine(text string) string {
	t := strings.TrimSpace(text)
	for _, p := range summarizerLimitPrefixes {
		if !strings.HasPrefix(t, p) {
			continue
		}
		line, _, _ := strings.Cut(t, "\n")
		if strings.Contains(line, "limit") {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

// summarizerLimitInError finds the usage-limit notice inside a failed
// run's error text (wrapExecErr appends the CLI's first stdout line after
// "exit status N: "). "" when it is not there.
func summarizerLimitInError(err error) string {
	msg := err.Error()
	for _, p := range summarizerLimitPrefixes {
		if i := strings.Index(msg, p); i >= 0 {
			if line := summarizerLimitLine(msg[i:]); line != "" {
				return line
			}
		}
	}
	return ""
}

// summarizerLimitErr is errSummarizerLimit with the notice's line, which
// is untrusted subprocess output and so sanitized like wrapExecErr's.
func summarizerLimitErr(line string) error {
	return fmt.Errorf("%w: %s", errSummarizerLimit, sanitizeTerminalText(truncBytesHead(line, 200)))
}

// summarizeBackoff is how long n consecutive failures block the backend.
func summarizeBackoff(n int) time.Duration {
	switch {
	case n <= 1:
		return 15 * time.Second
	case n == 2:
		return time.Minute
	case n == 3:
		return 5 * time.Minute
	case n == 4:
		return 15 * time.Minute
	default:
		return summarizeLimitBackoff
	}
}

// summarizeLimitBackoff is the block after a usage-limit failure, and the
// longest block of the schedule.
const summarizeLimitBackoff = 30 * time.Minute

// summarizerBreaker counts consecutive failures per backend name and blocks
// new runs until the last failure plus summarizeBackoff(n). A success
// resets it. Safe for concurrent use.
type summarizerBreaker struct {
	mu    sync.Mutex
	state map[string]*summarizerBreakerState
}

type summarizerBreakerState struct {
	fails int
	until time.Time
}

// blocked is how long backend stays blocked at now; 0 when a run may start.
func (b *summarizerBreaker) blocked(backend string, now time.Time) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.state[backend]
	if s == nil || !now.Before(s.until) {
		return 0
	}
	return s.until.Sub(now)
}

// failure records one failure at now and returns how long backend is now
// blocked. A usage-limit failure blocks summarizeLimitBackoff at once.
func (b *summarizerBreaker) failure(backend string, now time.Time, limit bool) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == nil {
		b.state = make(map[string]*summarizerBreakerState)
	}
	s := b.state[backend]
	if s == nil {
		s = &summarizerBreakerState{}
		b.state[backend] = s
	}
	s.fails++
	wait := summarizeBackoff(s.fails)
	if limit {
		wait = summarizeLimitBackoff
	}
	s.until = now.Add(wait)
	return wait
}

// success resets backend's failure count.
func (b *summarizerBreaker) success(backend string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.state, backend)
}

// reset forgets every backend's failures (tests).
func (b *summarizerBreaker) reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state = nil
}

var summarizeBreaker = &summarizerBreaker{}

// summarizeMemoMax bounds the memo; the least recently used entry goes.
const summarizeMemoMax = 512

type summarizeMemoKeyT [sha256.Size]byte

// summarizeMemoKey hashes what decides a summary's text: the backend, the
// instruction and the input. A NUL separates the parts; neither backend
// names nor the instruction constants hold one.
func summarizeMemoKey(backend, instruction string, input []byte) summarizeMemoKeyT {
	h := sha256.New()
	h.Write([]byte(backend))
	h.Write([]byte{0})
	h.Write([]byte(instruction))
	h.Write([]byte{0})
	h.Write(input)
	var k summarizeMemoKeyT
	h.Sum(k[:0])
	return k
}

// summarizerMemo is a bounded in-memory LRU of successful summaries by
// summarizeMemoKey. Safe for concurrent use. It lives as long as the
// process; a summary keyed by its exact input never goes stale.
type summarizerMemo struct {
	mu      sync.Mutex
	max     int
	order   *list.List // front = most recently used; values are *summarizeMemoEntry
	entries map[summarizeMemoKeyT]*list.Element
}

type summarizeMemoEntry struct {
	key summarizeMemoKeyT
	out []byte
}

func newSummarizerMemo(max int) *summarizerMemo {
	return &summarizerMemo{max: max, order: list.New(), entries: make(map[summarizeMemoKeyT]*list.Element)}
}

func (m *summarizerMemo) get(key summarizeMemoKeyT) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	el, ok := m.entries[key]
	if !ok {
		return nil, false
	}
	m.order.MoveToFront(el)
	return append([]byte(nil), el.Value.(*summarizeMemoEntry).out...), true
}

func (m *summarizerMemo) put(key summarizeMemoKeyT, out []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out = append([]byte(nil), out...)
	if el, ok := m.entries[key]; ok {
		el.Value.(*summarizeMemoEntry).out = out
		m.order.MoveToFront(el)
		return
	}
	m.entries[key] = m.order.PushFront(&summarizeMemoEntry{key: key, out: out})
	for m.order.Len() > m.max {
		last := m.order.Back()
		m.order.Remove(last)
		delete(m.entries, last.Value.(*summarizeMemoEntry).key)
	}
}

func (m *summarizerMemo) len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.order.Len()
}

// reset empties the memo (tests).
func (m *summarizerMemo) reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.order.Init()
	m.entries = make(map[summarizeMemoKeyT]*list.Element)
}

var summarizeMemo = newSummarizerMemo(summarizeMemoMax)
