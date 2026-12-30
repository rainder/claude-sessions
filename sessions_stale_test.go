package main

import (
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// staleRig is a server whose first collection succeeds with PID 1 and whose
// later ones run next. The clock is a fake the test moves.
func staleRig(t *testing.T, next func() ([]Session, error)) (*server, *atomic.Int64) {
	t.Helper()
	old := sessionsStaleWait
	sessionsStaleWait = 20 * time.Millisecond
	t.Cleanup(func() { sessionsStaleWait = old })
	var calls, offset atomic.Int64
	s := &server{token: "secret", collect: func() ([]Session, error) {
		if calls.Add(1) == 1 {
			return []Session{{PID: 1}}, nil
		}
		return next()
	}}
	base := time.Date(2026, time.December, 30, 12, 0, 0, 0, time.UTC)
	s.sessionCache.now = func() time.Time { return base.Add(time.Duration(offset.Load())) }
	wantSessionsPID(t, s, 1)
	return s, &offset
}

func wantSessionsPID(t *testing.T, s *server, pid int) {
	t.Helper()
	code, sessions, err := getServerSessions(s)
	if err != nil {
		t.Fatal(err)
	}
	if code != http.StatusOK || len(sessions) != 1 || sessions[0].PID != pid {
		t.Fatalf("response = (%d, %#v), want PID %d", code, sessions, pid)
	}
}

func TestSessionsServesRecentListWhileCollectionStalls(t *testing.T) {
	release := make(chan struct{})
	s, offset := staleRig(t, func() ([]Session, error) {
		<-release
		return []Session{{PID: 2}}, nil
	})
	offset.Store(int64(30 * time.Second))
	wantSessionsPID(t, s, 1)

	// The refresh the stalled request started still lands in the cache.
	close(release)
	if got, err := s.cachedSessions(); err != nil || len(got) != 1 || got[0].PID != 2 {
		t.Fatalf("after the stall = (%#v, %v), want PID 2", got, err)
	}
	wantSessionsPID(t, s, 2)
}

func TestSessionsServesRecentListWhenCollectionFails(t *testing.T) {
	s, offset := staleRig(t, func() ([]Session, error) { return nil, errors.New("ps timed out") })
	offset.Store(int64(sessionsStaleMax))
	wantSessionsPID(t, s, 1)

	offset.Store(int64(sessionsStaleMax + time.Second))
	code, _, err := getServerSessions(s)
	if err != nil {
		t.Fatal(err)
	}
	if code != http.StatusInternalServerError {
		t.Fatalf("status past the stale limit = %d, want 500", code)
	}
}

// waitBlocked asserts a request does not answer until release, then sees PID 2.
func waitBlocked(t *testing.T, s *server, release chan struct{}) {
	t.Helper()
	done := make(chan []Session, 1)
	go func() {
		_, sessions, _ := getServerSessions(s)
		done <- sessions
	}()
	select {
	case got := <-done:
		t.Fatalf("answered %#v before the collection finished", got)
	case <-time.After(10 * sessionsStaleWait):
	}
	close(release)
	if got := <-done; len(got) != 1 || got[0].PID != 2 {
		t.Fatalf("response = %#v, want PID 2", got)
	}
}

func TestSessionsWaitsWhenListIsTooOld(t *testing.T) {
	release := make(chan struct{})
	s, offset := staleRig(t, func() ([]Session, error) { <-release; return []Session{{PID: 2}}, nil })
	offset.Store(int64(sessionsStaleMax + time.Second))
	waitBlocked(t, s, release)
}

func TestSessionsNeverServesAnInvalidatedList(t *testing.T) {
	release := make(chan struct{})
	s, _ := staleRig(t, func() ([]Session, error) { <-release; return []Session{{PID: 2}}, nil })
	s.invalidateSessions()
	waitBlocked(t, s, release)
}

// A kill that lands while a request is already waiting must not be answered
// with the list from before it.
func TestSessionsRechecksInvalidationAfterTheWait(t *testing.T) {
	release, started := make(chan struct{}), make(chan struct{}, 4)
	s, offset := staleRig(t, func() ([]Session, error) {
		started <- struct{}{}
		<-release
		return []Session{{PID: 2}}, nil
	})
	sessionsStaleWait = 700 * time.Millisecond
	offset.Store(int64(5 * time.Second))
	done := make(chan []Session, 1)
	go func() {
		_, sessions, _ := getServerSessions(s)
		done <- sessions
	}()
	<-started
	s.invalidateSessions()
	select {
	case got := <-done:
		t.Fatalf("answered %#v after an invalidation, before a new collection", got)
	case <-time.After(900 * time.Millisecond):
	}
	close(release)
	if got := <-done; len(got) != 1 || got[0].PID != 2 {
		t.Fatalf("response = %#v, want PID 2", got)
	}
}
