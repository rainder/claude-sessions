package main

import (
	"fmt"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// LocalHub collects this host's sessions in a background goroutine, the way
// RemoteHub polls the other hosts, so the TUI's input loop never waits on a
// collect. The collect is collectClientLocal: a GET to the local service with
// an in-process CollectLocal fallback, and either can be slow (a service that
// hangs until its timeout, a cold cost scan of every live transcript, a slow
// tmux). Run on the input loop, every tick and every remote landing froze key
// handling for that long.
//
// The hub collects on its own ticker and whenever Refresh kicks it. A
// successful collect replaces the snapshot and writes the wake pipe; a failed
// one keeps the last good snapshot and does not wake (nothing changed). The
// goroutine never touches stdin or the terminal.
type LocalHub struct {
	collect  func() ([]Session, error)
	interval time.Duration

	mu       sync.Mutex
	sessions []Session
	closed   bool // set by Shutdown under mu; signalWake checks it

	paused atomic.Bool
	kick   chan struct{}
	stop   chan struct{}
	done   chan struct{} // closed when run returns
	wakeR  int           // read end: passed to unix.Select in the TUI loop
	wakeW  int           // write end: signaled after each successful collect
}

// NewLocalHub sets the hub up; Start runs it. It does not collect right away: the TUI paints its first frame from one synchronous
// collect of its own, so an immediate second one would only repeat it. The
// first background collect comes after interval, or sooner on Refresh.
func NewLocalHub(collect func() ([]Session, error), interval time.Duration) (*LocalHub, error) {
	var p [2]int
	if err := unix.Pipe(p[:]); err != nil {
		return nil, fmt.Errorf("local hub pipe: %w", err)
	}
	syscall.CloseOnExec(p[0])
	syscall.CloseOnExec(p[1])
	// Both ends non-blocking, as in NewRemoteHub: a full pipe already holds
	// a pending wake, and the TUI drains the read end until EAGAIN.
	_ = unix.SetNonblock(p[0], true)
	_ = unix.SetNonblock(p[1], true)
	h := &LocalHub{
		collect:  collect,
		interval: interval,
		kick:     make(chan struct{}, 1),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
		wakeR:    p[0],
		wakeW:    p[1],
	}
	return h, nil
}

// Start runs the hub's goroutine; its ticker starts then. RunTUI calls it
// after its one synchronous first-frame collect, so a slow first collect is
// not joined by a second, concurrent one on the hub's first tick. A kick
// sent before Start waits in the channel and runs at once. Call it once.
func (h *LocalHub) Start() { go h.run() }

// WakeFD returns a file descriptor that becomes readable after each
// successful collect. The caller drains it on read.
func (h *LocalHub) WakeFD() int { return h.wakeR }

func (h *LocalHub) run() {
	defer close(h.done)
	t := time.NewTicker(h.interval)
	defer t.Stop()
	for {
		select {
		case <-h.stop:
			return
		case <-t.C:
		case <-h.kick:
		}
		if h.paused.Load() {
			continue
		}
		h.collectOnce()
		// The snapshot is fresh now: a tick that fell due during a slow
		// collect would only repeat it, so restart the interval from here.
		// (Reset drops a pending tick since Go 1.23.) A kick that arrived
		// during the collect stays buffered and runs exactly once next.
		t.Reset(h.interval)
	}
}

func (h *LocalHub) collectOnce() {
	sessions, err := h.collect()
	if err != nil {
		return
	}
	h.mu.Lock()
	h.sessions = sessions
	h.mu.Unlock()
	h.signalWake()
}

// Snapshot returns a copy of the last good collect (nil before the first).
// The copy is the caller's: the TUI sorts it and flagsStore.Overlay writes
// its elements in place, so it must never share a backing array with the
// hub. Session's one pointer field (TmuxAttached) is shared, but nothing
// writes through it after the collect that set it.
func (h *LocalHub) Snapshot() []Session {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessions == nil {
		return nil
	}
	return append([]Session(nil), h.sessions...)
}

// Refresh asks for a collect as soon as possible. It never blocks. Kicks
// that arrive while a collect is running coalesce into one follow-up collect.
func (h *LocalHub) Refresh() {
	select {
	case h.kick <- struct{}{}:
	default:
	}
}

// Pause makes the collector ignore ticks and kicks, used while an external
// program (tmux attach, ssh) owns the terminal and nothing renders.
func (h *LocalHub) Pause() { h.paused.Store(true) }

// Resume re-enables collecting and kicks one at once so the first repaint
// after the pause shows fresh rows.
func (h *LocalHub) Resume() {
	h.paused.Store(false)
	h.Refresh()
}

func (h *LocalHub) signalWake() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	_, _ = unix.Write(h.wakeW, []byte{1})
}

// Shutdown stops the goroutine and closes the wake pipe. It does not wait
// for a collect in flight (quitting must not hang on a stuck service); that
// collect's result is dropped, and its wake is skipped because the pipe is
// marked closed under mu first, so a reused descriptor number is never
// written. Call it once.
func (h *LocalHub) Shutdown() {
	close(h.stop)
	h.mu.Lock()
	h.closed = true
	_ = unix.Close(h.wakeW)
	_ = unix.Close(h.wakeR)
	h.mu.Unlock()
}
