package main

import (
	"bytes"
	"errors"
	"os/exec"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// exitErr returns a real *exec.ExitError with the given code, from sh (never
// ssh or tmux). Code 0 returns nil, as cmd.Run does.
func exitErr(t *testing.T, code int) error {
	t.Helper()
	err := exec.Command("sh", "-c", "exit "+strconv.Itoa(code)).Run()
	if code == 0 {
		if err != nil {
			t.Fatalf("sh exit 0: %v", err)
		}
		return nil
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != code {
		t.Fatalf("sh exit %d: %v", code, err)
	}
	return err
}

func TestSSHConnectionLost(t *testing.T) {
	if !sshConnectionLost(exitErr(t, 255)) {
		t.Fatal("255 must read as connection lost")
	}
	for _, err := range []error{nil, exitErr(t, 1), exitErr(t, 254), errors.New("exec: not found")} {
		if sshConnectionLost(err) {
			t.Fatalf("%v must not read as connection lost", err)
		}
	}
}

// reconnectRig scripts runAttachWithReconnect: each attempt returns the next
// result and advances the fake clock by its duration; each wait records its
// (attempt, delay) and returns the next scripted choice (timeout when none).
type reconnectRig struct {
	clock   time.Time
	results []error
	runs    []time.Duration
	choices []reconnectChoice
	waits   []string
	calls   int
	retries []bool
}

func (r *reconnectRig) deps() attachReconnect {
	return attachReconnect{
		run: func(retry bool) error {
			r.retries = append(r.retries, retry)
			i := r.calls
			r.calls++
			r.clock = r.clock.Add(r.runs[i])
			return r.results[i]
		},
		wait: func(attempt int, delay time.Duration) reconnectChoice {
			r.waits = append(r.waits, strconv.Itoa(attempt)+"@"+delay.String())
			if len(r.choices) == 0 {
				return reconnectTimeout
			}
			c := r.choices[0]
			r.choices = r.choices[1:]
			return c
		},
		now: func() time.Time { return r.clock },
	}
}

func TestRunAttachWithReconnect(t *testing.T) {
	lost, gone := exitErr(t, 255), exitErr(t, 1)
	other := errors.New("exec: ssh not found")
	long, quick := time.Minute, time.Second
	cases := []struct {
		name    string
		results []error
		runs    []time.Duration
		choices []reconnectChoice
		calls   int
		waits   []string
		err     error
	}{
		{"detach is one attempt", []error{nil}, []time.Duration{long}, nil, 1, nil, nil},
		{"session gone is one attempt", []error{gone}, []time.Duration{long}, nil, 1, nil, gone},
		{"start error is one attempt", []error{other}, []time.Duration{0}, nil, 1, nil, other},
		{"first attempt quick 255 does not retry", []error{lost}, []time.Duration{quick}, nil, 1, nil, lost},
		{"first attempt at exactly the minimum retries", []error{lost, nil}, []time.Duration{reconnectMinConnected, long}, nil, 2, []string{"1@1s"}, nil},
		{"unreachable host timing out at ConnectTimeout does not retry", []error{lost}, []time.Duration{sshConnectTimeout}, nil, 1, nil, lost},
		{"long 255 then detach", []error{lost, nil}, []time.Duration{long, long}, nil, 2, []string{"1@1s"}, nil},
		{"255 then session gone stops", []error{lost, gone}, []time.Duration{long, quick}, nil, 2, []string{"1@1s"}, gone},
		{"cancel during the wait stops", []error{lost}, []time.Duration{long},
			[]reconnectChoice{reconnectCancel}, 1, []string{"1@1s"}, lost},
		{"cancel on a later wait", []error{lost, lost}, []time.Duration{long, quick},
			[]reconnectChoice{reconnectTimeout, reconnectCancel}, 2, []string{"1@1s", "2@2s"}, lost},
		{"enter retries now", []error{lost, nil}, []time.Duration{long, long},
			[]reconnectChoice{reconnectRetryNow}, 2, []string{"1@1s"}, nil},
		{"quick 255s back off and cap at 15s",
			[]error{lost, lost, lost, lost, lost, lost, lost, nil},
			[]time.Duration{long, quick, quick, quick, quick, quick, quick, long}, nil, 8,
			[]string{"1@1s", "2@2s", "3@4s", "4@8s", "5@15s", "6@15s", "7@15s"}, nil},
		{"a connected attempt resets the backoff",
			[]error{lost, lost, lost, lost, lost, nil},
			[]time.Duration{long, quick, quick, long, quick, long}, nil, 6,
			[]string{"1@1s", "2@2s", "3@4s", "1@1s", "2@2s"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &reconnectRig{clock: time.Unix(1000, 0), results: tc.results, runs: tc.runs, choices: tc.choices}
			err := runAttachWithReconnect(r.deps())
			if err != tc.err {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if r.calls != tc.calls {
				t.Fatalf("attempts = %d, want %d", r.calls, tc.calls)
			}
			if !reflect.DeepEqual(r.waits, tc.waits) {
				t.Fatalf("waits = %q, want %q", r.waits, tc.waits)
			}
			for i, retry := range r.retries {
				if retry != (i > 0) {
					t.Fatalf("attempt %d retry = %v", i, retry)
				}
			}
		})
	}
}

// waitRig drives waitReconnect: each poll advances the clock by its timeout
// unless it returns keys, which arrive at once.
type waitRig struct {
	clock time.Time
	keys  map[int][]string // poll index → keys
	polls []time.Duration
	draws []int // seconds shown
}

func (w *waitRig) run(delay time.Duration) reconnectChoice {
	now := func() time.Time { return w.clock }
	poll := func(timeout time.Duration) []string {
		i := len(w.polls)
		w.polls = append(w.polls, timeout)
		if k, ok := w.keys[i]; ok {
			w.clock = w.clock.Add(time.Millisecond)
			return k
		}
		w.clock = w.clock.Add(timeout)
		return nil
	}
	draw := func(rem time.Duration) {
		w.draws = append(w.draws, int((rem+time.Second-1)/time.Second))
	}
	return waitReconnect(delay, now, poll, draw)
}

func TestWaitReconnect(t *testing.T) {
	t.Run("counts down each second then times out", func(t *testing.T) {
		w := &waitRig{clock: time.Unix(1000, 0)}
		if got := w.run(4 * time.Second); got != reconnectTimeout {
			t.Fatalf("choice = %v, want timeout", got)
		}
		if !reflect.DeepEqual(w.draws, []int{4, 3, 2, 1}) {
			t.Fatalf("draws = %v", w.draws)
		}
	})
	for _, tc := range []struct {
		key  string
		want reconnectChoice
	}{
		{KeyEnter, reconnectRetryNow},
		{"q", reconnectCancel},
		{"Q", reconnectCancel},
		{KeyEsc, reconnectCancel},
		{"\x03", reconnectCancel},
	} {
		t.Run("key "+strconv.Quote(tc.key), func(t *testing.T) {
			w := &waitRig{clock: time.Unix(1000, 0), keys: map[int][]string{1: {tc.key}}}
			if got := w.run(8 * time.Second); got != tc.want {
				t.Fatalf("choice = %v, want %v", got, tc.want)
			}
			if len(w.polls) != 2 {
				t.Fatalf("polls = %d, want 2", len(w.polls))
			}
		})
	}
	t.Run("other keys are ignored", func(t *testing.T) {
		w := &waitRig{clock: time.Unix(1000, 0), keys: map[int][]string{0: {"x", KeyUp}}}
		if got := w.run(2 * time.Second); got != reconnectTimeout {
			t.Fatalf("choice = %v, want timeout", got)
		}
		// The ignored keys land 1ms in: the next poll waits only to the
		// next whole second so the countdown stays on it.
		if w.polls[1] != time.Second-time.Millisecond {
			t.Fatalf("polls = %v", w.polls)
		}
	})
}

func TestReconnectScreenLines(t *testing.T) {
	l1, l2 := reconnectScreenLines("ws", 3, 3500*time.Millisecond)
	if l1 != "connection to ws lost — reconnecting in 4s (attempt 3)" {
		t.Fatalf("line 1 = %q", l1)
	}
	if l2 != "Enter: retry now · q / Esc / Ctrl-C: back to list" {
		t.Fatalf("line 2 = %q", l2)
	}
	var b bytes.Buffer
	drawReconnectScreen(&b, "ws", 3, 4*time.Second)
	if !strings.Contains(b.String(), l1) {
		t.Fatalf("draw = %q", b.String())
	}
}

func TestReconnectHostLabel(t *testing.T) {
	if got := reconnectHostLabel(ServerConfig{Name: "w\x1b]0;x\x07s\u009b\x7f"}); got != "w]0;xs" {
		t.Fatalf("label = %q", got)
	}
	if got := reconnectHostLabel(ServerConfig{Host: "10.0.0.2"}); got != "10.0.0.2" {
		t.Fatalf("fallback = %q", got)
	}
}

func TestReconnectTerminalResetTurnsModesOff(t *testing.T) {
	for _, seq := range []string{"?1000l", "?1002l", "?1003l", "?1006l", "?1004l", "?2004l", "?1l", "2J"} {
		if !strings.Contains(reconnectTerminalReset, "\x1b["+seq) {
			t.Fatalf("reset lacks %q", seq)
		}
	}
}

// An unreachable host makes ssh exit 255 only at ConnectTimeout; that must
// never count as connected, or the loop would never end.
func TestReconnectMinConnectedExceedsConnectTimeout(t *testing.T) {
	if reconnectMinConnected <= sshConnectTimeout {
		t.Fatalf("reconnectMinConnected %v must exceed sshConnectTimeout %v", reconnectMinConnected, sshConnectTimeout)
	}
	want := "ConnectTimeout=" + strconv.Itoa(int(sshConnectTimeout/time.Second))
	if f := sshConnectFlags(); f[len(f)-1] != want {
		t.Fatalf("flags end %q, want %q", f[len(f)-1], want)
	}
}

func TestReconnectingLine(t *testing.T) {
	if got := reconnectingLine("ws"); got != "connecting to ws…" {
		t.Fatalf("line = %q", got)
	}
}
