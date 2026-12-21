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
//     output it gave in the last summarizeMemoMaxAge without running
//     anything. `cu fetch` of an unchanged ticket is byte-identical, so the
//     hourly ticket refresh costs a cu fetch only unless the ticket text
//     changed.
//   - a two-level circuit breaker (summarizerBreaker): one input that keeps
//     failing blocks only itself; failures across distinct inputs, or the
//     CLI's usage-limit notice, block the whole backend. A blocked call is
//     refused (errSummarizerBackoff, with a RetryAfter) without running.
//     Before it, a failed summary was retried every 15 s (the caches'
//     failTTL): at the account's usage limit that was 76,228 rejected calls
//     in a week.
//
// A memo hit is served even while blocked. instruction follows
// claudeSummarizeFunc's rule: always one of this package's fixed constants.
func summarize(ctx context.Context, instruction string, input []byte) ([]byte, error) {
	backend := summaryBackendName(summaryBackendFunc())
	key := summarizeMemoKey(backend, instruction, input)
	started := summarizeNow()
	if out, ok := summarizeMemo.get(key, started); ok {
		return out, nil
	}
	if wait := summarizeBreaker.blocked(backend, key, started); wait > 0 {
		return nil, &retryAfterError{
			err:   fmt.Errorf("%w (%s): next try in %s", errSummarizerBackoff, backend, wait.Round(time.Second)),
			after: wait,
		}
	}
	out, err := summarizeFuncFor(backend)(ctx, instruction, input)
	if err != nil {
		// Only a failed run can be the usage limit: the CLI reports an API
		// error (429 rate_limit included) with a non-zero exit. A zero-exit
		// output is model text, and the model reads untrusted ticket and
		// transcript text that could tell it to print the notice.
		if line := summarizerLimitInError(err); line != "" {
			err = summarizerLimitErr(line)
		}
		if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
			// The caller gave up; says nothing about the backend.
			return nil, err
		}
		kind := summarizeFailGeneric
		switch {
		case errors.Is(err, errSummarizerLimit):
			kind = summarizeFailLimit
		case errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded):
			kind = summarizeFailTimeout
		}
		wait := summarizeBreaker.failure(backend, key, started, summarizeNow(), kind)
		return nil, &retryAfterError{err: err, after: wait}
	}
	summarizeBreaker.success(backend, key, started)
	if len(strings.TrimSpace(string(out))) > 0 {
		summarizeMemo.put(key, out, summarizeNow())
	}
	return out, nil
}

var (
	// errSummarizerBackoff is what summarize returns, without running
	// anything, while the breaker blocks the input or the backend.
	errSummarizerBackoff = errors.New("summarizer paused after failures")
	// errSummarizerLimit marks the CLI's usage-limit notice ("You've hit
	// your 5-hour limit · resets …") in a failed run.
	errSummarizerLimit = errors.New("summarizer at its usage limit")
)

// summarizeNow is the breaker's and the memo's clock. Package-var seam for
// tests.
var summarizeNow = time.Now

// summarizerLimitPrefixes are the openings of the CLI's usage-limit notice,
// straight and typographic apostrophe.
var summarizerLimitPrefixes = []string{"You've hit your", "You\u2019ve hit your"}

// summarizerLimitLine returns the first line of text when text (trimmed)
// opens with "You've hit your" and that line says "limit". "" otherwise.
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
// "exit status N: "). "" when it is not there. Never applied to a
// successful run's output (see summarize).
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

// summarizeBackoff is how long n consecutive failures block, at either
// breaker level.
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

const (
	// summarizeLimitBackoff is the backend block after a usage-limit
	// failure, and the longest block of the schedule.
	summarizeLimitBackoff = 30 * time.Minute
	// summarizeTimeoutBackoffCap caps the block a timeout produces, at both
	// levels: the caller's budget covers more than the summarizer (the
	// ticket one covers cu too, the conversation one is 20 s), so a timeout
	// says little about the backend.
	summarizeTimeoutBackoffCap = 5 * time.Minute
	// summarizeBreakerKeysMax bounds the per-input breaker map.
	summarizeBreakerKeysMax = 512
)

// summarizeFailKind is what summarize's failure was, for the breaker.
type summarizeFailKind int

const (
	summarizeFailGeneric summarizeFailKind = iota
	summarizeFailTimeout
	summarizeFailLimit
)

// summarizerBreaker blocks new runs at two levels. Safe for concurrent use.
//
//   - Per input (the memo key): consecutive failures n of that key block it
//     until the last failure + summarizeBackoff(n). A success of the key
//     clears it. One input that always fails backs off on its own instead
//     of pausing every summary, and is not reset by other inputs' successes.
//   - Per backend: counts the distinct keys that failed since the last
//     success. One key alone gives no backend block; from two on, the
//     block is summarizeBackoff(count). A usage-limit failure blocks the
//     backend summarizeLimitBackoff at once, whatever the count.
//
// One burst is one failure: a failure from a call that started before the
// level's last counted failure does not count again (a limit failure still
// extends the backend block), and a success from such a call clears
// nothing. A block never moves earlier: a later, shorter failure keeps the
// longer block. A timeout's block is capped at summarizeTimeoutBackoffCap.
type summarizerBreaker struct {
	mu       sync.Mutex
	backends map[string]*summarizerBackendState
	keys     map[summarizeMemoKeyT]*summarizerKeyState
}

type summarizerKeyState struct {
	fails       int
	until       time.Time
	lastFailure time.Time // when the last counted failure was recorded
}

type summarizerBackendState struct {
	failedKeys  map[summarizeMemoKeyT]struct{}
	until       time.Time
	lastFailure time.Time // when the last counted failure was recorded
}

// remaining is how long until t from now; 0 when t has passed.
func remaining(t, now time.Time) time.Duration {
	if now.Before(t) {
		return t.Sub(now)
	}
	return 0
}

// later is the later of t and now+d.
func later(t, now time.Time, d time.Duration) time.Time {
	if u := now.Add(d); u.After(t) {
		return u
	}
	return t
}

// blocked is how long a run of key on backend must wait at now, the longer
// of the two levels; 0 when it may start.
func (b *summarizerBreaker) blocked(backend string, key summarizeMemoKeyT, now time.Time) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	var wait time.Duration
	if ks := b.keys[key]; ks != nil {
		wait = remaining(ks.until, now)
	}
	if bs := b.backends[backend]; bs != nil {
		wait = max(wait, remaining(bs.until, now))
	}
	return wait
}

// failure records a failure of key on backend by a run that started at
// started and failed at now, and returns how long that key is now blocked
// (the longer of the two levels).
func (b *summarizerBreaker) failure(backend string, key summarizeMemoKeyT, started, now time.Time, kind summarizeFailKind) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	capped := func(d time.Duration) time.Duration {
		if kind == summarizeFailTimeout {
			return min(d, summarizeTimeoutBackoffCap)
		}
		return d
	}

	ks := b.keys[key]
	if ks == nil {
		b.pruneKeys(now)
		ks = &summarizerKeyState{}
		if b.keys == nil {
			b.keys = make(map[summarizeMemoKeyT]*summarizerKeyState)
		}
		b.keys[key] = ks
	}
	if !started.Before(ks.lastFailure) {
		ks.fails++
		ks.lastFailure = now
		ks.until = later(ks.until, now, capped(summarizeBackoff(ks.fails)))
	}

	if b.backends == nil {
		b.backends = make(map[string]*summarizerBackendState)
	}
	bs := b.backends[backend]
	if bs == nil {
		bs = &summarizerBackendState{failedKeys: make(map[summarizeMemoKeyT]struct{})}
		b.backends[backend] = bs
	}
	if !started.Before(bs.lastFailure) {
		bs.failedKeys[key] = struct{}{}
		bs.lastFailure = now
		if n := len(bs.failedKeys); n >= 2 {
			bs.until = later(bs.until, now, capped(summarizeBackoff(n)))
		}
	}
	if kind == summarizeFailLimit {
		bs.until = later(bs.until, now, summarizeLimitBackoff)
	}
	return max(remaining(ks.until, now), remaining(bs.until, now))
}

// pruneKeys makes room for one more key when the map is full: keys whose
// block has passed go first, then the oldest by last failure. Caller holds
// b.mu.
func (b *summarizerBreaker) pruneKeys(now time.Time) {
	if len(b.keys) < summarizeBreakerKeysMax {
		return
	}
	for k, ks := range b.keys {
		if !now.Before(ks.until) {
			delete(b.keys, k)
		}
	}
	for len(b.keys) >= summarizeBreakerKeysMax {
		var oldest summarizeMemoKeyT
		var oldestAt time.Time
		first := true
		for k, ks := range b.keys {
			if first || ks.lastFailure.Before(oldestAt) {
				oldest, oldestAt, first = k, ks.lastFailure, false
			}
		}
		delete(b.keys, oldest)
	}
}

// success records a successful run of key on backend that started at
// started. It clears each level unless that level counted a failure after
// the run began.
func (b *summarizerBreaker) success(backend string, key summarizeMemoKeyT, started time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ks := b.keys[key]; ks != nil && !started.Before(ks.lastFailure) {
		delete(b.keys, key)
	}
	if bs := b.backends[backend]; bs != nil && !started.Before(bs.lastFailure) {
		delete(b.backends, backend)
	}
}

// reset forgets every failure (tests).
func (b *summarizerBreaker) reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.backends = nil
	b.keys = nil
}

var summarizeBreaker = &summarizerBreaker{}

const (
	// summarizeMemoMax bounds the memo; the least recently used entry goes.
	summarizeMemoMax = 512
	// summarizeMemoMaxAge is how long a memo entry answers. It bounds a
	// wrong entry, such as a limit notice some CLI version prints with
	// exit 0, which summarize takes as model text.
	summarizeMemoMaxAge = 24 * time.Hour
)

type summarizeMemoKeyT [sha256.Size]byte

// summarizeMemoKey hashes what decides a summary's text: the backend, the
// instruction and the input. A NUL separates the parts; neither backend
// names nor the instruction constants hold one. It is also the breaker's
// per-input key.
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
// summarizeMemoKey, each answering for summarizeMemoMaxAge. Safe for
// concurrent use.
type summarizerMemo struct {
	mu      sync.Mutex
	max     int
	order   *list.List // front = most recently used; values are *summarizeMemoEntry
	entries map[summarizeMemoKeyT]*list.Element
}

type summarizeMemoEntry struct {
	key summarizeMemoKeyT
	out []byte
	at  time.Time // when it was stored
}

func newSummarizerMemo(max int) *summarizerMemo {
	return &summarizerMemo{max: max, order: list.New(), entries: make(map[summarizeMemoKeyT]*list.Element)}
}

// get returns key's output; an entry older than summarizeMemoMaxAge at now
// is a miss and is dropped.
func (m *summarizerMemo) get(key summarizeMemoKeyT, now time.Time) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	el, ok := m.entries[key]
	if !ok {
		return nil, false
	}
	e := el.Value.(*summarizeMemoEntry)
	if now.Sub(e.at) > summarizeMemoMaxAge {
		m.order.Remove(el)
		delete(m.entries, key)
		return nil, false
	}
	m.order.MoveToFront(el)
	return append([]byte(nil), e.out...), true
}

func (m *summarizerMemo) put(key summarizeMemoKeyT, out []byte, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out = append([]byte(nil), out...)
	if el, ok := m.entries[key]; ok {
		e := el.Value.(*summarizeMemoEntry)
		e.out, e.at = out, now
		m.order.MoveToFront(el)
		return
	}
	m.entries[key] = m.order.PushFront(&summarizeMemoEntry{key: key, out: out, at: now})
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
