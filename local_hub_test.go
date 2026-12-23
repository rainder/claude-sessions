package main

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// localHubWoke reports whether fd turns readable within d, and drains it.
func localHubWoke(t *testing.T, fd int, d time.Duration) bool {
	t.Helper()
	for deadline := time.Now().Add(d); ; {
		var set unix.FdSet
		set.Set(fd)
		tv := unix.NsecToTimeval(max(0, time.Until(deadline)).Nanoseconds())
		n, err := unix.Select(fd+1, &set, nil, nil, &tv)
		if err == unix.EINTR {
			continue // a signal of the Go runtime, not a timeout
		}
		if err != nil || n == 0 {
			return false
		}
		break
	}
	var buf [64]byte
	for {
		nr, err := unix.Read(fd, buf[:])
		if err != nil || nr == 0 {
			break
		}
	}
	return true
}

// waitLocalHub polls cond for up to 1 s.
func waitLocalHub(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func newTestLocalHub(t *testing.T, collect func() ([]Session, error), interval time.Duration) *LocalHub {
	t.Helper()
	h, err := NewLocalHub(collect, interval)
	if err != nil {
		t.Fatalf("NewLocalHub: %v", err)
	}
	h.Start()
	return h
}

func TestLocalHubNoCollectUntilKicked(t *testing.T) {
	var calls atomic.Int32
	h := newTestLocalHub(t, func() ([]Session, error) {
		calls.Add(1)
		return nil, nil
	}, time.Hour)
	defer h.Shutdown()
	time.Sleep(20 * time.Millisecond)
	if n := calls.Load(); n != 0 {
		t.Fatalf("collected %d times before any kick or tick, want 0", n)
	}
	h.Refresh()
	waitLocalHub(t, "kicked collect", func() bool { return calls.Load() == 1 })
}

func TestLocalHubKicksDuringCollectCoalesce(t *testing.T) {
	var calls atomic.Int32
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	h := newTestLocalHub(t, func() ([]Session, error) {
		n := calls.Add(1)
		entered <- struct{}{}
		if n == 1 {
			<-release
		}
		return []Session{{PID: int(n)}}, nil
	}, time.Hour)
	defer h.Shutdown()

	h.Refresh()
	<-entered
	for i := 0; i < 10; i++ {
		h.Refresh() // must never block while the collect is stuck
	}
	close(release)
	<-entered
	waitLocalHub(t, "follow-up snapshot", func() bool {
		s := h.Snapshot()
		return len(s) == 1 && s[0].PID == 2
	})
	time.Sleep(30 * time.Millisecond)
	if n := calls.Load(); n != 2 {
		t.Fatalf("collects = %d, want 2 (one running + one coalesced follow-up)", n)
	}
}

func TestLocalHubSuccessWakes(t *testing.T) {
	h := newTestLocalHub(t, func() ([]Session, error) {
		return []Session{{PID: 7, Name: "a"}}, nil
	}, time.Hour)
	defer h.Shutdown()

	if localHubWoke(t, h.WakeFD(), 20*time.Millisecond) {
		t.Fatal("woke before any collect")
	}
	h.Refresh()
	if !localHubWoke(t, h.WakeFD(), time.Second) {
		t.Fatal("no wake after a successful collect")
	}
	s := h.Snapshot()
	if len(s) != 1 || s[0].PID != 7 {
		t.Fatalf("snapshot = %+v, want the collected row", s)
	}
}

func TestLocalHubErrorKeepsSnapshotAndDoesNotWake(t *testing.T) {
	var fail atomic.Bool
	var calls atomic.Int32
	h := newTestLocalHub(t, func() ([]Session, error) {
		calls.Add(1)
		if fail.Load() {
			return nil, errors.New("service down")
		}
		return []Session{{PID: 1}, {PID: 2}}, nil
	}, time.Hour)
	defer h.Shutdown()

	h.Refresh()
	if !localHubWoke(t, h.WakeFD(), time.Second) {
		t.Fatal("no wake after the first collect")
	}
	fail.Store(true)
	h.Refresh()
	waitLocalHub(t, "failing collect", func() bool { return calls.Load() == 2 })
	if localHubWoke(t, h.WakeFD(), 30*time.Millisecond) {
		t.Fatal("a failed collect woke the loop")
	}
	if s := h.Snapshot(); len(s) != 2 || s[0].PID != 1 || s[1].PID != 2 {
		t.Fatalf("snapshot after a failure = %+v, want the last good rows", s)
	}
}

func TestLocalHubSnapshotIsACopy(t *testing.T) {
	h := newTestLocalHub(t, func() ([]Session, error) {
		return []Session{{PID: 1, Name: "orig"}, {PID: 2, Name: "two"}}, nil
	}, time.Hour)
	defer h.Shutdown()

	if s := h.Snapshot(); s != nil {
		t.Fatalf("snapshot before any collect = %+v, want nil", s)
	}
	h.Refresh()
	if !localHubWoke(t, h.WakeFD(), time.Second) {
		t.Fatal("no wake")
	}
	a := h.Snapshot()
	// What the TUI does to its copy: overlay writes in place, then a sort.
	a[0].Name = "changed"
	a[0].Group = 3
	a[0], a[1] = a[1], a[0]
	b := h.Snapshot()
	if b[0].PID != 1 || b[0].Name != "orig" || b[0].Group != 0 {
		t.Fatalf("hub state changed through a snapshot: %+v", b)
	}
}

func TestLocalHubTicksOnItsOwn(t *testing.T) {
	var calls atomic.Int32
	h := newTestLocalHub(t, func() ([]Session, error) {
		calls.Add(1)
		return nil, nil
	}, 5*time.Millisecond)
	defer h.Shutdown()
	waitLocalHub(t, "ticked collects", func() bool { return calls.Load() >= 3 })
}

func TestLocalHubPauseSuppressesTicksAndResumeCollects(t *testing.T) {
	var calls atomic.Int32
	h := newTestLocalHub(t, func() ([]Session, error) {
		calls.Add(1)
		return []Session{{PID: 9}}, nil
	}, 5*time.Millisecond)
	defer h.Shutdown()

	h.Pause()
	// A collect that had already started before Pause may still finish.
	time.Sleep(15 * time.Millisecond)
	base := calls.Load()
	h.Refresh()
	time.Sleep(50 * time.Millisecond)
	if n := calls.Load(); n != base {
		t.Fatalf("paused hub collected %d more times, want 0", n-base)
	}
	localHubWoke(t, h.WakeFD(), 0) // drop wakes from before the pause

	h.Resume()
	if !localHubWoke(t, h.WakeFD(), time.Second) {
		t.Fatal("Resume did not collect")
	}
	if calls.Load() <= base {
		t.Fatal("Resume did not collect")
	}
}

func TestLocalHubShutdownStops(t *testing.T) {
	var calls atomic.Int32
	h := newTestLocalHub(t, func() ([]Session, error) {
		calls.Add(1)
		return nil, nil
	}, 2*time.Millisecond)
	waitLocalHub(t, "ticked collects", func() bool { return calls.Load() >= 2 })
	h.Shutdown()
	select {
	case <-h.done:
	case <-time.After(time.Second):
		t.Fatal("goroutine still running after Shutdown")
	}
	n := calls.Load()
	h.Refresh() // must not block or panic after Shutdown
	time.Sleep(20 * time.Millisecond)
	if got := calls.Load(); got != n {
		t.Fatalf("collected %d times after Shutdown", got-n)
	}
}

func TestLocalHubShutdownDoesNotWaitForCollect(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	h := newTestLocalHub(t, func() ([]Session, error) {
		once.Do(func() { close(entered) })
		<-release
		return []Session{{PID: 1}}, nil
	}, time.Hour)
	h.Refresh()
	<-entered

	returned := make(chan struct{})
	go func() {
		h.Shutdown()
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("Shutdown waited on a stuck collect")
	}
	// The stuck collect now finishes against a closed pipe: its wake must be
	// skipped (no write to a closed or reused fd) and the goroutine must exit.
	close(release)
	select {
	case <-h.done:
	case <-time.After(time.Second):
		t.Fatal("goroutine did not exit after the late collect")
	}
}
