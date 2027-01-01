package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// useEventBatch points the shared sender's files and clock at a test's.
func useEventBatch(s *server, dir string, now func() time.Time) {
	s.eventBatch = eventBatchDeps{
		configPath: filepath.Join(dir, "event-batch.json"),
		logPath:    filepath.Join(dir, "state", "event-batch.log"),
		now:        now,
	}
}

// eventRig is an idle rig with all four loops on: an idle session (21), a
// session at a permission prompt (12), one that asks a question (34), and a
// ClickUp backlog. Everything is typed through the real idleDeliver.
type eventRig struct {
	*idleRig
	home string
	cu   string
}

const (
	eventBlockedLine  = `blocked 12 ask:0.0 (2 min) "Do you want to proceed?"`
	eventQuestionLine = `question 34 q:0.0 (2 min) "Which option should I take?"`
	eventTicketLine   = `ticket new DR-1234 high cx:low by Andrius "Fix the login"`
	eventIdleLine     = `idle idle: 21 idle w:0.0 (2 min) "-"`
)

func newEventRig(t *testing.T) *eventRig {
	t.Helper()
	rig := &eventRig{idleRig: newIdleRig(t, idleCfgOn), home: t.TempDir(), cu: cuJSON(cuA)}
	swapBatchPath(t, &batchSnapshotPath, filepath.Join(rig.dir, "state", "batch-backlog.json"))
	swapBatchPath(t, &batchEventsPath, filepath.Join(rig.dir, "clickup-events"))
	for _, name := range []string{"blocked", "question", "clickup"} {
		batchTestWrite(t, filepath.Join(rig.dir, name+"-events.json"), `{"enabled":true}`)
	}
	rig.useLoops()
	writeQuestionTranscript(t, rig.home, "q-sid", "msg_q", "Which option should I take?")
	rig.rows = []Session{fleetRow()}
	return rig
}

// useLoops gives the server fresh loops on the rig's files: what a restart
// leaves.
func (rig *eventRig) useLoops() {
	now := func() time.Time { return rig.now }
	file := func(name string) (cfg, state, log string) {
		return filepath.Join(rig.dir, name+"-events.json"), filepath.Join(rig.dir, "state", name+"-events-state.json"), filepath.Join(rig.dir, "state", name+"-events.log")
	}
	s := rig.s
	s.idle, s.blocked, s.question, s.clickup = idleDeps{}, blockedDeps{}, questionDeps{}, clickupDeps{}
	rig.useDir(s)
	s.idle.capture = func(string) (string, error) { return "", nil }
	s.blocked.configPath, s.blocked.statePath, s.blocked.logPath = file("blocked")
	s.question.configPath, s.question.statePath, s.question.logPath = file("question")
	s.clickup.configPath, s.clickup.statePath, s.clickup.logPath = file("clickup")
	s.blocked.now, s.question.now, s.clickup.now = now, now, now
	s.blocked.capture = func(string) (string, error) { return claudeDialog("go test ./..."), nil }
	s.clickup.run = func(context.Context) ([]byte, error) { return []byte(rig.cu), nil }
}

func (rig *eventRig) idleRow() Session    { return worker(21, "w-sid", "idle", "w:0.0") }
func (rig *eventRig) blockedRow() Session { return blockedRow(12, "b-sid", "ask:0.0") }
func (rig *eventRig) questionRow() Session {
	return questionRow(34, rig.home, "q-sid", "shell", "q:0.0")
}

// all is one tick of every loop, d later, and one of the sender.
func (rig *eventRig) all(d time.Duration) {
	rig.now = rig.now.Add(d)
	rig.s.clickupTick()
	rig.s.blockedTick()
	rig.s.questionTick()
	rig.s.idleTick()
	rig.send()
}

// sends runs only the sender, every eventBatchTickEvery, for total.
func (rig *eventRig) sends(total time.Duration) {
	for el := time.Duration(0); el < total; el += eventBatchTickEvery {
		rig.now = rig.now.Add(eventBatchTickEvery)
		rig.send()
	}
}

// queueAll leaves one event waiting in each queue, with the window just open.
func (rig *eventRig) queueAll(t *testing.T) {
	t.Helper()
	rig.rows = []Session{fleetRow(), rig.idleRow(), rig.blockedRow(), rig.questionRow()}
	rig.all(0)
	rig.cu = cuJSON(cuA, cuN)
	rig.all(60 * time.Second)
	rig.wantQueued(t, 1, 1, 1, 1)
	if len(rig.typed) != 0 {
		t.Fatalf("typed before the window ran: %q", rig.typed)
	}
}

func (rig *eventRig) wantQueued(t *testing.T, blocked, question, ticket, idle int) {
	t.Helper()
	st, _, err := loadClickupState(rig.s.clickup.statePath)
	if err != nil {
		t.Fatal(err)
	}
	got := [4]int{len(rig.s.blocked.pending), len(rig.s.question.pending), len(st.Pending), len(rig.s.idle.batch)}
	if want := [4]int{blocked, question, ticket, idle}; got != want {
		t.Fatalf("queued blocked, question, ticket, idle = %v, want %v", got, want)
	}
}

func (rig *eventRig) wantTyped(t *testing.T, want ...string) {
	t.Helper()
	if len(rig.typed) != len(want) {
		t.Fatalf("typed %d messages %q, want %d", len(rig.typed), rig.typed, len(want))
	}
	for i := range want {
		if w := fleetEventTag + " " + want[i]; rig.typed[i] != w {
			t.Fatalf("message %d\n got %q\nwant %q", i, rig.typed[i], w)
		}
	}
}

func TestEventBatchJoinsAllKindsInOneMessage(t *testing.T) {
	rig := newEventRig(t)
	rig.queueAll(t)
	rig.sends(55 * time.Second)
	rig.wantTyped(t)
	rig.all(5 * time.Second)
	rig.wantTyped(t, strings.Join([]string{eventBlockedLine, eventQuestionLine, eventTicketLine, eventIdleLine}, " | "))
	rig.wantQueued(t, 0, 0, 0, 0)
	if rig.enters != 1 {
		t.Fatalf("enters %d", rig.enters)
	}
	for range 20 {
		rig.all(30 * time.Second)
	}
	if len(rig.typed) != 1 {
		t.Fatalf("sent again: %q", rig.typed)
	}
	log, _ := os.ReadFile(rig.s.eventBatch.logPath)
	if !strings.Contains(string(log), " sent kinds=blocked,question,ticket,idle left=0\n") {
		t.Fatalf("log %q", log)
	}
}

// One kind alone reads exactly as it did before the batch.
func TestEventBatchSingleKindKeepsItsText(t *testing.T) {
	for want, setup := range map[string]func(*eventRig){
		eventBlockedLine:  func(r *eventRig) { r.rows = append(r.rows, r.blockedRow()) },
		eventQuestionLine: func(r *eventRig) { r.rows = append(r.rows, r.questionRow()) },
		eventIdleLine:     func(r *eventRig) { r.rows = append(r.rows, r.idleRow()) },
		eventTicketLine:   func(r *eventRig) { r.cu = cuJSON(cuA, cuN) },
	} {
		rig := newEventRig(t)
		rig.all(0) // the ClickUp baseline
		setup(rig)
		for range 4 {
			rig.all(60 * time.Second)
		}
		rig.wantTyped(t, want)
	}
}

// The window counts from the first event that waits, and the next message
// keeps a window's distance from the last one.
func TestEventBatchWindow(t *testing.T) {
	rig := newEventRig(t)
	rig.rows = append(rig.rows, rig.blockedRow())
	rig.all(0)
	rig.all(60 * time.Second) // the prompt is queued: the window opens
	rig.cu = cuJSON(cuA, cuN)
	rig.all(50 * time.Second) // a ticket joins late
	rig.wantQueued(t, 1, 0, 1, 0)
	rig.sends(5 * time.Second)
	rig.wantTyped(t)
	rig.sends(5 * time.Second)
	rig.wantTyped(t, eventBlockedLine+" | "+eventTicketLine)

	// The next ticket comes 10 s after the send: 60 s of waiting of its own.
	rig.cu = cuJSON(cuA, cuN, cuB)
	rig.all(10 * time.Second)
	rig.sends(55 * time.Second)
	if len(rig.typed) != 1 {
		t.Fatalf("second message too early: %q", rig.typed)
	}
	rig.sends(5 * time.Second)
	if len(rig.typed) != 2 || !strings.Contains(rig.typed[1], "ticket new DR-1001 ") {
		t.Fatalf("typed %q", rig.typed)
	}
}

// A refusal keeps every queue. The next tick tries again, with all of them.
func TestEventBatchRefusalKeepsEveryKind(t *testing.T) {
	rig := newEventRig(t)
	rig.queueAll(t)
	rig.captures = []string{boxCapture("half a thought")}
	rig.sends(90 * time.Second)
	rig.wantTyped(t)
	rig.wantQueued(t, 1, 1, 1, 1)
	for _, name := range []string{"blocked", "question", "clickup", "idle"} {
		log, _ := os.ReadFile(filepath.Join(rig.dir, "state", name+"-events.log"))
		if n := strings.Count(string(log), "refused code=input_busy n=1"); n != 1 {
			t.Errorf("%s: %d refusal lines:\n%s", name, n, log)
		}
	}
	rig.captures = nil
	rig.sends(5 * time.Second)
	rig.wantQueued(t, 0, 0, 0, 0)
	rig.sends(5 * time.Minute)
	if len(rig.typed) != 1 || strings.Count(rig.typed[0], " | ") != 3 {
		t.Fatalf("typed %q", rig.typed)
	}
}

func TestEventBatchNotSubmittedCountsForEveryKind(t *testing.T) {
	rig := newEventRig(t)
	rig.queueAll(t)
	rig.captures = []string{emptyBoxCapture, boxCapture("Andy typing something else")}
	rig.all(60 * time.Second)
	if len(rig.typed) != 1 || rig.enters != 0 {
		t.Fatalf("typed %q enters %d", rig.typed, rig.enters)
	}
	rig.wantQueued(t, 0, 0, 0, 0)
	rig.captures = nil
	for range 20 {
		rig.all(30 * time.Second)
	}
	if len(rig.typed) != 1 {
		t.Fatalf("typed again: %q", rig.typed)
	}
}

// A kind that does not fit waits whole for the next window.
func TestEventBatchOversizeLeavesWholeKinds(t *testing.T) {
	rig := newEventRig(t)
	const idle = 10 // more than what a full ticket line leaves free
	for i := range idle {
		rig.rows = append(rig.rows, worker(200+i, fmt.Sprint("s", i), "idle", fmt.Sprintf("w%d:0.0", i)))
	}
	rig.all(0)
	tasks := []cuTask{cuA}
	for i := range 15 {
		tasks = append(tasks, cuTask{id: fmt.Sprintf("86c2%05d", i), custom: fmt.Sprintf("DR-%d", 2000+i), name: strings.Repeat("ž", clickupTitleMax), prio: "normal", creator: strings.Repeat("y", idleLabelMax)})
	}
	rig.cu = cuJSON(tasks...)
	rig.all(60 * time.Second)
	rig.wantQueued(t, 0, 0, 15, idle)
	rig.all(60 * time.Second)
	rig.wantQueued(t, 0, 0, 0, idle)
	if len(rig.typed) != 1 || !strings.HasPrefix(rig.typed[0], fleetEventTag+" ticket ") || strings.Contains(rig.typed[0], " | ") {
		t.Fatalf("typed %q", rig.typed)
	}
	rig.sends(55 * time.Second)
	if len(rig.typed) != 1 {
		t.Fatalf("the rest did not wait for the next window: %q", rig.typed)
	}
	rig.sends(5 * time.Second)
	if len(rig.typed) != 2 || !strings.HasPrefix(rig.typed[1], fleetEventTag+" idle ") || strings.Count(rig.typed[1], "idle: 20") != idle {
		t.Fatalf("typed %q", rig.typed)
	}
	rig.wantQueued(t, 0, 0, 0, 0)
}

// A kind that had no room goes first in the next message, even when an earlier
// kind is full again.
func TestEventBatchSkippedKindGoesFirst(t *testing.T) {
	rig := newEventRig(t)
	const idle = 10
	tickets := func(base int) {
		tasks := []cuTask{}
		for i := range 15 {
			tasks = append(tasks, cuTask{id: fmt.Sprintf("86c%06d", base+i), custom: fmt.Sprintf("DR-%d", base+i), name: strings.Repeat("ž", clickupTitleMax), prio: "normal", creator: strings.Repeat("y", idleLabelMax)})
		}
		rig.cu = cuJSON(tasks...)
	}
	for i := range idle {
		rig.rows = append(rig.rows, worker(200+i, fmt.Sprint("s", i), "idle", fmt.Sprintf("w%d:0.0", i)))
	}
	rig.all(0)
	tickets(2000)
	rig.all(60 * time.Second)
	rig.all(60 * time.Second)
	rig.wantQueued(t, 0, 0, 0, idle)
	tickets(3000)
	rig.all(60 * time.Second)
	if len(rig.typed) != 2 || !strings.HasPrefix(rig.typed[1], fleetEventTag+" idle ") {
		t.Fatalf("the skipped kind did not go first: %q", rig.typed)
	}
	rig.wantQueued(t, 0, 0, 15, 0)
}

func TestJoinEventParts(t *testing.T) {
	part := func(kind, body string) eventPart {
		return eventPart{kind: kind, text: fleetEventTag + " " + kind + " " + body}
	}
	long := strings.Repeat("x", sendKeysMaxLen)
	for _, tc := range []struct {
		parts []eventPart
		want  string
		kinds string
	}{
		{[]eventPart{part("idle", "a")}, " idle a", "idle"},
		{[]eventPart{part("blocked", "a"), part("idle", "b")}, " blocked a | idle b", "blocked idle"},
		// Too long: left out, and a later short one still goes.
		{[]eventPart{part("blocked", "a"), part("ticket", long), part("idle", "b")}, " blocked a | idle b", "blocked idle"},
		// Alone it goes whatever its length, as before the batch.
		{[]eventPart{part("ticket", long), part("idle", "b")}, " ticket " + long, "ticket"},
		// The joined body is scrubbed too.
		{[]eventPart{part("blocked", "claude"), {kind: "x", text: fleetEventTag + " sessions event"}}, " blocked (x)", "blocked x"},
		// A lookalike spelling makes the scrub give up: the part waits.
		{[]eventPart{part("blocked", "claude"), {kind: "x", text: fleetEventTag + " sessıons event"}}, " blocked claude", "blocked"},
	} {
		text, in := joinEventParts(tc.parts)
		var kinds []string
		for _, p := range in {
			kinds = append(kinds, p.kind)
		}
		if text != fleetEventTag+tc.want || strings.Join(kinds, " ") != tc.kinds {
			t.Errorf("got %.80q with %q, want %.80q with %q", text, kinds, tc.want, tc.kinds)
		}
	}
}

// What is no longer true at the send is not in the message, even when the loop
// has not polled since.
func TestEventBatchDropsWhatEnded(t *testing.T) {
	rig := newEventRig(t)
	rig.queueAll(t)
	for i := range rig.rows[1:] {
		rig.rows[i+1].Status, rig.rows[i+1].WaitingFor = "busy", ""
	}
	rig.sends(60 * time.Second)
	rig.wantTyped(t, eventTicketLine)
	rig.wantQueued(t, 0, 0, 0, 0)

	// Nothing left at all: no message, and the next event gets a full window.
	rig = newEventRig(t)
	rig.rows = append(rig.rows, rig.blockedRow())
	rig.all(0)
	rig.all(60 * time.Second)
	rig.rows[1].WaitingFor = ""
	rig.sends(60 * time.Second)
	rig.wantTyped(t)
	rig.cu = cuJSON(cuA, cuN)
	rig.all(5 * time.Second)
	rig.sends(55 * time.Second)
	rig.wantTyped(t)
	rig.sends(5 * time.Second)
	rig.wantTyped(t, eventTicketLine)
}

// A prompt answered while it waited may not stand in for the next one.
func TestEventBatchAnsweredPromptLeavesTheQueue(t *testing.T) {
	rig := newEventRig(t)
	rig.rows = append(rig.rows, rig.blockedRow())
	rig.all(0)
	rig.all(60 * time.Second)
	rig.rows[1].WaitingFor = ""
	rig.all(5 * time.Second)
	rig.wantQueued(t, 0, 0, 0, 0)
	rig.rows[1] = rig.blockedRow()
	rig.all(5 * time.Second)
	rig.all(60 * time.Second)
	rig.sends(60 * time.Second)
	rig.wantTyped(t, eventBlockedLine)
}

// clickupTick holds its lock while cu runs. The other kinds go without it, and
// the ticket goes one window later: its own wait has gone on.
func TestEventBatchDoesNotWaitForClickup(t *testing.T) {
	rig := newEventRig(t)
	rig.queueAll(t)
	rig.s.clickup.mu.Lock()
	rig.sends(60 * time.Second)
	rig.wantTyped(t, strings.Join([]string{eventBlockedLine, eventQuestionLine, eventIdleLine}, " | "))
	rig.sends(55 * time.Second)
	rig.s.clickup.mu.Unlock()
	rig.wantQueued(t, 0, 0, 1, 0)
	rig.sends(5 * time.Second)
	if len(rig.typed) != 2 || rig.typed[1] != fleetEventTag+" "+eventTicketLine {
		t.Fatalf("typed %q", rig.typed)
	}
}

func TestEventBatchRestart(t *testing.T) {
	rig := newEventRig(t)
	rig.queueAll(t)
	rig.sends(55 * time.Second)
	// Before the send: everything is still queued, in a new window.
	rig.useLoops()
	rig.all(5 * time.Second)
	rig.sends(55 * time.Second)
	rig.wantTyped(t)
	rig.sends(5 * time.Second)
	if len(rig.typed) != 1 || strings.Count(rig.typed[0], " | ") != 3 {
		t.Fatalf("typed %q", rig.typed)
	}
	// Right after the send: nothing again, and no second message early.
	rig.useLoops()
	rig.cu = cuJSON(cuA, cuN, cuB)
	rig.all(5 * time.Second)
	rig.sends(55 * time.Second)
	if len(rig.typed) != 1 {
		t.Fatalf("burst after a restart: %q", rig.typed)
	}
	for range 10 {
		rig.all(30 * time.Second)
	}
	if len(rig.typed) != 2 || !strings.HasPrefix(rig.typed[1], fleetEventTag+" ticket new DR-1001 ") || strings.Contains(rig.typed[1], " | ") {
		t.Fatalf("typed %q", rig.typed)
	}
}

// Every kind goes to idle-events.json's target, also when idle events are off.
func TestEventBatchExplicitTarget(t *testing.T) {
	for cfg, kinds := range map[string]int{`{"enabled":true,"target":"relay"}`: 4, `{"enabled":false,"target":"relay"}`: 3} {
		rig := newEventRig(t)
		rig.writeConfig(t, cfg)
		rig.rows = []Session{fleetRow(), worker(99, "r-sid", "idle", "relay:0.0"), rig.idleRow(), rig.blockedRow(), rig.questionRow()}
		rig.all(0)
		rig.cu = cuJSON(cuA, cuN)
		for range 5 {
			rig.all(60 * time.Second)
		}
		if len(rig.typed) != 1 || rig.targets[0] != "=relay:0.0" || strings.Count(rig.typed[0], " | ") != kinds-1 {
			t.Errorf("%s: typed %q into %q", cfg, rig.typed, rig.targets)
		}
	}
}

// A loop switched off between two of its polls adds nothing.
func TestEventBatchDisabledLoopAddsNothing(t *testing.T) {
	rig := newEventRig(t)
	rig.queueAll(t)
	for _, name := range []string{"blocked", "question", "clickup"} {
		batchTestWrite(t, filepath.Join(rig.dir, name+"-events.json"), `{"enabled":false}`)
	}
	rig.sends(60 * time.Second)
	rig.wantTyped(t, eventIdleLine)
	rig.all(0)
	rig.wantQueued(t, 0, 0, 1, 0) // tickets stay on disk, as before
}

func TestEventBatchOneKindPanics(t *testing.T) {
	rig := newEventRig(t)
	rig.queueAll(t)
	rig.s.blocked.capture = func(string) (string, error) { panic("x") }
	rig.sends(60 * time.Second)
	rig.wantTyped(t, strings.Join([]string{eventQuestionLine, eventTicketLine, eventIdleLine}, " | "))
}

// The cleared ticket queue could not be saved: the line goes out once more
// when the file can be written, not once per window until then.
func TestEventBatchTicketSaveFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	rig := newEventRig(t)
	rig.s.clickup.logPath = filepath.Join(t.TempDir(), "clickup-events.log")
	rig.all(0)
	rig.cu = cuJSON(cuA, cuN)
	rig.all(60 * time.Second)
	dir := filepath.Join(rig.dir, "state")
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	rig.sends(10 * time.Minute)
	rig.wantTyped(t, eventTicketLine)
	_ = os.Chmod(dir, 0o700)
	rig.sends(10 * time.Minute)
	rig.wantTyped(t, eventTicketLine, eventTicketLine)
}

func TestEventBatchConfig(t *testing.T) {
	for in, want := range map[string]int{
		`{}`: 60, `{"seconds":10}`: 10, `{"seconds":600}`: 600,
		`{"seconds":9}`: 0, `{"seconds":601}`: 0, `{"second":60}`: 0, `{"seconds":"60"}`: 0, `{"seconds":60} {}`: 0, `{`: 0,
	} {
		c, err := parseEventBatchConfig([]byte(in))
		if (err == nil) != (want > 0) || c.Seconds != want {
			t.Errorf("%s: %+v %v", in, c, err)
		}
	}
	rig := newEventRig(t)
	b := &rig.s.eventBatch
	write := func(text string, sec int) {
		batchTestWrite(t, b.configPath, text)
		mt := time.Date(2026, 1, 1, 0, 0, sec, 0, time.UTC)
		_ = os.Chtimes(b.configPath, mt, mt)
	}
	want := func(seconds int) {
		t.Helper()
		if got := b.reloadConfig().Seconds; got != seconds {
			t.Fatalf("seconds %d, want %d", got, seconds)
		}
	}
	want(60)
	write(`{"seconds":120}`, 1)
	want(120)
	write(`{"seconds":5}`, 2)
	want(120)
	want(120)
	if log, _ := os.ReadFile(b.logPath); strings.Count(string(log), "config error") != 1 {
		t.Fatalf("log %q", log)
	}
	_ = os.Remove(b.configPath)
	want(60)

	// batchSeconds of idle-events.json adds no delay of its own.
	rig.writeConfig(t, `{"enabled":true,"target":"fleet","batchSeconds":3600}`)
	rig.rows = append(rig.rows, rig.idleRow())
	rig.all(0)
	rig.all(60 * time.Second)
	rig.all(60 * time.Second)
	rig.wantTyped(t, eventIdleLine)
}

// The loops and the sender run at the same time without a deadlock or a race
// (go test -race).
func TestEventBatchConcurrentLoops(t *testing.T) {
	rig := newEventRig(t)
	rig.queueAll(t)
	rows := rig.rows
	rig.s.collect = func() ([]Session, error) { return append([]Session(nil), rows...), nil }
	rig.now = rig.now.Add(time.Minute)
	var wg sync.WaitGroup
	for _, tick := range []func(){func() { rig.s.clickupTick() }, rig.s.blockedTick, rig.s.questionTick, rig.s.idleTick, rig.send} {
		wg.Go(func() {
			for range 20 {
				tick()
			}
		})
	}
	wg.Wait()
	if len(rig.typed) == 0 || strings.Count(strings.Join(rig.typed, ""), "blocked 12") != 1 {
		t.Fatalf("typed %q", rig.typed)
	}
}

// The loop outlives a tick that panics.
func TestRunEventBatchSurvivesAPanic(t *testing.T) {
	rig := newEventRig(t)
	rig.queueAll(t)
	rig.now = rig.now.Add(time.Minute)
	rig.s.eventBatch.deliver = func(string, string) (string, string) { panic("x") }
	stop, ticks := errors.New("stop"), 0
	rig.s.eventBatch.sleep = func(time.Duration) {
		rig.s.eventBatch.deliver = nil
		if ticks++; ticks == 3 {
			panic(stop)
		}
	}
	func() {
		defer func() {
			if r := recover(); r != stop {
				t.Fatalf("panic %v", r)
			}
		}()
		rig.s.runEventBatch()
	}()
	if len(rig.typed) != 1 {
		t.Fatalf("typed %q", rig.typed)
	}
}
