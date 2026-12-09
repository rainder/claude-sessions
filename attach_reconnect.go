package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// A remote attach is `ssh -t <host> tmux attach`. When the network drops or
// the laptop sleeps, ssh dies with its own connection error (exit 255) while
// the remote tmux session lives on. runAttachWithReconnect re-runs the
// attach until it ends any other way or Andy gives up.

// sshConnectTimeout is ssh's ConnectTimeout for every interactive attach, so
// a reconnect attempt on a dead network ends instead of waiting out the
// kernel's TCP timeout.
const sshConnectTimeout = 10 * time.Second

// reconnectMinConnected is how long an attempt must have run to count as
// connected. A first attempt that fails sooner (host down, auth failure)
// returns to the list as before; a connected one resets the backoff. It must
// exceed sshConnectTimeout: an unreachable host makes ssh exit 255 only at
// the timeout, and that must not read as connected. Trade-off: a first
// attach that drops within 15s, or a mosh that fails within 15s, does not
// reconnect (mosh falls back to ssh instead).
const reconnectMinConnected = sshConnectTimeout + 5*time.Second

// reconnectBackoff is the wait before each reconnect attempt of one outage;
// the last entry repeats with no total cap.
var reconnectBackoff = []time.Duration{
	1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 15 * time.Second,
}

// reconnectChoice is how a wait between attempts ended.
type reconnectChoice int

const (
	reconnectTimeout  reconnectChoice = iota // the countdown ran out
	reconnectRetryNow                        // Enter
	reconnectCancel                          // q, Esc or Ctrl-C: back to the list
)

// attachReconnect holds the loop's seams. run is one attach attempt; wait
// shows the reconnect screen for the coming attempt (1-based within this
// outage) and waits up to delay; now is the clock that times an attempt.
// run's retry is false only for the first attempt.
type attachReconnect struct {
	run  func(retry bool) error
	wait func(attempt int, delay time.Duration) reconnectChoice
	now  func() time.Time
}

// sshConnectionLost reports whether err is ssh's own exit 255. tmux detach
// exits 0 and a missing session 1, so neither reconnects. ssh also exits 255
// when the remote command dies by a signal (`tmux detach-client -P`, a killed
// client): the loop then reattaches, which is accepted; q cancels.
func sshConnectionLost(err error) bool {
	var ee *exec.ExitError
	return errors.As(err, &ee) && ee.ExitCode() == 255
}

// runAttachWithReconnect runs r.run and, while it ends with ssh's connection
// error, waits and runs it again. The first attempt reconnects only when it
// ran reconnectMinConnected (it was connected); after that any 255 goes on.
// Any other ending, or a cancel during the wait, returns the last attempt's
// error.
func runAttachWithReconnect(r attachReconnect) error {
	reconnecting := false
	step := 0 // index into reconnectBackoff for this outage
	for {
		start := r.now()
		err := r.run(reconnecting)
		connected := r.now().Sub(start) >= reconnectMinConnected
		if !sshConnectionLost(err) || (!reconnecting && !connected) {
			return err
		}
		reconnecting = true
		if connected {
			step = 0
		}
		delay := reconnectBackoff[min(step, len(reconnectBackoff)-1)]
		step++
		if r.wait(step, delay) == reconnectCancel {
			return err
		}
	}
}

// waitReconnect counts delay down on the reconnect screen: draw gets the
// time left (redrawn on each whole second), poll waits up to its timeout and
// returns the keys read. Enter retries now; q, Esc or Ctrl-C cancels; other
// keys are ignored.
func waitReconnect(delay time.Duration, now func() time.Time,
	poll func(timeout time.Duration) []string, draw func(remaining time.Duration)) reconnectChoice {
	deadline := now().Add(delay)
	for {
		rem := deadline.Sub(now())
		if rem <= 0 {
			return reconnectTimeout
		}
		draw(rem)
		tick := rem % time.Second
		if tick == 0 {
			tick = time.Second
		}
		for _, k := range poll(tick) {
			switch k {
			case KeyEnter:
				return reconnectRetryNow
			case "q", "Q", KeyEsc, "\x03":
				return reconnectCancel
			}
		}
	}
}

// reconnectScreenLines is the reconnect screen's text. host must already be
// safe to draw (reconnectHostLabel).
func reconnectScreenLines(host string, attempt int, remaining time.Duration) (string, string) {
	secs := int((remaining + time.Second - 1) / time.Second)
	return fmt.Sprintf("connection to %s lost — reconnecting in %ds (attempt %d)", host, secs, attempt),
		"Enter: retry now · q / Esc / Ctrl-C: back to list"
}

// reconnectingLine is drawn before each retry's ssh, after runInteractive's
// handoff, so the screen is not blank while ssh connects.
func reconnectingLine(host string) string {
	return "connecting to " + host + "…"
}

// reconnectHostLabel is the host's display name with control bytes (C0, DEL,
// C1) removed, since servers.yaml text goes straight to the terminal.
func reconnectHostLabel(srv ServerConfig) string {
	h := srv.Name
	if h == "" {
		h = srv.Host
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || (r >= 0x7f && r < 0xa0) {
			return -1
		}
		return r
	}, h)
}

// reconnectTerminalReset undoes the modes a remote tmux left set on the
// local terminal when ssh died under it: every mouse tracking mode, focus
// events, bracketed paste, application cursor keys and keypad, a scroll
// region and attributes. Then it clears the screen and hides the cursor.
// The alternate screen is already ours again (runInteractive re-enters it).
const reconnectTerminalReset = mouseDisableSequence +
	"\x1b[?1002l\x1b[?1003l\x1b[?1005l\x1b[?1015l" +
	"\x1b[?1004l\x1b[?2004l" +
	"\x1b[?1l\x1b>" +
	"\x1b[r\x1b[0m" +
	"\x1b[2J\x1b[H\x1b[?25l"

// drawReconnectScreen paints the two reconnect lines from the top left.
func drawReconnectScreen(w io.Writer, host string, attempt int, remaining time.Duration) {
	l1, l2 := reconnectScreenLines(host, attempt, remaining)
	_, _ = io.WriteString(w, "\x1b[H\x1b[2K"+l1+"\r\n\x1b[2K"+ansiDim+l2+ansiReset)
}

// waitReconnectScreen is the real wait: c's terminal is back in raw mode
// with OPOST (runInteractive re-entered it), so it resets the leftover modes,
// draws the countdown and reads keys through pollEvents (select, the one
// stdin reader). On cancel it clears the screen and hands mouse reporting
// back to mouseMode for the list; on a retry it leaves mouse reporting off,
// since runInteractive's handoff comes next and a restore would let SGR
// reports leak into ssh.
func waitReconnectScreen(c *actCtx, host string, attempt int, delay time.Duration) reconnectChoice {
	_, _ = io.WriteString(os.Stdout, reconnectTerminalReset)
	dec := newInputDecoder()
	poll := func(timeout time.Duration) []string {
		events, _ := pollEvents(dec, timeout, c.modalWakes)
		var keys []string
		for _, ev := range events {
			if ev.kind == eventKey {
				keys = append(keys, ev.key)
			}
		}
		return keys
	}
	draw := func(rem time.Duration) { drawReconnectScreen(os.Stdout, host, attempt, rem) }
	choice := waitReconnect(delay, time.Now, poll, draw)
	if choice == reconnectCancel {
		_, _ = io.WriteString(os.Stdout, "\x1b[2J\x1b[H")
		writeMouseMode(os.Stdout, mouseMode.wanted())
	}
	return choice
}
