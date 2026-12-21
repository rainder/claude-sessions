package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

// summaryCacheEntry holds one in-flight-or-completed fetch. done is closed
// once fetch returns; a caller that arrives before that selects on it,
// joining the same flight rather than starting a second one.
type summaryCacheEntry struct {
	result  PreviewResult
	err     error
	expires time.Time
	done    chan struct{}
}

// summaryCache is a small single-flight + TTL + bounded-size cache, modeled on
// the same claim/join/publish GetOrFetch *shape* spawnDedupe uses, not reused
// literally — a key space like "accounts this host holds a snapshot for" is
// small enough to need no size bound; this cache's key spaces (ticket ids, and
// (host,session,mtime,size) tuples) are not, so eviction-over-capacity is new
// logic here.
//
// The underlying fetch always runs to its own bounded completion,
// independent of any individual caller's context — ctx here only bounds how
// long THIS caller waits to join, not the flight's lifetime. This means a
// caller that cancels while it happens to be the one that started the
// fetch does not abort the underlying subprocess; the fetch keeps running,
// bounded by whatever timeout its own closure applies (e.g.
// infoDialogTimeout), to finish populating the cache for the next lookup.
// This is an intentional "narrow the race, don't guess" tradeoff, the same
// shape CLAUDE.md documents for this repo's kill/migrate preconditions —
// not a leak, since it always terminates and its result is useful.
type summaryCache struct {
	mu           sync.Mutex
	entries      map[string]*summaryCacheEntry
	successTTL   time.Duration
	failTTL      time.Duration
	fetchTimeout time.Duration
	max          int
	// now is the cache's clock: time.Now, swapped by tests.
	now func() time.Time
}

// retryAfterError is a failure that knows how long until a retry could
// help: summarize (info_summarize.go) returns one for every failed run but a
// cancellation, and for a run its breaker refuses. getOrFetch keeps a failed entry that long
// (at least failTTL, at most successTTL), so an open breaker is not probed
// again every failTTL by a cu fetch that cannot be summarized anyway.
type retryAfterError struct {
	err   error
	after time.Duration
}

func (e *retryAfterError) Error() string { return e.err.Error() }
func (e *retryAfterError) Unwrap() error { return e.err }

// RetryAfter is how long until a retry could succeed.
func (e *retryAfterError) RetryAfter() time.Duration { return e.after }

// retryAfterOf finds a retryAfterError anywhere in err's chain.
func retryAfterOf(err error) (time.Duration, bool) {
	var ra *retryAfterError
	if errors.As(err, &ra) {
		return ra.after, true
	}
	return 0, false
}

// withRetryAfter wraps err with the retry-after that cause carries, if any:
// a caller that turns a summarizer failure into its own error (the ticket
// paths' errTicketSummaryDegraded) keeps the breaker's time.
func withRetryAfter(err, cause error) error {
	if d, ok := retryAfterOf(cause); ok {
		return &retryAfterError{err: err, after: d}
	}
	return err
}

// failExpiry is how long a failed entry stays: failTTL, or the error's
// retry-after when longer, capped at successTTL.
func (c *summaryCache) failExpiry(err error) time.Duration {
	ttl := c.failTTL
	if d, ok := retryAfterOf(err); ok && d > ttl {
		ttl = min(d, c.successTTL)
	}
	return ttl
}

func newSummaryCache(successTTL, failTTL, fetchTimeout time.Duration, max int) *summaryCache {
	return &summaryCache{
		entries:      make(map[string]*summaryCacheEntry),
		successTTL:   successTTL,
		failTTL:      failTTL,
		fetchTimeout: fetchTimeout,
		max:          max,
		now:          time.Now,
	}
}

func (c *summaryCache) getOrFetch(ctx context.Context, key string, fetch func(context.Context) (PreviewResult, error)) (PreviewResult, error) {
	c.mu.Lock()
	if e, ok := c.entries[key]; ok {
		// An in-flight entry (done not yet closed) has a zero-value expires
		// — it hasn't finished, so there's nothing to compare against a TTL
		// yet — and must always be joined rather than mistaken for expired.
		inFlight := false
		select {
		case <-e.done:
		default:
			inFlight = true
		}
		if inFlight || c.now().Before(e.expires) {
			c.mu.Unlock()
			select {
			case <-e.done:
				return e.result, e.err
			case <-ctx.Done():
				return PreviewResult{}, ctx.Err()
			}
		}
		delete(c.entries, key)
	}
	e := &summaryCacheEntry{done: make(chan struct{})}
	c.entries[key] = e
	c.prune()
	c.mu.Unlock()

	// The fetch runs under a context this cache owns — bounded by
	// fetchTimeout — never the initiating caller's ctx. A caller that
	// closes (e.g. a dialog cancels its own ctx) must never kill the
	// shared flight out from under a different caller who joined it.
	func() {
		defer func() {
			if r := recover(); r != nil {
				// A panicking fetch must still publish, or every joiner
				// blocks on <-e.done forever.
				e.result = PreviewResult{}
				e.err = fmt.Errorf("fetch panicked: %v", r)
			}
			// Publication must live in this same defer, not after this
			// func() returns: a runtime.Goexit() inside fetch (e.g. from a
			// failed test helper called transitively, or t.Fatal-style
			// helpers misused in production code) skips the rest of this
			// closure's body but still runs its defers, so putting
			// expires/close(e.done) after the call() below would leave
			// them unreached and orphan this cache key forever — an
			// in-flight entry with nobody left to finish it, never evicted
			// by prune().
			if e.err == nil {
				e.expires = c.now().Add(c.successTTL)
			} else {
				e.expires = c.now().Add(c.failExpiry(e.err))
			}
			close(e.done)
		}()
		fetchCtx, cancel := context.WithTimeout(context.Background(), c.fetchTimeout)
		defer cancel()
		e.result, e.err = fetch(fetchCtx)
	}()

	// The fetch already completed synchronously above; this is just a
	// final check so the owning caller — like every joiner — honors its
	// own ctx rather than always returning the result even if its ctx
	// was canceled while the fetch was running.
	if ctx.Err() != nil {
		return PreviewResult{}, ctx.Err()
	}
	return e.result, e.err
}

// fresh reports whether key already has a live entry — in flight, or
// completed and not yet past its TTL — so a caller deciding whether to kick
// a background fetch (see prefetchTicketSummary, info_ticket.go) can skip
// one that would just join or duplicate work already in the cache. An
// in-flight entry counts as fresh: it is already being fetched.
func (c *summaryCache) fresh(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return false
	}
	select {
	case <-e.done:
		return c.now().Before(e.expires)
	default:
		return true
	}
}

// peek returns key's completed, unexpired entry without starting or joining
// a fetch; ok is false while it is in flight, expired or missing. The FLEET
// ticket route (fleet_ticket_page.go) answers from it and never waits.
func (c *summaryCache) peek(key string) (result PreviewResult, err error, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, found := c.entries[key]
	if !found {
		return PreviewResult{}, nil, false
	}
	select {
	case <-e.done:
		if c.now().Before(e.expires) {
			return e.result, e.err, true
		}
	default:
	}
	return PreviewResult{}, nil, false
}

// prune drops expired entries, then — if still over capacity — evicts
// completed entries with the soonest expiry until back at c.max. An
// in-flight entry (done not yet closed) is never evicted: its key is the
// only thing joiners have to find it by. Caller holds c.mu.
func (c *summaryCache) prune() {
	now := c.now()
	for k, e := range c.entries {
		select {
		case <-e.done:
			if now.After(e.expires) {
				delete(c.entries, k)
			}
		default:
		}
	}
	if len(c.entries) <= c.max {
		return
	}
	type kv struct {
		key     string
		expires time.Time
	}
	var evictable []kv
	for k, e := range c.entries {
		select {
		case <-e.done:
			evictable = append(evictable, kv{k, e.expires})
		default:
		}
	}
	sort.Slice(evictable, func(i, j int) bool { return evictable[i].expires.Before(evictable[j].expires) })
	for _, item := range evictable {
		if len(c.entries) <= c.max {
			break
		}
		delete(c.entries, item.key)
	}
}
